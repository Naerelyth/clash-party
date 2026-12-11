//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const systemdListenFDsStart = 3

type authorizedUnixListener struct {
	*net.UnixListener
	ownerUID uint32
	logger   *diagLogger
}

func (l *authorizedUnixListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.AcceptUnix()
		if err != nil {
			return nil, err
		}
		if verifyUnixPeerUID(conn, l.ownerUID) {
			return conn, nil
		}
		if l.logger != nil {
			l.logger.Printf("rejected unix connection from non-owner peer")
		}
		_ = conn.Close()
	}
}

func verifyUnixPeerUID(conn *net.UnixConn, expectedUID uint32) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil || credErr != nil || cred == nil {
		return false
	}
	return cred.Uid == expectedUID
}

func adoptSystemdUnixListener() (*net.UnixListener, error) {
	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) {
		return nil, fmt.Errorf("LISTEN_PID does not match current pid")
	}
	if os.Getenv("LISTEN_FDS") != "1" {
		return nil, fmt.Errorf("expected LISTEN_FDS=1, got %q", os.Getenv("LISTEN_FDS"))
	}

	syscall.CloseOnExec(systemdListenFDsStart)
	f := os.NewFile(uintptr(systemdListenFDsStart), "systemd-helper-socket")
	if f == nil {
		return nil, fmt.Errorf("invalid file descriptor %d", systemdListenFDsStart)
	}
	defer f.Close()

	ln, err := net.FileListener(f)
	if err != nil {
		return nil, fmt.Errorf("adopt systemd socket: %w", err)
	}
	unixLn, ok := ln.(*net.UnixListener)
	if !ok {
		_ = ln.Close()
		return nil, fmt.Errorf("systemd listener is %T, expected *net.UnixListener", ln)
	}
	unixLn.SetUnlinkOnClose(false)
	return unixLn, nil
}

func listenDevUnixSocket(sockPath string) (*net.UnixListener, error) {
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(sockPath)
	addr, err := net.ResolveUnixAddr("unix", sockPath)
	if err != nil {
		return nil, err
	}
	unixLn, err := net.ListenUnix("unix", addr)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(sockPath, 0o600)
	return unixLn, nil
}

type helperServer struct {
	version     string
	owner       userAccount
	supervisor  *coreSupervisor
	logger      *diagLogger
	idleTimeout time.Duration

	streamCtx    context.Context
	cancelStream context.CancelFunc

	idleMu       sync.Mutex
	inFlight     int64
	shuttingDown bool
	idleTmr      *time.Timer
	idleExit     chan struct{}
	exitOnce     sync.Once
}

func newHelperServer(
	version string,
	owner userAccount,
	supCfg supervisorConfig,
	idleTimeout time.Duration,
	logger *diagLogger,
) *helperServer {
	streamCtx, cancelStream := context.WithCancel(context.Background())
	hs := &helperServer{
		version:      version,
		owner:        owner,
		logger:       logger,
		idleTimeout:  idleTimeout,
		streamCtx:    streamCtx,
		cancelStream: cancelStream,
		idleExit:     make(chan struct{}),
	}
	supCfg.Logger = logger
	supCfg.Owner = owner
	supCfg.OnStateChange = hs.refreshIdleTimer
	hs.supervisor = newCoreSupervisor(supCfg)
	hs.refreshIdleTimer()
	return hs
}

func (hs *helperServer) triggerIdleExit() {
	hs.exitOnce.Do(func() {
		close(hs.idleExit)
	})
}

func (hs *helperServer) beginRequest() bool {
	hs.idleMu.Lock()
	defer hs.idleMu.Unlock()
	if hs.shuttingDown {
		return false
	}
	hs.inFlight++
	if hs.idleTmr != nil {
		hs.idleTmr.Stop()
	}
	return true
}

func (hs *helperServer) endRequest() {
	hs.idleMu.Lock()
	hs.inFlight--
	hs.armIdleTimerLocked()
	hs.idleMu.Unlock()
}

func (hs *helperServer) refreshIdleTimer() {
	hs.idleMu.Lock()
	hs.armIdleTimerLocked()
	hs.idleMu.Unlock()
}

func (hs *helperServer) armIdleTimerLocked() {
	if hs.idleTimeout <= 0 || hs.shuttingDown {
		return
	}
	if hs.inFlight == 0 && hs.supervisor != nil && hs.supervisor.IsIdle() {
		if hs.idleTmr == nil {
			hs.idleTmr = time.AfterFunc(hs.idleTimeout, hs.onIdleTimerFired)
		} else {
			hs.idleTmr.Reset(hs.idleTimeout)
		}
		return
	}
	if hs.idleTmr != nil {
		hs.idleTmr.Stop()
	}
}

func (hs *helperServer) onIdleTimerFired() {
	hs.idleMu.Lock()
	canExit := !hs.shuttingDown && hs.inFlight == 0 && hs.supervisor != nil && hs.supervisor.IsIdle()
	if canExit {
		hs.shuttingDown = true
	}
	hs.idleMu.Unlock()

	if canExit {
		hs.logger.Printf("idle timeout (%s) reached; shutting down", hs.idleTimeout)
		hs.triggerIdleExit()
	}
}

func (hs *helperServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ping", hs.handlePing)
	mux.HandleFunc("GET /status", hs.handleStatus)
	mux.HandleFunc("POST /start", hs.handleStart)
	mux.HandleFunc("POST /stop", hs.handleStop)
	mux.HandleFunc("POST /detach", hs.handleDetach)
	mux.HandleFunc("POST /attach", hs.handleAttach)
	mux.HandleFunc("GET /events", hs.handleEvents)
	mux.HandleFunc("GET /logs", hs.handleLogs)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hs.beginRequest() {
			writeError(w, newHTTPError(http.StatusServiceUnavailable, "shutting_down", "helper is shutting down"))
			return
		}
		defer hs.endRequest()

		if r.Header.Get("Origin") != "" {
			writeError(w, newHTTPError(http.StatusForbidden, "forbidden_origin", "Origin header is not permitted"))
			return
		}
		if r.Host != "localhost" && r.Host != "clash-party-helper" {
			writeError(w, newHTTPError(http.StatusForbidden, "invalid_host", "Host must be localhost or clash-party-helper"))
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (hs *helperServer) handlePing(w http.ResponseWriter, _ *http.Request) {
	exePath, deleted := readSelfExecutable(hs.supervisor.cfg.HelperExe)
	unitUpToDate := areInstalledUnitsUpToDate(
		hs.supervisor.cfg.UnitDir,
		hs.supervisor.cfg.HelperExe,
		hs.owner.UID,
		hs.owner.GID,
	)
	writeJSON(w, http.StatusOK, pingResponse{
		ProtocolVersion:   protocolVersion,
		HelperVersion:     hs.version,
		ExecutablePath:    exePath,
		ExecutableDeleted: deleted,
		UnitUpToDate:      unitUpToDate,
		Platform:          "linux",
		OwnerUID:          hs.owner.UID,
		OwnerGID:          hs.owner.GID,
		Capabilities:      []string{"CAP_NET_ADMIN", "CAP_NET_BIND_SERVICE", "CAP_NET_RAW", "CAP_KILL", "CAP_DAC_OVERRIDE"},
	})
}

func (hs *helperServer) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, hs.supervisor.Status())
}

func (hs *helperServer) handleStart(w http.ResponseWriter, r *http.Request) {
	var req startRequest
	if httpErr := decodeJSONRequest(w, r, &req); httpErr != nil {
		writeError(w, httpErr)
		return
	}
	resp, httpErr := hs.supervisor.Start(req)
	if httpErr != nil {
		writeError(w, httpErr)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (hs *helperServer) handleStop(w http.ResponseWriter, r *http.Request) {
	var req stopRequest
	if httpErr := decodeJSONRequest(w, r, &req); httpErr != nil {
		writeError(w, httpErr)
		return
	}
	resp, httpErr := hs.supervisor.Stop(req)
	if httpErr != nil {
		writeError(w, httpErr)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (hs *helperServer) handleDetach(w http.ResponseWriter, r *http.Request) {
	var req detachRequest
	if httpErr := decodeJSONRequest(w, r, &req); httpErr != nil {
		writeError(w, httpErr)
		return
	}
	resp, httpErr := hs.supervisor.Detach(req)
	if httpErr != nil {
		writeError(w, httpErr)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (hs *helperServer) handleAttach(w http.ResponseWriter, r *http.Request) {
	var req attachRequest
	if httpErr := decodeJSONRequest(w, r, &req); httpErr != nil {
		writeError(w, httpErr)
		return
	}
	resp, httpErr := hs.supervisor.Attach(req)
	if httpErr != nil {
		writeError(w, httpErr)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (hs *helperServer) handleEvents(w http.ResponseWriter, r *http.Request) {
	sessionID := r.URL.Query().Get("sessionId")
	if !isValidSessionID(sessionID) {
		writeError(w, newHTTPError(http.StatusBadRequest, "invalid_request", "invalid sessionId"))
		return
	}
	sess := hs.supervisor.FindSession(sessionID)
	if sess == nil {
		writeError(w, newHTTPError(http.StatusNotFound, "session_not_found", "session not found"))
		return
	}

	var cursor uint64
	if afterStr := r.URL.Query().Get("after"); afterStr == "latest" {
		cursor = sess.currentSeq()
	} else if afterStr != "" {
		parsed, err := strconv.ParseUint(afterStr, 10, 64)
		if err != nil {
			writeError(w, newHTTPError(http.StatusBadRequest, "invalid_request", "invalid after cursor"))
			return
		}
		cursor = parsed
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, newHTTPError(http.StatusInternalServerError, "stream_unsupported", "streaming unsupported"))
		return
	}

	notifyCh, unsubscribe := sess.subscribe()
	defer unsubscribe()

	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(protocolHeader, strconv.Itoa(protocolVersion))
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	enc := json.NewEncoder(w)
	for {
		batch, nextCursor, done := sess.eventsAfter(cursor)
		cursor = nextCursor
		for _, ev := range batch {
			if err := enc.Encode(ev); err != nil {
				return
			}
		}
		if len(batch) > 0 {
			flusher.Flush()
		}
		if done {
			return
		}

		select {
		case <-r.Context().Done():
			return
		case <-hs.streamCtx.Done():
			return
		case <-notifyCh:
		}
	}
}

func (hs *helperServer) handleLogs(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(protocolHeader, strconv.Itoa(protocolVersion))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(hs.logger.Snapshot()))
}

func (hs *helperServer) Serve(unixLn *net.UnixListener) error {
	authLn := &authorizedUnixListener{
		UnixListener: unixLn,
		ownerUID:     hs.owner.UID,
		logger:       hs.logger,
	}
	srv := &http.Server{
		Handler:           hs.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       15 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(authLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	select {
	case err := <-errCh:
		hs.cancelStream()
		hs.supervisor.Shutdown()
		return err
	case <-hs.idleExit:
		hs.cancelStream()
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_ = srv.Shutdown(ctx)
		hs.supervisor.Shutdown()
		return <-errCh
	case sig := <-sigCh:
		hs.logger.Printf("received signal %s; shutting down", sig)
		hs.cancelStream()
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_ = srv.Shutdown(ctx)
		hs.supervisor.Shutdown()
		return <-errCh
	}
}

func readSelfExecutable(fallback string) (string, bool) {
	link, err := os.Readlink("/proc/self/exe")
	if err != nil {
		return fallback, false
	}
	if strings.HasSuffix(link, " (deleted)") {
		return strings.TrimSuffix(link, " (deleted)"), true
	}
	return link, false
}
