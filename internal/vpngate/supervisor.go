package vpngate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

// States reported by Status.
const (
	StateDisabled    = "disabled"
	StateUnavailable = "unavailable"
	StateStarting    = "starting"
	StateRunning     = "running"
	StateRestarting  = "restarting"
	StateStopped     = "stopped"
)

const (
	// restart backoff grows from 1s to 30s so a permanently broken engine is
	// not respawned in a tight loop.
	minRestartBackoff = time.Second
	maxRestartBackoff = 30 * time.Second
	// a run longer than this counts as healthy and resets the backoff.
	healthyRunThreshold = 2 * time.Minute
	// tailLines is how much engine output is kept in memory for the UI.
	tailLines = 200
	stopGrace  = 8 * time.Second
)

// Status is what the panel shows for the embedded engine.
type Status struct {
	Enabled       bool   `json:"enabled"`
	Available     bool   `json:"available"`
	Running       bool   `json:"running"`
	PID           int    `json:"pid"`
	State         string `json:"state"`
	Reason        string `json:"reason,omitempty"`
	Warning       string `json:"warning,omitempty"`
	Restarts      int    `json:"restarts"`
	APIPort       int    `json:"apiPort"`
	ProxyPort     int    `json:"proxyPort"`
	APIAddress    string `json:"apiAddress"`
	ProxyAddress  string `json:"proxyAddress"`
	OpenVPNDev    string `json:"openvpnDev"`
	SocksURL      string `json:"socksUrl"`
	HTTPProxyURL  string `json:"httpProxyUrl"`
	ScriptPath    string `json:"scriptPath"`
	// EngineVersion identifies the embedded engine sources this binary was
	// built with; the scripts in ScriptPath's directory are refreshed to it at
	// boot (see EnsureEngine).
	EngineVersion string `json:"engineVersion,omitempty"`
	PythonPath    string `json:"pythonPath"`
	DataDir       string `json:"dataDir"`
	StartedAt     string `json:"startedAt,omitempty"`
	UptimeSeconds int64  `json:"uptimeSeconds"`
	LastExit      string `json:"lastExit,omitempty"`
}

// Supervisor owns the engine process and its lifecycle.
type Supervisor struct {
	cfg    Config
	client *Client

	mu        sync.RWMutex
	state     string
	reason    string
	warning   string
	cmd           *exec.Cmd
	pid           int
	startedAt     time.Time
	lastExit      string
	restarts      int
	engineVersion string
	logTail       []string

	cancel context.CancelFunc
	// done belongs to the current run and is closed exactly once, by finish.
	// started guards Start against a second run while one is still active.
	done    chan struct{}
	started bool
}

// NewSupervisor builds a supervisor. Nothing starts until Start is called.
func NewSupervisor(cfg Config) *Supervisor {
	state := StateStopped
	if !cfg.Enabled {
		state = StateDisabled
	}
	return &Supervisor{
		cfg:    cfg,
		client: NewClient(cfg),
		state:  state,
		done:   make(chan struct{}),
	}
}

// Client returns the engine API client bound to this supervisor.
func (s *Supervisor) Client() *Client { return s.client }

// Config returns a copy of the supervisor configuration.
func (s *Supervisor) Config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// Start launches the engine in the background and returns immediately: the
// panel must come up even when the engine can never run on this host.
//
// Start is idempotent and restartable: a panel restart stops and starts the
// same process-wide supervisor, so a Start while a run is still active is
// ignored, and every run gets its own done channel closed exactly once by
// finish. A later Start can therefore never close a channel an earlier run
// already closed.
func (s *Supervisor) Start(ctx context.Context) {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		logger.Debugf("vpngate: engine supervisor already started")
		return
	}
	s.started = true
	done := make(chan struct{})
	s.done = done
	cfg := s.cfg
	s.mu.Unlock()

	if !cfg.Enabled {
		s.setState(StateDisabled, "", "")
		s.finish(done)
		return
	}
	if err := cfg.Validate(); err != nil {
		s.setState(StateUnavailable, err.Error(), "")
		s.finish(done)
		logger.Warningf("vpngate: engine not started: %v", err)
		return
	}
	// The engine's Python sources are compiled into this binary, so a missing
	// or outdated copy in the engine directory is replaced here before the
	// prerequisites check looks for it. A fresh install whose archive lacked
	// vpngate/, a self-update that only swapped the binary, and a host that
	// could not reach raw.githubusercontent.com all end up with an engine that
	// matches the running panel.
	//
	// EnsureEngine works on a copy and may repoint ScriptPath at the copy it
	// just wrote; the result is stored under the lock every reader takes.
	report := cfg.EnsureEngine()
	s.mu.Lock()
	s.cfg = cfg
	s.engineVersion = report.Version
	s.mu.Unlock()
	if report.Skipped != "" {
		logger.Debugf("vpngate: engine scripts not refreshed in %s: %s", report.Dir, report.Skipped)
	}
	warning, err := cfg.CheckPrerequisites()
	if err != nil {
		s.setState(StateUnavailable, err.Error(), "")
		s.finish(done)
		logger.Warningf("vpngate: engine not started: %v", err)
		return
	}

	runCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.cancel = cancel
	if warning != "" {
		s.warning = warning
	}
	s.state = StateStarting
	s.mu.Unlock()
	if warning != "" {
		logger.Warningf("vpngate: %s", warning)
	}

	go s.loop(runCtx, done)
}

// finish ends the current run: it marks the supervisor as not started and
// closes that run's done channel. It is the only place a done channel is
// closed, so Stop never waits on a channel a previous run already closed.
func (s *Supervisor) finish(done chan struct{}) {
	s.mu.Lock()
	s.started = false
	s.cancel = nil
	s.mu.Unlock()
	close(done)
}

// Stop terminates the engine and waits (bounded) for its process to exit.
// It is safe to call more than once and returns immediately when no run is
// active.
func (s *Supervisor) Stop() {
	s.mu.Lock()
	cancel := s.cancel
	done := s.done
	started := s.started
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if !started {
		return
	}
	select {
	case <-done:
	case <-time.After(stopGrace + 4*time.Second):
		logger.Warning("vpngate: engine did not stop in time")
	}
}

// Started reports whether the supervisor is running its lifecycle loop.
func (s *Supervisor) Started() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cancel != nil
}

// Status snapshots the current state.
func (s *Supervisor) Status() Status {
	s.mu.RLock()
	state := s.state
	reason := s.reason
	warning := s.warning
	pid := s.pid
	restarts := s.restarts
	startedAt := s.startedAt
	lastExit := s.lastExit
	engineVersion := s.engineVersion
	cfg := s.cfg
	s.mu.RUnlock()

	status := Status{
		Enabled:      cfg.Enabled,
		State:        state,
		Reason:       reason,
		Warning:      warning,
		Restarts:     restarts,
		APIPort:      cfg.APIPort,
		ProxyPort:    cfg.ProxyPort,
		APIAddress:   cfg.Address(),
		ProxyAddress: cfg.ProxyAddress(),
		OpenVPNDev:   cfg.OpenVPNDev,
		SocksURL:     "socks5://" + cfg.ProxyAddress(),
		HTTPProxyURL: "http://" + cfg.ProxyAddress(),
		ScriptPath:    cfg.ScriptPath,
		EngineVersion: engineVersion,
		PythonPath:    cfg.PythonBin,
		DataDir:      cfg.DataDir,
		LastExit:     lastExit,
	}
	status.Available = state != StateDisabled && state != StateUnavailable
	status.Running = state == StateRunning && pid > 0
	status.PID = pid
	if !startedAt.IsZero() {
		status.StartedAt = startedAt.Format(time.RFC3339)
		if status.Running {
			status.UptimeSeconds = int64(time.Since(startedAt).Seconds())
		}
	}
	return status
}

// Tail returns the last lines of engine output kept in memory.
func (s *Supervisor) Tail() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, len(s.logTail))
	copy(out, s.logTail)
	return out
}

func (s *Supervisor) loop(ctx context.Context, done chan struct{}) {
	defer s.finish(done)
	backoff := minRestartBackoff
	for {
		if ctx.Err() != nil {
			s.setState(StateStopped, "", s.currentWarning())
			return
		}
		started := time.Now()
		exitErr := s.runOnce(ctx)
		if ctx.Err() != nil {
			s.setState(StateStopped, "", s.currentWarning())
			return
		}

		runFor := time.Since(started)
		if runFor >= healthyRunThreshold {
			backoff = minRestartBackoff
		}
		exitText := "engine exited"
		if exitErr != nil {
			exitText = exitErr.Error()
		}
		s.mu.Lock()
		s.lastExit = exitText
		s.restarts++
		s.pid = 0
		s.cmd = nil
		s.state = StateRestarting
		s.reason = "engine exited; restarting"
		s.mu.Unlock()
		logger.Warningf("vpngate: %s (%s); restarting in %s", exitText, runFor.Round(time.Second), backoff)

		select {
		case <-ctx.Done():
			s.setState(StateStopped, "", s.currentWarning())
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxRestartBackoff {
			backoff = maxRestartBackoff
		}
	}
}

// runOnce starts the process, waits for the health probe, then blocks until the
// process exits or ctx is cancelled. A probe that never answers ends the run:
// the process is terminated so loop can restart it with backoff, instead of
// leaving the state on "starting" forever.
func (s *Supervisor) runOnce(ctx context.Context) error {
	cmd := exec.Command(s.cfg.PythonBin, s.cfg.ScriptPath) // #nosec G204 -- configured interpreter and repo-shipped script
	cmd.Dir = filepath.Dir(s.cfg.ScriptPath)
	cmd.Env = append(os.Environ(), s.childEnv()...)
	setSysProcAttr(cmd)
	// os/exec copies the child's output into this writer and cmd.Wait waits for
	// that copy to finish, so the lines printed just before a crash are not lost
	// to a pipe that Wait closed.
	tail := &tailWriter{supervisor: s}
	cmd.Stdout = tail
	cmd.Stderr = tail
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start engine: %w", err)
	}

	s.mu.Lock()
	s.cmd = cmd
	s.pid = cmd.Process.Pid
	s.startedAt = time.Now()
	s.state = StateStarting
	s.reason = ""
	s.logTail = nil
	s.mu.Unlock()

	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()

	// The probe belongs to this run only: cancelling it when the run ends keeps
	// a crashed engine from leaving a poller behind until the start timeout.
	probeCtx, stopProbe := context.WithCancel(ctx)
	defer stopProbe()
	ready := make(chan error, 1)
	go s.waitReady(probeCtx, ready)

	// The process being up is not the same as the engine being usable: probe the
	// loopback API before calling it running, so the UI never reports a tunnel
	// that is not there.
	for {
		select {
		case <-ctx.Done():
			terminate(cmd, waitErr, stopGrace)
			tail.Flush()
			return nil
		case err := <-waitErr:
			tail.Flush()
			return exitReason(err)
		case err := <-ready:
			if err != nil {
				// The engine is up but its API never answered: end this run so
				// the loop restarts it with backoff and the state can recover.
				s.setReason(err.Error())
				terminate(cmd, waitErr, stopGrace)
				tail.Flush()
				return err
			}
			s.setState(StateRunning, "", "")
		}
	}
}

// waitReady polls the engine's health endpoint until it answers, the run is
// cancelled, or the start timeout expires. The interval backs off so a slow
// engine is not hammered while it starts.
func (s *Supervisor) waitReady(ctx context.Context, out chan<- error) {
	timeout := s.cfg.StartTimeout
	if timeout <= 0 {
		timeout = defaultStartTimeout
	}
	deadline := time.Now().Add(timeout)
	backoff := 250 * time.Millisecond
	var lastErr error
	for {
		if ctx.Err() != nil {
			out <- ctx.Err()
			return
		}
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := s.client.Health(probeCtx)
		cancel()
		if err == nil {
			out <- nil
			return
		}
		lastErr = err
		if !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			out <- ctx.Err()
			return
		case <-time.After(backoff):
		}
		if backoff < 2*time.Second {
			backoff *= 2
		}
	}
	if lastErr == nil {
		lastErr = errors.New("engine API did not become ready")
	}
	out <- fmt.Errorf("engine process is up but its API is not answering yet: %w", lastErr)
}

// exitReason normalizes a process exit into a short human-readable string.
func exitReason(err error) error {
	if err == nil {
		return errors.New("engine exited with status 0")
	}
	return err
}

// childEnv is the embedded contract: loopback-only bindings, the shared token,
// and the state directory the Go side provisions.
func (s *Supervisor) childEnv() []string {
	return []string{
		"LXGATE_EMBEDDED=1",
		"LXGATE_API_TOKEN=" + s.cfg.Token,
		"LXGATE_VPNGATE_API_PORT=" + strconv.Itoa(s.cfg.APIPort),
		"UI_HOST=127.0.0.1",
		"UI_PORT=" + strconv.Itoa(s.cfg.APIPort),
		"LOCAL_PROXY_HOST=127.0.0.1",
		"LOCAL_PROXY_PORT=" + strconv.Itoa(s.cfg.ProxyPort),
		"LXGATE_OPENVPN_DEV=" + s.cfg.OpenVPNDev,
		"VPNGATE_DATA_DIR=" + s.cfg.DataDir,
		"PYTHONUNBUFFERED=1",
		// The engine's own git-based self-update is meaningless once embedded;
		// LxGate updates it together with the panel.
		"LXGATE_DISABLE_SELF_UPDATE=1",
	}
}

// tailWriter keeps the last lines of engine output for the UI. os/exec copies
// the child's stdout and stderr into it and cmd.Wait waits for that copy, so
// output printed right before an exit is never dropped.
type tailWriter struct {
	supervisor *Supervisor

	mu    sync.Mutex
	carry string
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.carry += string(p)
	for {
		idx := strings.IndexByte(w.carry, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimSpace(w.carry[:idx])
		w.carry = w.carry[idx+1:]
		if line != "" {
			w.supervisor.appendLine(line)
		}
	}
	if len(w.carry) > 4096 {
		w.supervisor.appendLine(strings.TrimSpace(w.carry))
		w.carry = ""
	}
	return len(p), nil
}

// Flush emits a trailing line that never ended with a newline. It runs after
// cmd.Wait returned, so no further Write can race with it.
func (w *tailWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if line := strings.TrimSpace(w.carry); line != "" {
		w.supervisor.appendLine(line)
	}
	w.carry = ""
}

func (s *Supervisor) appendLine(line string) {
	s.mu.Lock()
	s.logTail = append(s.logTail, line)
	if len(s.logTail) > tailLines {
		s.logTail = s.logTail[len(s.logTail)-tailLines:]
	}
	s.mu.Unlock()
}

func (s *Supervisor) setReason(reason string) {
	s.mu.Lock()
	s.reason = reason
	s.mu.Unlock()
}

func (s *Supervisor) setState(state, reason, warning string) {
	s.mu.Lock()
	s.state = state
	s.reason = reason
	if warning != "" || state == StateStopped {
		s.warning = warning
	}
	s.mu.Unlock()
}

func (s *Supervisor) currentWarning() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.warning
}
