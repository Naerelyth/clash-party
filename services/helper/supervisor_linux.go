//go:build linux

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxLogLineBytes   = 16 * 1024
	sessionEventLimit = 1024
	helperLogLimit    = 200

	stateIdle            = "idle"
	stateRunningAttached = "running_attached"
	stateRunningDetached = "running_detached"
)

type diagLogger struct {
	mu    sync.Mutex
	lines []string
}

func newDiagLogger() *diagLogger {
	return &diagLogger{lines: make([]string, 0, helperLogLimit)}
}

func (l *diagLogger) Printf(format string, args ...any) {
	msg := fmt.Sprintf("%s %s", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, args...))
	fmt.Fprintln(os.Stderr, msg)

	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.lines) >= helperLogLimit {
		copy(l.lines, l.lines[1:])
		l.lines[len(l.lines)-1] = msg
	} else {
		l.lines = append(l.lines, msg)
	}
}

func (l *diagLogger) Snapshot() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.lines) == 0 {
		return ""
	}
	return strings.Join(l.lines, "\n") + "\n"
}

func readBoundedLines(r io.Reader, maxLen int, onLine func(string)) {
	buf := make([]byte, 4096)
	line := make([]byte, 0, 512)

	emit := func() {
		n := len(line)
		if n > 0 && line[n-1] == '\r' {
			n--
		}
		onLine(string(line[:n]))
		line = line[:0]
	}

	for {
		n, err := r.Read(buf)
		chunk := buf[:n]
		for len(chunk) > 0 {
			nl := bytes.IndexByte(chunk, '\n')
			hasNewline := nl >= 0
			take := chunk
			if hasNewline {
				take = chunk[:nl]
			}
			if space := maxLen - len(line); len(take) > space {
				line = append(line, take[:space]...)
				chunk = chunk[space:]
				emit()
				continue
			}
			line = append(line, take...)
			if hasNewline {
				chunk = chunk[nl+1:]
				emit()
			} else {
				if len(line) >= maxLen {
					emit()
				}
				chunk = nil
			}
		}

		if err != nil {
			if len(line) > 0 {
				emit()
			}
			return
		}
	}
}

func readProcessStartTime(pid int, expectedUID uint32) (uint64, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("invalid pid %d", pid)
	}
	procDir := filepath.Join("/proc", strconv.Itoa(pid))
	info, err := os.Stat(procDir)
	if err != nil {
		return 0, fmt.Errorf("stat %s: %w", procDir, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != expectedUID {
		return 0, fmt.Errorf("process %d does not belong to uid %d", pid, expectedUID)
	}

	raw, err := os.ReadFile(filepath.Join(procDir, "stat"))
	if err != nil {
		return 0, fmt.Errorf("read %s/stat: %w", procDir, err)
	}
	content := string(raw)
	closeParen := strings.LastIndexByte(content, ')')
	if closeParen < 0 || closeParen+1 >= len(content) {
		return 0, fmt.Errorf("malformed /proc/%d/stat", pid)
	}
	fields := strings.Fields(content[closeParen+1:])
	// Field #22 (starttime) is index 19 after "(comm)".
	if len(fields) <= 19 {
		return 0, fmt.Errorf("short /proc/%d/stat", pid)
	}
	return strconv.ParseUint(fields[19], 10, 64)
}

type coreSession struct {
	sessionID  string
	coreName   string
	pid        int
	startedAt  string
	controller controllerEndpoint
	process    *os.Process
	done       chan struct{}

	mu              sync.Mutex
	state           string
	clientPID       int
	clientStartTime uint64
	nextSeq         uint64
	events          []coreEvent
	exited          bool
	subscribers     map[chan struct{}]struct{}
}

func newCoreSession(sessionID, coreName, sockPath string, clientPID int, clientStart uint64) *coreSession {
	return &coreSession{
		sessionID:       sessionID,
		coreName:        coreName,
		startedAt:       time.Now().UTC().Format(time.RFC3339),
		controller:      controllerEndpoint{Type: "unix", SocketPath: sockPath},
		done:            make(chan struct{}),
		state:           stateRunningAttached,
		clientPID:       clientPID,
		clientStartTime: clientStart,
		events:          make([]coreEvent, 0, 128),
		subscribers:     make(map[chan struct{}]struct{}),
	}
}

func (cs *coreSession) appendEvent(ev coreEvent) {
	cs.mu.Lock()
	cs.nextSeq++
	ev.Seq = cs.nextSeq
	ev.TS = time.Now().UnixMilli()
	if len(cs.events) >= sessionEventLimit {
		copy(cs.events, cs.events[1:])
		cs.events[len(cs.events)-1] = ev
	} else {
		cs.events = append(cs.events, ev)
	}
	if ev.Type == "exit" {
		cs.exited = true
	}
	for ch := range cs.subscribers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	cs.mu.Unlock()
}

func (cs *coreSession) signal(sig syscall.Signal) error {
	cs.mu.Lock()
	exited := cs.exited
	proc := cs.process
	cs.mu.Unlock()
	if exited || proc == nil {
		return nil
	}
	err := proc.Signal(sig)
	if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func (cs *coreSession) subscribe() (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	cs.mu.Lock()
	cs.subscribers[ch] = struct{}{}
	cs.mu.Unlock()
	return ch, func() {
		cs.mu.Lock()
		delete(cs.subscribers, ch)
		cs.mu.Unlock()
	}
}

func (cs *coreSession) currentSeq() uint64 {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.nextSeq
}

func (cs *coreSession) eventsAfter(cursor uint64) (batch []coreEvent, nextCursor uint64, done bool) {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	nextCursor = cursor
	for _, ev := range cs.events {
		if ev.Seq > cursor {
			batch = append(batch, ev)
			nextCursor = ev.Seq
		}
	}
	done = cs.exited && nextCursor >= cs.nextSeq
	return batch, nextCursor, done
}

func (cs *coreSession) info() (string, sessionInfo) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.state, sessionInfo{
		SessionID:  cs.sessionID,
		CoreName:   cs.coreName,
		PID:        cs.pid,
		StartedAt:  cs.startedAt,
		Controller: cs.controller,
	}
}

type supervisorConfig struct {
	HelperExe        string
	TrustedRoot      string
	TrustedUID       uint32
	RunDir           string
	StateDir         string
	UnitDir          string
	Owner            userAccount
	Logger           *diagLogger
	StopGrace        time.Duration
	KillGrace        time.Duration
	WatchdogInterval time.Duration
	OnStateChange    func()
}

type coreSupervisor struct {
	cfg    supervisorConfig
	opMu   sync.Mutex
	mu     sync.Mutex
	active *coreSession
	last   *coreSession
}

func newCoreSupervisor(cfg supervisorConfig) *coreSupervisor {
	if cfg.StopGrace <= 0 {
		cfg.StopGrace = 2 * time.Second
	}
	if cfg.KillGrace <= 0 {
		cfg.KillGrace = 1 * time.Second
	}
	if cfg.WatchdogInterval <= 0 {
		cfg.WatchdogInterval = 2 * time.Second
	}
	return &coreSupervisor{cfg: cfg}
}

func (s *coreSupervisor) IsIdle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active == nil
}

func (s *coreSupervisor) Status() statusResponse {
	s.mu.Lock()
	sess := s.active
	s.mu.Unlock()
	if sess == nil {
		return statusResponse{State: stateIdle}
	}
	state, info := sess.info()
	return statusResponse{State: state, Session: &info}
}

func (s *coreSupervisor) FindSession(sessionID string) *coreSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil && s.active.sessionID == sessionID {
		return s.active
	}
	if s.last != nil && s.last.sessionID == sessionID {
		return s.last
	}
	return nil
}

func (s *coreSupervisor) Start(req startRequest) (*startResponse, *httpError) {
	if !isValidSessionID(req.SessionID) {
		return nil, newHTTPError(400, "invalid_request", "sessionId must be 32 lowercase hex characters")
	}
	clientStart, err := readProcessStartTime(req.ClientPID, s.cfg.Owner.UID)
	if err != nil {
		return nil, newHTTPError(400, "invalid_request", fmt.Sprintf("invalid clientPid: %v", err))
	}
	corePath, httpErr := resolveHelperCorePath(
		s.cfg.HelperExe,
		s.cfg.StateDir,
		req.CoreName,
		s.cfg.TrustedRoot,
		s.cfg.TrustedUID,
	)
	if httpErr != nil {
		return nil, httpErr
	}
	workDir, err := verifyOwnerDirectory(req.WorkDir, s.cfg.Owner.UID)
	if err != nil {
		return nil, newHTTPError(400, "invalid_request", fmt.Sprintf("invalid workDir: %v", err))
	}
	var safePath string
	if req.SafePath != "" {
		safePath, err = verifyOwnerDirectory(req.SafePath, s.cfg.Owner.UID)
		if err != nil {
			return nil, newHTTPError(400, "invalid_request", fmt.Sprintf("invalid safePath: %v", err))
		}
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	prev := s.active
	s.mu.Unlock()
	if prev != nil {
		if err := s.stopSession(prev, false); err != nil {
			return nil, newHTTPError(500, "core_stop_failed", err.Error())
		}
	}

	sockPath, err := ensureControllerSocketPath(s.cfg.RunDir, s.cfg.Owner.UID, s.cfg.Owner.GID, req.SessionID)
	if err != nil {
		return nil, newHTTPError(500, "process_launch_failed", err.Error())
	}

	sess := newCoreSession(req.SessionID, req.CoreName, sockPath, req.ClientPID, clientStart)
	env := buildSanitizedCoreEnv(s.cfg.Owner, safePath, req.AgeSecretKey)
	args := []string{"-d", workDir, "-ext-ctl-unix", sockPath}

	started := make(chan error, 1)
	go s.runLockedProcess(sess, corePath, args, workDir, safePath, env, started)

	if spawnErr := <-started; spawnErr != nil {
		_ = unlinkControllerSocket(s.cfg.RunDir, s.cfg.Owner.UID, req.SessionID)
		return nil, &httpError{
			Status:  500,
			Code:    "process_launch_failed",
			Message: spawnErr.Error(),
			Details: map[string]string{"osError": spawnErr.Error()},
		}
	}

	s.mu.Lock()
	alreadyExited := false
	select {
	case <-sess.done:
		alreadyExited = true
	default:
		s.active = sess
	}
	s.last = sess
	s.mu.Unlock()
	if s.cfg.OnStateChange != nil {
		s.cfg.OnStateChange()
	}

	if !alreadyExited {
		go s.watchClientProcess(sess)
	}
	s.cfg.Logger.Printf("started core=%s pid=%d session=%s", req.CoreName, sess.pid, req.SessionID)

	return &startResponse{
		SessionID:  sess.sessionID,
		PID:        sess.pid,
		Controller: sess.controller,
	}, nil
}

func (s *coreSupervisor) reclaimWorkDirs(workDir, safePath string) {
	reclaimDirectoryOwnership(workDir, s.cfg.Owner.UID, s.cfg.Owner.GID)
	if safePath != "" && safePath != workDir {
		reclaimDirectoryOwnership(safePath, s.cfg.Owner.UID, s.cfg.Owner.GID)
	}
}

func (s *coreSupervisor) runLockedProcess(
	sess *coreSession,
	corePath string,
	args []string,
	workDir string,
	safePath string,
	env []string,
	started chan<- error,
) {
	// Keep this OS thread locked until cmd.Wait() returns so thread exit never triggers Pdeathsig early.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	s.reclaimWorkDirs(workDir, safePath)

	cmd := exec.Command(corePath, args...)
	cmd.Dir = workDir
	cmd.Env = env

	sysAttr := &syscall.SysProcAttr{
		Pdeathsig: syscall.SIGTERM,
	}
	if os.Geteuid() == 0 {
		// Run mihomo with root euid (satisfying systemd-resolved Polkit org.freedesktop.resolve1,
		// /proc/sys/net/* sysctls, auto-redirect nftables, and strict find-process) while setting
		// primary GID to owner.GID under UMask=0007 so the controller socket is owner-accessible.
		sysAttr.Credential = &syscall.Credential{
			Uid:    0,
			Gid:    s.cfg.Owner.GID,
			Groups: []uint32{},
		}
	}
	cmd.SysProcAttr = sysAttr

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		started <- err
		return
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		started <- err
		return
	}

	if err := cmd.Start(); err != nil {
		started <- err
		return
	}

	sess.mu.Lock()
	sess.process = cmd.Process
	sess.pid = cmd.Process.Pid
	sess.mu.Unlock()
	started <- nil

	stopPostStartReclaim := make(chan struct{})
	postStartReclaimDone := make(chan struct{})
	go func() {
		defer close(postStartReclaimDone)
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-stopPostStartReclaim:
		case <-timer.C:
			s.reclaimWorkDirs(workDir, safePath)
		}
	}()

	var pipeWG sync.WaitGroup
	pipeWG.Add(2)
	go func() {
		defer pipeWG.Done()
		readBoundedLines(stdoutPipe, maxLogLineBytes, func(line string) {
			sess.appendEvent(coreEvent{Type: "stdout", Line: line})
		})
	}()
	go func() {
		defer pipeWG.Done()
		readBoundedLines(stderrPipe, maxLogLineBytes, func(line string) {
			sess.appendEvent(coreEvent{Type: "stderr", Line: line})
		})
	}()

	// Drain both pipes completely before cmd.Wait() closes them.
	pipeWG.Wait()
	waitErr := cmd.Wait()
	close(stopPostStartReclaim)
	<-postStartReclaimDone

	var codePtr *int
	var sigPtr *string
	if state := cmd.ProcessState; state != nil {
		if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			sigName := ws.Signal().String()
			sigPtr = &sigName
		} else {
			c := state.ExitCode()
			codePtr = &c
		}
	} else if waitErr != nil {
		c := 1
		codePtr = &c
	}

	_ = unlinkControllerSocket(s.cfg.RunDir, s.cfg.Owner.UID, sess.sessionID)
	s.reclaimWorkDirs(workDir, safePath)

	sess.appendEvent(coreEvent{Type: "exit", Code: codePtr, Signal: sigPtr})

	s.mu.Lock()
	if s.active == sess {
		s.active = nil
	}
	close(sess.done)
	s.mu.Unlock()

	if s.cfg.OnStateChange != nil {
		s.cfg.OnStateChange()
	}
	s.cfg.Logger.Printf("core exited pid=%d session=%s err=%v", sess.pid, sess.sessionID, waitErr)
}

func (s *coreSupervisor) watchClientProcess(sess *coreSession) {
	ticker := time.NewTicker(s.cfg.WatchdogInterval)
	defer ticker.Stop()

	for {
		select {
		case <-sess.done:
			return
		case <-ticker.C:
			sess.mu.Lock()
			state := sess.state
			clientPID := sess.clientPID
			expectedStart := sess.clientStartTime
			sess.mu.Unlock()

			if state != stateRunningAttached {
				continue
			}
			gotStart, err := readProcessStartTime(clientPID, s.cfg.Owner.UID)
			if err != nil || gotStart != expectedStart {
				if s.stopIfStillAttachedToClient(sess, clientPID, expectedStart) {
					return
				}
			}
		}
	}
}

func (s *coreSupervisor) stopIfStillAttachedToClient(sess *coreSession, clientPID int, expectedStart uint64) bool {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	isActive := s.active == sess
	s.mu.Unlock()
	if !isActive {
		return true
	}

	sess.mu.Lock()
	stillAttached := sess.state == stateRunningAttached &&
		sess.clientPID == clientPID &&
		sess.clientStartTime == expectedStart
	sess.mu.Unlock()
	if !stillAttached {
		return false
	}

	s.cfg.Logger.Printf("attached client pid=%d disappeared; stopping session=%s", clientPID, sess.sessionID)
	if err := s.stopSession(sess, false); err != nil {
		s.cfg.Logger.Printf("failed to stop orphaned session=%s pid=%d: %v", sess.sessionID, sess.pid, err)
		return false
	}
	return true
}

func (s *coreSupervisor) Stop(req stopRequest) (*stopResponse, *httpError) {
	if !isValidSessionID(req.SessionID) {
		return nil, newHTTPError(400, "invalid_request", "sessionId must be 32 lowercase hex characters")
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	sess := s.active
	s.mu.Unlock()
	if sess == nil {
		return &stopResponse{SessionID: req.SessionID, Stopped: false, Reason: "not_running"}, nil
	}
	if sess.sessionID != req.SessionID {
		return nil, newHTTPError(409, "session_mismatch", "active session does not match sessionId")
	}
	if err := s.stopSession(sess, req.Force); err != nil {
		return nil, newHTTPError(500, "core_stop_failed", err.Error())
	}
	return &stopResponse{SessionID: req.SessionID, Stopped: true}, nil
}

func (s *coreSupervisor) Detach(req detachRequest) (*detachResponse, *httpError) {
	if !isValidSessionID(req.SessionID) {
		return nil, newHTTPError(400, "invalid_request", "sessionId must be 32 lowercase hex characters")
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	sess := s.active
	s.mu.Unlock()
	if sess == nil || sess.sessionID != req.SessionID {
		return nil, newHTTPError(409, "session_mismatch", "active session does not match sessionId")
	}

	sess.mu.Lock()
	sess.state = stateRunningDetached
	sess.mu.Unlock()
	s.cfg.Logger.Printf("detached session=%s pid=%d", sess.sessionID, sess.pid)
	return &detachResponse{SessionID: sess.sessionID, State: stateRunningDetached}, nil
}

func (s *coreSupervisor) Attach(req attachRequest) (*attachResponse, *httpError) {
	if !isValidSessionID(req.SessionID) {
		return nil, newHTTPError(400, "invalid_request", "sessionId must be 32 lowercase hex characters")
	}
	clientStart, err := readProcessStartTime(req.ClientPID, s.cfg.Owner.UID)
	if err != nil {
		return nil, newHTTPError(400, "invalid_request", fmt.Sprintf("invalid clientPid: %v", err))
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	sess := s.active
	s.mu.Unlock()
	if sess == nil || sess.sessionID != req.SessionID {
		return nil, newHTTPError(409, "session_mismatch", "active session does not match sessionId")
	}

	sess.mu.Lock()
	sess.clientPID = req.ClientPID
	sess.clientStartTime = clientStart
	sess.state = stateRunningAttached
	lastSeq := sess.nextSeq
	sess.mu.Unlock()
	s.cfg.Logger.Printf("attached session=%s pid=%d clientPid=%d", sess.sessionID, sess.pid, req.ClientPID)

	return &attachResponse{
		SessionID:  sess.sessionID,
		PID:        sess.pid,
		Controller: sess.controller,
		State:      stateRunningAttached,
		LastSeq:    lastSeq,
	}, nil
}

func (s *coreSupervisor) Shutdown() {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	sess := s.active
	s.mu.Unlock()
	if sess != nil {
		_ = s.stopSession(sess, false)
	}
}

func (s *coreSupervisor) stopSession(sess *coreSession, force bool) error {
	if !force {
		if err := sess.signal(syscall.SIGTERM); err != nil {
			s.cfg.Logger.Printf("SIGTERM failed for pid=%d: %v; escalating to SIGKILL", sess.pid, err)
		} else {
			select {
			case <-sess.done:
				return nil
			case <-time.After(s.cfg.StopGrace):
			}
		}
	}

	if err := sess.signal(syscall.SIGKILL); err != nil {
		s.cfg.Logger.Printf("SIGKILL failed for pid=%d: %v", sess.pid, err)
		return fmt.Errorf("failed to SIGKILL core pid %d: %w", sess.pid, err)
	}
	select {
	case <-sess.done:
		return nil
	case <-time.After(s.cfg.KillGrace):
		return fmt.Errorf("core pid %d did not exit after SIGKILL", sess.pid)
	}
}

func buildSanitizedCoreEnv(owner userAccount, safePath, ageSecretKey string) []string {
	env := []string{
		"HOME=" + owner.HomeDir,
		"USER=" + owner.Username,
		"LOGNAME=" + owner.Username,
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	}
	if safePath != "" {
		env = append(env, "SAFE_PATHS="+safePath)
	}
	if trimmed := strings.TrimSpace(ageSecretKey); trimmed != "" {
		env = append(env, "CLASH_AGE_SECRET_KEY="+trimmed)
	}
	return env
}
