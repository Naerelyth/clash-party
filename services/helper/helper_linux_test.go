//go:build linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadBoundedLines(t *testing.T) {
	longSeg := strings.Repeat("x", 20)
	input := "alpha\r\nbeta\n" + longSeg + "\ntail-without-nl"
	var got []string
	readBoundedLines(strings.NewReader(input), 8, func(line string) {
		got = append(got, line)
	})
	want := []string{"alpha", "beta", "xxxxxxxx", "xxxxxxxx", "xxxx", "tail-wit", "hout-nl"}
	if len(got) != len(want) {
		t.Fatalf("got %d lines (%q), want %d (%q)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("line[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSystemdUnitRenderingAndCrossUserProtection(t *testing.T) {
	sockUnit := renderSocketUnit(1000)
	if strings.Contains(sockUnit, "PartOf=") {
		t.Fatalf("socket unit must not specify PartOf=")
	}
	if !strings.Contains(sockUnit, "SocketMode=0660") || !strings.Contains(sockUnit, "SocketGroup=1000") {
		t.Fatalf("unexpected socket unit:\n%s", sockUnit)
	}

	svcUnit := renderServiceUnit(`/opt/clash party/100%/helper`, 1000, 1000)
	if strings.Contains(svcUnit, "RuntimeDirectory=") {
		t.Fatalf("service unit must not specify RuntimeDirectory=")
	}
	if !strings.Contains(svcUnit, `ExecStart="/opt/clash party/100%%/helper" serve`) {
		t.Fatalf("expected escaped ExecStart in service unit:\n%s", svcUnit)
	}
	if !strings.Contains(svcUnit, "UMask=0007") || !strings.Contains(svcUnit, "CLASH_PARTY_HELPER_IDLE_TIMEOUT=20s") {
		t.Fatalf("expected UMask=0007 and 20s idle timeout in service unit:\n%s", svcUnit)
	}
	if strings.Contains(svcUnit, "NoNewPrivileges=") || strings.Contains(svcUnit, "CapabilityBoundingSet=") {
		t.Fatalf("service unit must not restrict root euid/capabilities needed by Polkit resolvectl and signal delivery:\n%s", svcUnit)
	}

	unitDir := t.TempDir()
	sockFile := filepath.Join(unitDir, socketUnitName)
	unitFile := filepath.Join(unitDir, serviceUnitName)
	if err := os.WriteFile(sockFile, []byte(sockUnit), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitFile, []byte(svcUnit), 0o644); err != nil {
		t.Fatal(err)
	}
	if !areInstalledUnitsUpToDate(unitDir, `/opt/clash party/100%/helper`, 1000, 1000) {
		t.Fatalf("expected matching socket and service units to report unitUpToDate=true")
	}
	if areInstalledUnitsUpToDate(unitDir, `/opt/clash party/100%/helper`, 1000, 1001) {
		t.Fatalf("expected mismatched gid unit to report unitUpToDate=false")
	}
	if err := os.WriteFile(unitFile, []byte(svcUnit+"NoNewPrivileges=yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if areInstalledUnitsUpToDate(unitDir, `/opt/clash party/100%/helper`, 1000, 1000) {
		t.Fatalf("expected stale unit content to report unitUpToDate=false")
	}
	if gotUID, found, err := readInstalledUnitOwnerUID(unitFile); err != nil || !found || gotUID != 1000 {
		t.Fatalf("expected installed unit owner uid 1000, got uid=%d found=%v err=%v", gotUID, found, err)
	}
	if err := checkExistingUnitOwner(unitFile, 1000); err != nil {
		t.Fatalf("same owner upgrade should be allowed: %v", err)
	}
	if err := checkExistingUnitOwner(unitFile, 1001); err == nil || !strings.Contains(err.Error(), "already_installed_for_other_user") {
		t.Fatalf("expected cross-user install rejection, got %v", err)
	}
}

func TestAuthorizedUnixListenerPeerCred(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "peer.sock")
	unixLn, err := listenDevUnixSocket(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer unixLn.Close()

	// Configure listener for a different UID so our own connection must be closed immediately.
	authLn := &authorizedUnixListener{
		UnixListener: unixLn,
		ownerUID:     uint32(os.Getuid()) + 1,
		logger:       newDiagLogger(),
	}

	accepted := make(chan struct{}, 1)
	go func() {
		conn, err := authLn.Accept()
		if err == nil {
			_ = conn.Close()
			accepted <- struct{}{}
		}
	}()

	client, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	_ = client.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	buf := make([]byte, 8)
	_, readErr := client.Read(buf)
	if readErr == nil {
		t.Fatalf("expected unauthorized peer connection to be closed immediately")
	}
	select {
	case <-accepted:
		t.Fatalf("unauthorized peer must never reach HTTP server")
	default:
	}
}

func setupTestHelperEnvironment(t *testing.T, idleTimeout time.Duration) (sockPath, workDir string, done <-chan error) {
	t.Helper()
	uid := uint32(os.Getuid())
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}

	helperDir := filepath.Join(root, "resources", "helper")
	sidecarDir := filepath.Join(root, "resources", "sidecar")
	runDir := filepath.Join(root, "run")
	workDir = filepath.Join(root, "work")
	for _, d := range []string{filepath.Join(root, "resources"), helperDir, sidecarDir, runDir, workDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	helperExe := filepath.Join(helperDir, "clash-party-helper")
	if err := os.WriteFile(helperExe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	coreScript := `#!/bin/sh
echo "RESTful API unix listening at: $4"
echo "Start initial compatible provider default"
if [ "$CLASH_AGE_SECRET_KEY" = "CRASH_NOW" ]; then
  echo "fatal config error" >&2
  exit 2
fi
trap 'exit 0' TERM INT
while :; do
  sleep 0.05
done
`
	coreExe := filepath.Join(sidecarDir, "mihomo")
	if err := os.WriteFile(coreExe, []byte(coreScript), 0o755); err != nil {
		t.Fatal(err)
	}

	sockPath = filepath.Join(runDir, "helper.sock")
	unixLn, err := listenDevUnixSocket(sockPath)
	if err != nil {
		t.Fatal(err)
	}

	account, err := lookupUserAccount(uid)
	if err != nil {
		t.Fatal(err)
	}
	logger := newDiagLogger()
	srv := newHelperServer("2.0.5-test", account, supervisorConfig{
		HelperExe:        helperExe,
		TrustedRoot:      root,
		TrustedUID:       uid,
		RunDir:           runDir,
		StopGrace:        300 * time.Millisecond,
		KillGrace:        200 * time.Millisecond,
		WatchdogInterval: 50 * time.Millisecond,
	}, idleTimeout, logger)

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(unixLn)
		_ = unixLn.Close()
	}()
	t.Cleanup(func() {
		_ = unixLn.Close()
		srv.cancelStream()
		srv.supervisor.Shutdown()
	})
	return sockPath, workDir, errCh
}

func newUDSHTTPClient(sockPath string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
	}
}

func TestHelperEndToEndLifecycleEventsWatchdogAndIdleExit(t *testing.T) {
	sockPath, workDir, serverDone := setupTestHelperEnvironment(t, 250*time.Millisecond)
	client := newUDSHTTPClient(sockPath)

	// 1. Origin header must be rejected with 403
	origReq, _ := http.NewRequest(http.MethodGet, "http://localhost/ping", nil)
	origReq.Header.Set("Origin", "http://evil.example")
	origResp, err := client.Do(origReq)
	if err != nil {
		t.Fatal(err)
	}
	origResp.Body.Close()
	if origResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for Origin header, got %d", origResp.StatusCode)
	}

	// 2. Ping & initial idle status
	pingResp, err := client.Get("http://localhost/ping")
	if err != nil {
		t.Fatal(err)
	}
	var ping pingResponse
	_ = json.NewDecoder(pingResp.Body).Decode(&ping)
	pingResp.Body.Close()
	if ping.ProtocolVersion != 1 || !ping.UnitUpToDate || ping.OwnerUID != uint32(os.Getuid()) {
		t.Fatalf("unexpected ping response: %+v", ping)
	}

	// 3. Start session -> stream /events -> detach -> attach -> stop
	session1 := "11111111111111111111111111111111"
	postJSON := func(path string, body any) (*http.Response, []byte) {
		raw, _ := json.Marshal(body)
		resp, reqErr := client.Post("http://localhost"+path, "application/json", bytes.NewReader(raw))
		if reqErr != nil {
			t.Fatalf("POST %s failed: %v", path, reqErr)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp, data
	}

	resp, data := postJSON("/start", startRequest{
		SessionID: session1,
		CoreName:  "mihomo",
		WorkDir:   workDir,
		ClientPID: os.Getpid(),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("start failed (%d): %s", resp.StatusCode, string(data))
	}
	var started startResponse
	_ = json.Unmarshal(data, &started)
	if started.PID <= 0 || started.Controller.Type != "unix" {
		t.Fatalf("unexpected start response: %+v", started)
	}

	// Stream /events?after=0 in background until exit
	eventsCtx, cancelEvents := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelEvents()
	eventsReq, _ := http.NewRequestWithContext(eventsCtx, http.MethodGet, "http://localhost/events?sessionId="+session1+"&after=0", nil)
	eventsResp, err := client.Do(eventsReq)
	if err != nil {
		t.Fatal(err)
	}

	eventsCh := make(chan coreEvent, 16)
	go func() {
		defer eventsResp.Body.Close()
		defer close(eventsCh)
		rd := bufio.NewReader(eventsResp.Body)
		for {
			line, readErr := rd.ReadBytes('\n')
			if len(line) > 0 {
				var ev coreEvent
				if json.Unmarshal(line, &ev) == nil {
					eventsCh <- ev
				}
			}
			if readErr != nil {
				return
			}
		}
	}()

	// Wait for the 2 startup stdout lines from ring buffer
	ev1 := <-eventsCh
	ev2 := <-eventsCh
	if !strings.Contains(ev1.Line, "RESTful API unix listening at") || !strings.Contains(ev2.Line, "Start initial compatible provider default") {
		t.Fatalf("unexpected startup events: %+v, %+v", ev1, ev2)
	}

	// Detach -> status becomes running_detached -> Attach -> running_attached
	resp, data = postJSON("/detach", detachRequest{SessionID: session1})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detach failed (%d): %s", resp.StatusCode, string(data))
	}
	resp, data = postJSON("/attach", attachRequest{SessionID: session1, ClientPID: os.Getpid()})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("attach failed (%d): %s", resp.StatusCode, string(data))
	}

	// Mismatched sessionId on /stop must return 409
	resp, _ = postJSON("/stop", stopRequest{SessionID: "22222222222222222222222222222222"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 session_mismatch, got %d", resp.StatusCode)
	}

	// Stop session1 -> /events receives exit event
	resp, data = postJSON("/stop", stopRequest{SessionID: session1})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stop failed (%d): %s", resp.StatusCode, string(data))
	}
	exitEv := <-eventsCh
	if exitEv.Type != "exit" {
		t.Fatalf("expected exit event, got %+v", exitEv)
	}

	// 4. Instant crash before /events connects must still replay ring buffer + exit via last session
	sessionCrash := "33333333333333333333333333333333"
	resp, data = postJSON("/start", startRequest{
		SessionID:    sessionCrash,
		CoreName:     "mihomo",
		WorkDir:      workDir,
		AgeSecretKey: "CRASH_NOW",
		ClientPID:    os.Getpid(),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("crash start failed (%d): %s", resp.StatusCode, string(data))
	}
	time.Sleep(60 * time.Millisecond)

	crashEventsResp, err := client.Get("http://localhost/events?sessionId=" + sessionCrash + "&after=0")
	if err != nil {
		t.Fatal(err)
	}
	crashRaw, _ := io.ReadAll(crashEventsResp.Body)
	crashEventsResp.Body.Close()
	if !strings.Contains(string(crashRaw), "fatal config error") || !strings.Contains(string(crashRaw), `"type":"exit"`) {
		t.Fatalf("expected replayed crash stderr + exit event, got:\n%s", string(crashRaw))
	}

	// 5. Client crash watchdog: spawn short-lived sleeper as clientPid -> helper auto-stops core -> helper exits on idle!
	sleeper := exec.Command("sleep", "0.08")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	sessionWatchdog := "44444444444444444444444444444444"
	resp, data = postJSON("/start", startRequest{
		SessionID: sessionWatchdog,
		CoreName:  "mihomo",
		WorkDir:   workDir,
		ClientPID: sleeper.Process.Pid,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("watchdog start failed (%d): %s", resp.StatusCode, string(data))
	}
	_ = sleeper.Wait()

	// Close idle HTTP keep-alive connections and verify server auto-exits after watchdog stops core + 250ms idle timeout
	client.CloseIdleConnections()
	select {
	case serveErr := <-serverDone:
		if serveErr != nil {
			t.Fatalf("expected clean idle server exit, got %v", serveErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for watchdog core cleanup and server idle exit")
	}
}

func TestConcurrencyRacesInstantExitDetachWatchdogAndShuttingDownGate(t *testing.T) {
	sockPath, workDir, _ := setupTestHelperEnvironment(t, 0)
	client := newUDSHTTPClient(sockPath)

	postJSON := func(path string, body any) (*http.Response, []byte) {
		raw, _ := json.Marshal(body)
		resp, err := client.Post("http://localhost"+path, "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("POST %s failed: %v", path, err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp, data
	}

	// 1. Repeated instant-exit cores must never wedge supervisor in running_attached
	for i := 0; i < 15; i++ {
		sid := strings.Repeat("a", 30) + []string{"00", "01", "02", "03", "04", "05", "06", "07", "08", "09", "0a", "0b", "0c", "0d", "0e"}[i]
		resp, data := postJSON("/start", startRequest{
			SessionID:    sid,
			CoreName:     "mihomo",
			WorkDir:      workDir,
			AgeSecretKey: "CRASH_NOW",
			ClientPID:    os.Getpid(),
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("iteration %d start failed (%d): %s", i, resp.StatusCode, string(data))
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		stResp, err := client.Get("http://localhost/status")
		if err != nil {
			t.Fatal(err)
		}
		var st statusResponse
		_ = json.NewDecoder(stResp.Body).Decode(&st)
		stResp.Body.Close()
		if st.State == stateIdle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("instant-exit core wedged status in %q", st.State)
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 2. Detached session must survive after original clientPid exits
	shortClient := exec.Command("sleep", "0.2")
	if err := shortClient.Start(); err != nil {
		t.Fatal(err)
	}
	detachedSID := "55555555555555555555555555555555"
	resp, data := postJSON("/start", startRequest{
		SessionID: detachedSID,
		CoreName:  "mihomo",
		WorkDir:   workDir,
		ClientPID: shortClient.Process.Pid,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("start for detach test failed: %s", string(data))
	}
	resp, data = postJSON("/detach", detachRequest{SessionID: detachedSID})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detach failed: %s", string(data))
	}
	_ = shortClient.Wait()
	// Wait several 50ms watchdog ticks and confirm session stays running_detached
	time.Sleep(180 * time.Millisecond)
	stResp, err := client.Get("http://localhost/status")
	if err != nil {
		t.Fatal(err)
	}
	var st statusResponse
	_ = json.NewDecoder(stResp.Body).Decode(&st)
	stResp.Body.Close()
	if st.State != stateRunningDetached || st.Session == nil || st.Session.SessionID != detachedSID {
		t.Fatalf("expected detached session to survive dead clientPid, got %+v", st)
	}
	resp, _ = postJSON("/stop", stopRequest{SessionID: detachedSID})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cleanup stop failed")
	}

	// 3. Handler must reject racing requests with 503 shutting_down once idle timer fires
	uid := uint32(os.Getuid())
	acc, err := lookupUserAccount(uid)
	if err != nil {
		t.Fatal(err)
	}
	hs := newHelperServer("test", acc, supervisorConfig{}, 20*time.Millisecond, newDiagLogger())
	<-hs.idleExit

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://localhost/start", strings.NewReader(`{}`))
	req.Host = "localhost"
	req.Header.Set("Content-Type", "application/json")
	hs.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "shutting_down") {
		t.Fatalf("expected 503 shutting_down after idle exit trigger, got %d: %s", rec.Code, rec.Body.String())
	}
}
