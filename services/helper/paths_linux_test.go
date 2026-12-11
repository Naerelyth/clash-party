//go:build linux

package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestProtocolValidationAndDecodeJSON(t *testing.T) {
	validSession := "0123456789abcdef0123456789abcdef"
	if !isValidSessionID(validSession) {
		t.Fatalf("expected valid session ID")
	}
	for _, bad := range []string{"", "short", strings.ToUpper(validSession), "0123456789abcdef0123456789abcdeg"} {
		if isValidSessionID(bad) {
			t.Fatalf("expected %q to be invalid session ID", bad)
		}
	}

	if !isAllowedHelperCore("mihomo") || !isAllowedHelperCore("mihomo-alpha") || !isAllowedHelperCore("mihomo-smart") || !isAllowedHelperCore("mihomo-specific") {
		t.Fatalf("expected helper cores to be allowed")
	}
	if isAllowedHelperCore("mihomo-custom") || isAllowedHelperCore("../mihomo") {
		t.Fatalf("expected unknown/untrusted cores to be rejected")
	}

	// Unknown fields must be rejected (anti-injection for args/binPath/-post-up)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/start", strings.NewReader(`{"sessionId":"0123456789abcdef0123456789abcdef","coreName":"mihomo","workDir":"/tmp","clientPid":1,"args":["-post-up","id"]}`))
	req.Header.Set("Content-Type", "application/json")
	var dst startRequest
	if httpErr := decodeJSONRequest(rec, req, &dst); httpErr == nil || httpErr.Code != "invalid_request" {
		t.Fatalf("expected unknown field rejection, got %v", httpErr)
	}

	// Trailing data must be rejected
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/stop", strings.NewReader(`{"sessionId":"0123456789abcdef0123456789abcdef"}{"extra":1}`))
	req.Header.Set("Content-Type", "application/json")
	var stopDst stopRequest
	if httpErr := decodeJSONRequest(rec, req, &stopDst); httpErr == nil || httpErr.Code != "invalid_request" {
		t.Fatalf("expected trailing data rejection, got %v", httpErr)
	}

	// Body > 16 KiB must be rejected
	rec = httptest.NewRecorder()
	huge := `{"sessionId":"` + strings.Repeat("a", maxJSONBodySize+64) + `"}`
	req = httptest.NewRequest(http.MethodPost, "/stop", bytes.NewBufferString(huge))
	req.Header.Set("Content-Type", "application/json")
	if httpErr := decodeJSONRequest(rec, req, &stopDst); httpErr == nil || httpErr.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 request_too_large, got %v", httpErr)
	}
}

func TestVerifyTrustedBinaryAndResolveBundledCore(t *testing.T) {
	uid := uint32(os.Getuid())
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}

	helperDir := filepath.Join(root, "opt", "clash-party", "resources", "helper")
	sidecarDir := filepath.Join(root, "opt", "clash-party", "resources", "sidecar")
	for _, dir := range []string{
		filepath.Join(root, "opt"),
		filepath.Join(root, "opt", "clash-party"),
		filepath.Join(root, "opt", "clash-party", "resources"),
		helperDir,
		sidecarDir,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	helperExe := filepath.Join(helperDir, "clash-party-helper")
	coreExe := filepath.Join(sidecarDir, "mihomo-smart")
	for _, bin := range []string{helperExe, coreExe} {
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(bin, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	stateDir := filepath.Join(root, "var", "lib", "clash-party")
	if err := os.MkdirAll(filepath.Join(root, "var", "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "var"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "var", "lib"), 0o755); err != nil {
		t.Fatal(err)
	}

	resolved, httpErr := resolveHelperCorePath(helperExe, stateDir, "mihomo-smart", root, uid)
	if httpErr != nil || resolved != coreExe {
		t.Fatalf("expected valid bundled core %q, got %q err=%v", coreExe, resolved, httpErr)
	}

	if _, httpErr := resolveHelperCorePath(helperExe, stateDir, "mihomo-unknown", root, uid); httpErr == nil || httpErr.Code != "unsupported_core" {
		t.Fatalf("expected unknown core rejection, got %v", httpErr)
	}

	// Unstaged mihomo-specific must be rejected until blessed via stageVerifiedCoreBinary
	if _, httpErr := resolveHelperCorePath(helperExe, stateDir, "mihomo-specific", root, uid); httpErr == nil || httpErr.Code != "core_verification_failed" {
		t.Fatalf("expected unstaged mihomo-specific rejection, got %v", httpErr)
	}

	// Stage valid ELF mihomo-specific -> accepted; symlink or non-ELF -> rejected
	userCoresDir := filepath.Join(t.TempDir(), "user-cores")
	if err := os.MkdirAll(userCoresDir, 0o700); err != nil {
		t.Fatal(err)
	}
	nonELF := filepath.Join(userCoresDir, "bad-script")
	if err := os.WriteFile(nonELF, []byte("#!/bin/sh\nid\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := stageVerifiedCoreBinary(nonELF, stateDir, uid, uid); err == nil {
		t.Fatalf("expected non-ELF binary rejection")
	}

	validELF := filepath.Join(userCoresDir, "mihomo-specific")
	elfPayload := append([]byte{0x7f, 'E', 'L', 'F'}, []byte("fake-mihomo-binary-payload")...)
	if err := os.WriteFile(validELF, elfPayload, 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkELF := filepath.Join(userCoresDir, "link-specific")
	if err := os.Symlink(validELF, symlinkELF); err != nil {
		t.Fatal(err)
	}
	if err := stageVerifiedCoreBinary(symlinkELF, stateDir, uid, uid); err == nil {
		t.Fatalf("expected symlink source core rejection")
	}
	if err := stageVerifiedCoreBinary(validELF, stateDir, uid+1, uid); err == nil {
		t.Fatalf("expected wrong-owner source core rejection")
	}
	if err := stageVerifiedCoreBinary(validELF, stateDir, uid, uid); err != nil {
		t.Fatalf("stageVerifiedCoreBinary failed: %v", err)
	}
	resolvedSpecific, httpErr := resolveHelperCorePath(helperExe, stateDir, "mihomo-specific", root, uid)
	wantSpecific := filepath.Join(stateDir, "cores", "mihomo-specific")
	if httpErr != nil || resolvedSpecific != wantSpecific {
		t.Fatalf("expected resolved blessed specific core %q, got %q err=%v", wantSpecific, resolvedSpecific, httpErr)
	}

	// Staged binary must have a distinct inode (never hardlinked) and remain immutable when user mutates source in place
	_, srcStat, err := lstatSys(validELF)
	if err != nil {
		t.Fatal(err)
	}
	_, dstStat, err := lstatSys(wantSpecific)
	if err != nil {
		t.Fatal(err)
	}
	if srcStat.Ino == dstStat.Ino {
		t.Fatalf("expected distinct inodes for source and staged core, both got %d", srcStat.Ino)
	}
	mutFile, err := os.OpenFile(validELF, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mutFile.WriteAt([]byte("MUTATED!"), 0); err != nil {
		_ = mutFile.Close()
		t.Fatal(err)
	}
	if err := mutFile.Close(); err != nil {
		t.Fatal(err)
	}
	stagedBytes, err := os.ReadFile(wantSpecific)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stagedBytes, elfPayload) {
		t.Fatalf("staged binary changed after in-place source mutation: got %q, want %q", stagedBytes, elfPayload)
	}

	cleanupBlessedCores(stateDir)
	if _, err := os.Lstat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("expected stateDir %q cleaned up, got err=%v", stateDir, err)
	}

	// Group-writable binary must be rejected
	if err := os.Chmod(coreExe, 0o775); err != nil {
		t.Fatal(err)
	}
	if _, httpErr := resolveHelperCorePath(helperExe, stateDir, "mihomo-smart", root, uid); httpErr == nil {
		t.Fatalf("expected group-writable binary rejection")
	}

	// Setuid binary must be rejected
	if err := os.Chmod(coreExe, 0o755|os.ModeSetuid); err != nil {
		t.Fatal(err)
	}
	if _, httpErr := resolveHelperCorePath(helperExe, stateDir, "mihomo-smart", root, uid); httpErr == nil {
		t.Fatalf("expected setuid binary rejection")
	}
	if err := os.Chmod(coreExe, 0o755); err != nil {
		t.Fatal(err)
	}

	// Symlinked core binary must be rejected
	symlinkCore := filepath.Join(sidecarDir, "mihomo")
	if err := os.Symlink(coreExe, symlinkCore); err != nil {
		t.Fatal(err)
	}
	if _, httpErr := resolveHelperCorePath(helperExe, stateDir, "mihomo", root, uid); httpErr == nil {
		t.Fatalf("expected symlinked core binary rejection")
	}

	// Group-writable ancestor directory must be rejected
	if err := os.Chmod(sidecarDir, 0o775); err != nil {
		t.Fatal(err)
	}
	if _, httpErr := resolveHelperCorePath(helperExe, stateDir, "mihomo-smart", root, uid); httpErr == nil {
		t.Fatalf("expected group-writable ancestor directory rejection")
	}
}

func TestVerifyOwnerDirectoryAndControllerSocketDir(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	base := t.TempDir()

	realWork := filepath.Join(base, "real-work")
	if err := os.Mkdir(realWork, 0o700); err != nil {
		t.Fatal(err)
	}
	linkWork := filepath.Join(base, "link-work")
	if err := os.Symlink(realWork, linkWork); err != nil {
		t.Fatal(err)
	}

	gotWork, err := verifyOwnerDirectory(linkWork, uid)
	if err != nil || gotWork != realWork {
		t.Fatalf("expected resolved owner workDir %q, got %q err=%v", realWork, gotWork, err)
	}
	if _, err := verifyOwnerDirectory(realWork, uid+99999); err == nil {
		t.Fatalf("expected wrong-owner workDir rejection")
	}

	runDir := filepath.Join(base, "run")
	if err := os.Mkdir(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionID := "abcdef0123456789abcdef0123456789"
	sockPath, err := ensureControllerSocketPath(runDir, uid, gid, sessionID)
	if err != nil {
		t.Fatalf("ensureControllerSocketPath failed: %v", err)
	}

	subDir := filepath.Dir(sockPath)
	info, err := os.Lstat(subDir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 controller directory, got %04o", info.Mode().Perm())
	}

	// Write target socket placeholder + sibling file; unlinkControllerSocket must only remove target
	sibling := filepath.Join(subDir, "keep.txt")
	if err := os.WriteFile(sockPath, []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sibling, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unlinkControllerSocket(runDir, uid, sessionID); err != nil {
		t.Fatalf("unlinkControllerSocket failed: %v", err)
	}
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected socket file removed, got err=%v", err)
	}
	if _, err := os.Lstat(sibling); err != nil {
		t.Fatalf("expected sibling file untouched, got err=%v", err)
	}

	// Symlinked core-<uid> directory must be rejected by O_NOFOLLOW
	badRunDir := filepath.Join(base, "bad-run")
	if err := os.Mkdir(badRunDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realWork, filepath.Join(badRunDir, filepath.Base(subDir))); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureControllerSocketPath(badRunDir, uid, gid, sessionID); err == nil {
		t.Fatalf("expected O_NOFOLLOW rejection on symlinked core-<uid> dir")
	}
}

func TestLookupUserAccountAndPasswdParsing(t *testing.T) {
	acc, err := parsePasswdEntry("alice:x:1001:1002:Alice:/home/alice:/bin/bash\n", 1001)
	if err != nil {
		t.Fatalf("parsePasswdEntry failed: %v", err)
	}
	if acc.UID != 1001 || acc.GID != 1002 || acc.Username != "alice" || acc.HomeDir != "/home/alice" {
		t.Fatalf("unexpected parsed account: %+v", acc)
	}

	selfAcc, err := lookupUserAccount(uint32(os.Getuid()))
	if err != nil {
		t.Fatalf("lookupUserAccount(self) failed: %v", err)
	}
	if selfAcc.UID != uint32(os.Getuid()) {
		t.Fatalf("expected uid %d, got %+v", os.Getuid(), selfAcc)
	}
}

func TestReclaimDirectoryTreeSkipsSymlinksHardlinksAndSpecialFiles(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	base := t.TempDir()

	workDir := filepath.Join(base, "work")
	outsideDir := filepath.Join(base, "outside")
	for _, dir := range []string{workDir, filepath.Join(workDir, "ruleset"), outsideDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cacheFile := filepath.Join(workDir, "cache.db")
	ruleFile := filepath.Join(workDir, "ruleset", "geosite.mrs")
	hardSrc := filepath.Join(outsideDir, "shared.bin")
	hardDst := filepath.Join(workDir, "hardlinked.bin")
	outsideTarget := filepath.Join(outsideDir, "secret.txt")

	for _, f := range []string{cacheFile, ruleFile, hardSrc, outsideTarget} {
		if err := os.WriteFile(f, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(hardSrc, hardDst); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideTarget, filepath.Join(workDir, "file-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(workDir, "dir-link")); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(workDir, "pipe.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}

	reclaimedInodes := make(map[uint64]bool)
	// Pass gid+1 so children (owned by gid) need reclaiming while workDir (owned by uid) passes root ownership check.
	reclaimDirectoryTree(workDir, uid, gid+1, func(fd int) error {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return err
		}
		reclaimedInodes[uint64(st.Ino)] = true
		return nil
	})

	inodeOf := func(p string) uint64 {
		_, st, err := lstatSys(p)
		if err != nil {
			t.Fatal(err)
		}
		return uint64(st.Ino)
	}

	for _, mustReclaim := range []string{cacheFile, filepath.Join(workDir, "ruleset"), ruleFile} {
		if !reclaimedInodes[inodeOf(mustReclaim)] {
			t.Fatalf("expected %s to be selected for ownership reclamation", mustReclaim)
		}
	}
	for _, mustSkip := range []string{hardDst, outsideTarget, outsideDir, fifoPath} {
		if reclaimedInodes[inodeOf(mustSkip)] {
			t.Fatalf("expected %s to be skipped by ownership reclamation", mustSkip)
		}
	}
	if len(reclaimedInodes) != 3 {
		t.Fatalf("expected exactly 3 reclaimed inodes, got %d", len(reclaimedInodes))
	}
}

func TestStageCoreDataCloneAndFallback(t *testing.T) {
	dir := t.TempDir()
	elfPayload := append([]byte{0x7f, 'E', 'L', 'F'}, []byte("reflink-or-fallback-core-payload")...)
	srcPath := filepath.Join(dir, "src-core")
	if err := os.WriteFile(srcPath, elfPayload, 0o755); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	// Fallback path when FICLONE returns EOPNOTSUPP or EXDEV (even after partial dirty dst bytes)
	for _, cloneErr := range []error{syscall.EOPNOTSUPP, syscall.EXDEV} {
		dst, err := os.CreateTemp(dir, "dst-fallback-*")
		if err != nil {
			t.Fatal(err)
		}
		err = stageCoreData(dst, src, int64(len(elfPayload)), func(dstFD, _ int) error {
			_, _ = syscall.Write(dstFD, []byte("dirty"))
			return cloneErr
		})
		_ = dst.Close()
		if err != nil {
			t.Fatalf("expected clean fallback on %v, got %v", cloneErr, err)
		}
		got, err := os.ReadFile(dst.Name())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, elfPayload) {
			t.Fatalf("unexpected fallback payload: got %q, want %q", got, elfPayload)
		}
	}

	// Post-clone verification must reject concurrent size change or corrupted ELF header
	dstBadSize, err := os.CreateTemp(dir, "dst-badsize-*")
	if err != nil {
		t.Fatal(err)
	}
	err = stageCoreData(dstBadSize, src, int64(len(elfPayload)), func(dstFD, _ int) error {
		_, writeErr := syscall.Write(dstFD, elfPayload[:len(elfPayload)-1])
		return writeErr
	})
	_ = dstBadSize.Close()
	if err == nil || !strings.Contains(err.Error(), "size changed") {
		t.Fatalf("expected post-clone size mismatch rejection, got %v", err)
	}

	dstBadMagic, err := os.CreateTemp(dir, "dst-badmagic-*")
	if err != nil {
		t.Fatal(err)
	}
	corrupted := append([]byte("NOPE"), elfPayload[4:]...)
	err = stageCoreData(dstBadMagic, src, int64(len(corrupted)), func(dstFD, _ int) error {
		_, writeErr := syscall.Write(dstFD, corrupted)
		return writeErr
	})
	_ = dstBadMagic.Close()
	if err == nil || !strings.Contains(err.Error(), "not an ELF binary") {
		t.Fatalf("expected post-clone non-ELF rejection, got %v", err)
	}
}
