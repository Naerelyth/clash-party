//go:build linux

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

const (
	blessedStateDir    = "/var/lib/clash-party"
	specificCoreName   = "mihomo-specific"
	maxBlessedCoreSize = 256 * 1024 * 1024
)

type userAccount struct {
	UID      uint32
	GID      uint32
	Username string
	HomeDir  string
}

func verifyTrustedBinary(targetPath, trustedRoot string, expectedUID uint32) (string, error) {
	if !filepath.IsAbs(targetPath) {
		return "", fmt.Errorf("binary path %q must be absolute", targetPath)
	}
	cleanTarget := filepath.Clean(targetPath)
	if cleanTarget != targetPath {
		return "", fmt.Errorf("binary path %q must be canonical", targetPath)
	}

	cleanRoot := filepath.Clean(trustedRoot)
	if !filepath.IsAbs(cleanRoot) {
		return "", fmt.Errorf("trusted root %q must be absolute", trustedRoot)
	}
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("binary path %q is outside trusted root %q", cleanTarget, cleanRoot)
	}

	if err := verifyTrustedDir(cleanRoot, expectedUID); err != nil {
		return "", err
	}

	parts := strings.Split(filepath.Dir(rel), string(filepath.Separator))
	current := cleanRoot
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		if err := verifyTrustedDir(current, expectedUID); err != nil {
			return "", err
		}
	}

	info, st, err := lstatSys(cleanTarget)
	if err != nil {
		return "", fmt.Errorf("lstat %q: %w", cleanTarget, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("binary %q must be a regular file (not symlink or special file)", cleanTarget)
	}
	if st.Uid != expectedUID {
		return "", fmt.Errorf("binary %q owned by uid %d, want %d", cleanTarget, st.Uid, expectedUID)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("binary %q has group/other write permissions (%04o)", cleanTarget, info.Mode().Perm())
	}
	if info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return "", fmt.Errorf("binary %q must not carry setuid or setgid bits", cleanTarget)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("binary %q is not executable", cleanTarget)
	}
	return cleanTarget, nil
}

func verifyTrustedDir(dirPath string, expectedUID uint32) error {
	info, st, err := lstatSys(dirPath)
	if err != nil {
		return fmt.Errorf("lstat directory %q: %w", dirPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("ancestor %q must be a real directory", dirPath)
	}
	if st.Uid != expectedUID {
		return fmt.Errorf("directory %q owned by uid %d, want %d", dirPath, st.Uid, expectedUID)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("directory %q is group/other writable (%04o)", dirPath, info.Mode().Perm())
	}
	return nil
}

func resolveHelperCorePath(helperExePath, stateDir, coreName, trustedRoot string, expectedUID uint32) (string, *httpError) {
	if !isAllowedHelperCore(coreName) {
		return "", newHTTPError(400, "unsupported_core", fmt.Sprintf("core %q is not an allowed helper core", coreName))
	}
	verifiedHelper, err := verifyTrustedBinary(helperExePath, trustedRoot, expectedUID)
	if err != nil {
		return "", newHTTPError(500, "core_verification_failed", fmt.Sprintf("helper binary verification failed: %v", err))
	}
	var candidate string
	if coreName == specificCoreName {
		if stateDir == "" {
			stateDir = blessedStateDir
		}
		candidate = filepath.Join(stateDir, "cores", specificCoreName)
	} else {
		resourcesDir := filepath.Dir(filepath.Dir(verifiedHelper))
		candidate = filepath.Join(resourcesDir, "sidecar", coreName)
	}
	verifiedCore, err := verifyTrustedBinary(candidate, trustedRoot, expectedUID)
	if err != nil {
		return "", newHTTPError(400, "core_verification_failed", err.Error())
	}
	return verifiedCore, nil
}

func stageVerifiedCoreBinary(srcPath, stateDir string, ownerUID, dstOwnerUID uint32) error {
	if !filepath.IsAbs(srcPath) {
		return fmt.Errorf("source core path %q must be absolute", srcPath)
	}
	if !filepath.IsAbs(stateDir) {
		return fmt.Errorf("state directory %q must be absolute", stateDir)
	}

	srcFD, err := syscall.Open(
		srcPath,
		syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC,
		0,
	)
	if err != nil {
		return fmt.Errorf("open source core %q: %w", srcPath, err)
	}
	srcFile := os.NewFile(uintptr(srcFD), srcPath)
	defer srcFile.Close()

	var st syscall.Stat_t
	if err := syscall.Fstat(srcFD, &st); err != nil {
		return fmt.Errorf("fstat source core %q: %w", srcPath, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return fmt.Errorf("source core %q must be a regular file", srcPath)
	}
	if st.Uid != ownerUID {
		return fmt.Errorf("source core %q owned by uid %d, want %d", srcPath, st.Uid, ownerUID)
	}
	if st.Size < 4 || st.Size > maxBlessedCoreSize {
		return fmt.Errorf("source core %q has invalid size %d", srcPath, st.Size)
	}

	var magic [4]byte
	if _, err := srcFile.ReadAt(magic[:], 0); err != nil {
		return fmt.Errorf("read header of %q: %w", srcPath, err)
	}
	if !bytes.Equal(magic[:], []byte{0x7f, 'E', 'L', 'F'}) {
		return fmt.Errorf("source core %q is not an ELF binary", srcPath)
	}

	cleanStateDir := filepath.Clean(stateDir)
	parentDir := filepath.Dir(cleanStateDir)
	if err := verifyTrustedDir(parentDir, dstOwnerUID); err != nil {
		return err
	}
	coresDir := filepath.Join(cleanStateDir, "cores")
	for _, dir := range []string{cleanStateDir, coresDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("mkdir %q: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			return fmt.Errorf("chmod %q: %w", dir, err)
		}
		if err := verifyTrustedDir(dir, dstOwnerUID); err != nil {
			return err
		}
	}

	tmp, err := os.CreateTemp(coresDir, ".mihomo-specific-*")
	if err != nil {
		return fmt.Errorf("create staging file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := stageCoreData(tmp, srcFile, st.Size, tryCloneFile); err != nil {
		_ = tmp.Close()
		return err
	}
	if dstOwnerUID == 0 && os.Geteuid() == 0 {
		if err := tmp.Chown(0, 0); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("chown staged core: %w", err)
		}
	}
	if err := tmp.Chmod(0o755); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod staged core: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync staged core: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close staged core: %w", err)
	}
	if err := os.Rename(tmpPath, filepath.Join(coresDir, specificCoreName)); err != nil {
		return fmt.Errorf("commit staged core: %w", err)
	}
	if os.Geteuid() == 0 {
		_ = syscall.Removexattr(fmt.Sprintf("/proc/self/fd/%d", srcFD), "security.capability")
	}
	cleanup = false
	return nil
}

func ficloneIoctlOp() uintptr {
	switch runtime.GOARCH {
	case "mips", "mipsle", "mips64", "mips64le", "ppc", "ppc64", "ppc64le", "sparc", "sparc64":
		return 0x80049409
	default:
		return 0x40049409
	}
}

func tryCloneFile(dstFD, srcFD int) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(dstFD), ficloneIoctlOp(), uintptr(srcFD))
	if errno != 0 {
		return errno
	}
	return nil
}

func stageCoreData(dst, src *os.File, expectedSize int64, cloneFn func(dstFD, srcFD int) error) error {
	if err := cloneFn(int(dst.Fd()), int(src.Fd())); err != nil {
		if err := dst.Truncate(0); err != nil {
			return fmt.Errorf("reset staging file after clone fallback: %w", err)
		}
		if _, err := dst.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("rewind staging file after clone fallback: %w", err)
		}
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("rewind source core: %w", err)
		}
		written, err := io.Copy(dst, io.LimitReader(src, expectedSize+1))
		if err != nil {
			return fmt.Errorf("copy core binary: %w", err)
		}
		if written != expectedSize {
			return fmt.Errorf("source core size changed during copy (%d != %d)", written, expectedSize)
		}
	}

	dstInfo, err := dst.Stat()
	if err != nil {
		return fmt.Errorf("fstat staged core: %w", err)
	}
	if dstInfo.Size() != expectedSize {
		return fmt.Errorf("source core size changed during staging (%d != %d)", dstInfo.Size(), expectedSize)
	}
	var magic [4]byte
	if _, err := dst.ReadAt(magic[:], 0); err != nil {
		return fmt.Errorf("verify staged header: %w", err)
	}
	if !bytes.Equal(magic[:], []byte{0x7f, 'E', 'L', 'F'}) {
		return fmt.Errorf("staged core is not an ELF binary")
	}
	return nil
}

func cleanupBlessedCores(stateDir string) {
	if stateDir == "" {
		return
	}
	cleanStateDir := filepath.Clean(stateDir)
	coresDir := filepath.Join(cleanStateDir, "cores")
	_ = os.Remove(filepath.Join(coresDir, specificCoreName))
	_ = os.Remove(coresDir)
	_ = os.Remove(cleanStateDir)
}

func verifyOwnerDirectory(dirPath string, ownerUID uint32) (string, error) {
	if !filepath.IsAbs(dirPath) {
		return "", fmt.Errorf("directory %q must be an absolute path", dirPath)
	}
	realPath, err := filepath.EvalSymlinks(filepath.Clean(dirPath))
	if err != nil {
		return "", fmt.Errorf("resolve directory %q: %w", dirPath, err)
	}
	info, err := os.Stat(realPath)
	if err != nil {
		return "", fmt.Errorf("stat directory %q: %w", realPath, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("path %q is not a directory", realPath)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != ownerUID {
		gotUID := uint32(0)
		if ok {
			gotUID = st.Uid
		}
		return "", fmt.Errorf("directory %q owned by uid %d, want %d", realPath, gotUID, ownerUID)
	}
	return realPath, nil
}

func ensureControllerSocketPath(runBaseDir string, ownerUID, ownerGID uint32, sessionID string) (string, error) {
	if !isValidSessionID(sessionID) {
		return "", fmt.Errorf("invalid sessionId %q", sessionID)
	}
	baseFD, err := syscall.Open(runBaseDir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("open runtime base dir %q: %w", runBaseDir, err)
	}
	defer syscall.Close(baseFD)

	subDirName := fmt.Sprintf("core-%d", ownerUID)
	if err := syscall.Mkdirat(baseFD, subDirName, 0o700); err != nil && !errors.Is(err, syscall.EEXIST) {
		return "", fmt.Errorf("mkdirat %s: %w", subDirName, err)
	}

	subFD, err := syscall.Openat(baseFD, subDirName, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("openat %s: %w", subDirName, err)
	}
	defer syscall.Close(subFD)

	var st syscall.Stat_t
	if err := syscall.Fstat(subFD, &st); err != nil {
		return "", fmt.Errorf("fstat %s: %w", subDirName, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return "", fmt.Errorf("%s is not a directory", subDirName)
	}

	if os.Geteuid() == 0 {
		if st.Uid != 0 && st.Uid != ownerUID {
			return "", fmt.Errorf("%s is owned by unexpected uid %d", subDirName, st.Uid)
		}
		if st.Uid != ownerUID || st.Gid != ownerGID {
			if err := syscall.Fchown(subFD, int(ownerUID), int(ownerGID)); err != nil {
				return "", fmt.Errorf("fchown %s: %w", subDirName, err)
			}
		}
	} else if st.Uid != ownerUID {
		return "", fmt.Errorf("%s owned by uid %d, want %d", subDirName, st.Uid, ownerUID)
	}

	if st.Mode&0o7777 != 0o700 {
		if err := syscall.Fchmod(subFD, 0o700); err != nil {
			return "", fmt.Errorf("fchmod %s: %w", subDirName, err)
		}
	}

	sockName := fmt.Sprintf("mihomo-%s.sock", sessionID)
	if err := syscall.Unlinkat(subFD, sockName); err != nil && !errors.Is(err, syscall.ENOENT) {
		return "", fmt.Errorf("unlink stale socket %s: %w", sockName, err)
	}
	return filepath.Join(runBaseDir, subDirName, sockName), nil
}

func unlinkControllerSocket(runBaseDir string, ownerUID uint32, sessionID string) error {
	if !isValidSessionID(sessionID) {
		return fmt.Errorf("invalid sessionId %q", sessionID)
	}
	baseFD, err := syscall.Open(runBaseDir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return fmt.Errorf("open runtime base dir %q: %w", runBaseDir, err)
	}
	defer syscall.Close(baseFD)

	subDirName := fmt.Sprintf("core-%d", ownerUID)
	subFD, err := syscall.Openat(baseFD, subDirName, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return fmt.Errorf("openat %s: %w", subDirName, err)
	}
	defer syscall.Close(subFD)

	var st syscall.Stat_t
	if err := syscall.Fstat(subFD, &st); err != nil {
		return fmt.Errorf("fstat %s: %w", subDirName, err)
	}
	if st.Uid != ownerUID {
		return fmt.Errorf("%s owned by uid %d, want %d", subDirName, st.Uid, ownerUID)
	}

	sockName := fmt.Sprintf("mihomo-%s.sock", sessionID)
	if err := syscall.Unlinkat(subFD, sockName); err != nil && !errors.Is(err, syscall.ENOENT) {
		return fmt.Errorf("unlinkat %s: %w", sockName, err)
	}
	return nil
}

const maxReclaimDepth = 16

func reclaimDirectoryOwnership(rootDir string, ownerUID, ownerGID uint32) {
	if os.Geteuid() != 0 || ownerUID == 0 || rootDir == "" {
		return
	}
	reclaimDirectoryTree(rootDir, ownerUID, ownerGID, func(fd int) error {
		return syscall.Fchown(fd, int(ownerUID), int(ownerGID))
	})
}

func reclaimDirectoryTree(rootDir string, ownerUID, ownerGID uint32, reclaimFD func(fd int) error) {
	rootFD, err := syscall.Open(
		rootDir,
		syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC,
		0,
	)
	if err != nil {
		return
	}
	defer syscall.Close(rootFD)

	var rootSt syscall.Stat_t
	if err := syscall.Fstat(rootFD, &rootSt); err != nil {
		return
	}
	if rootSt.Mode&syscall.S_IFMT != syscall.S_IFDIR || rootSt.Uid != ownerUID {
		return
	}
	reclaimChildrenAt(rootFD, ownerUID, ownerGID, 0, reclaimFD)
}

func reclaimChildrenAt(dirFD int, ownerUID, ownerGID uint32, depth int, reclaimFD func(fd int) error) {
	if depth >= maxReclaimDepth {
		return
	}
	listFD, err := syscall.Openat(
		dirFD,
		".",
		syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC,
		0,
	)
	if err != nil {
		return
	}
	dirFile := os.NewFile(uintptr(listFD), ".")
	names, readErr := dirFile.Readdirnames(-1)
	_ = dirFile.Close()
	if readErr != nil && len(names) == 0 {
		return
	}

	for _, name := range names {
		if name == "" || name == "." || name == ".." {
			continue
		}
		childFD, err := syscall.Openat(
			dirFD,
			name,
			syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC,
			0,
		)
		if err != nil {
			continue
		}
		var st syscall.Stat_t
		if err := syscall.Fstat(childFD, &st); err != nil {
			_ = syscall.Close(childFD)
			continue
		}
		switch st.Mode & syscall.S_IFMT {
		case syscall.S_IFDIR:
			if st.Uid != ownerUID || st.Gid != ownerGID {
				_ = reclaimFD(childFD)
			}
			reclaimChildrenAt(childFD, ownerUID, ownerGID, depth+1, reclaimFD)
		case syscall.S_IFREG:
			if st.Nlink <= 1 && (st.Uid != ownerUID || st.Gid != ownerGID) {
				_ = reclaimFD(childFD)
			}
		}
		_ = syscall.Close(childFD)
	}
}

func lookupUserAccount(uid uint32) (userAccount, error) {
	uidStr := strconv.FormatUint(uint64(uid), 10)
	if u, err := user.LookupId(uidStr); err == nil {
		gid, parseErr := strconv.ParseUint(u.Gid, 10, 32)
		if parseErr == nil {
			return userAccount{
				UID:      uid,
				GID:      uint32(gid),
				Username: u.Username,
				HomeDir:  u.HomeDir,
			}, nil
		}
	}

	if out, err := exec.Command("getent", "passwd", uidStr).Output(); err == nil {
		if acc, parseErr := parsePasswdEntry(strings.TrimSpace(string(out)), uid); parseErr == nil {
			return acc, nil
		}
	}

	gidOut, err := exec.Command("id", "-g", uidStr).Output()
	if err != nil {
		return userAccount{}, fmt.Errorf("lookup user uid %d failed: %w", uid, err)
	}
	gid, err := strconv.ParseUint(strings.TrimSpace(string(gidOut)), 10, 32)
	if err != nil {
		return userAccount{}, fmt.Errorf("parse gid for uid %d: %w", uid, err)
	}
	username := uidStr
	if nameOut, nameErr := exec.Command("id", "-un", uidStr).Output(); nameErr == nil {
		if trimmed := strings.TrimSpace(string(nameOut)); trimmed != "" {
			username = trimmed
		}
	}
	return userAccount{
		UID:      uid,
		GID:      uint32(gid),
		Username: username,
		HomeDir:  "/tmp",
	}, nil
}

func parsePasswdEntry(line string, expectedUID uint32) (userAccount, error) {
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = line[:idx]
	}
	fields := strings.Split(line, ":")
	if len(fields) < 7 {
		return userAccount{}, fmt.Errorf("malformed passwd entry")
	}
	uid, err := strconv.ParseUint(fields[2], 10, 32)
	if err != nil || uint32(uid) != expectedUID {
		return userAccount{}, fmt.Errorf("passwd uid mismatch")
	}
	gid, err := strconv.ParseUint(fields[3], 10, 32)
	if err != nil {
		return userAccount{}, fmt.Errorf("invalid passwd gid: %w", err)
	}
	home := fields[5]
	if home == "" {
		home = "/tmp"
	}
	return userAccount{
		UID:      expectedUID,
		GID:      uint32(gid),
		Username: fields[0],
		HomeDir:  home,
	}, nil
}

func lstatSys(p string) (os.FileInfo, *syscall.Stat_t, error) {
	info, err := os.Lstat(p)
	if err != nil {
		return nil, nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, nil, fmt.Errorf("missing stat_t for %q", p)
	}
	return info, st, nil
}
