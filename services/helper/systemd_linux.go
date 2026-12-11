//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	systemdUnitDir   = "/etc/systemd/system"
	socketUnitName   = "clash-party-helper.socket"
	serviceUnitName  = "clash-party-helper.service"
	helperRuntimeDir = "/run/clash-party"
	helperSocketPath = "/run/clash-party/helper.sock"
)

func quotedUnitArg(arg string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(arg); i++ {
		switch arg[i] {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteByte(arg[i])
		case '%':
			b.WriteString("%%")
		default:
			b.WriteByte(arg[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

func renderSocketUnit(ownerGID uint32) string {
	return fmt.Sprintf(`[Unit]
Description=Clash Party Privileged Helper Socket

[Socket]
ListenStream=%s
SocketUser=root
SocketGroup=%d
SocketMode=0660
DirectoryMode=0755
Accept=no
Backlog=64

[Install]
WantedBy=sockets.target
`, helperSocketPath, ownerGID)
}

func renderServiceUnit(helperPath string, ownerUID, ownerGID uint32) string {
	return fmt.Sprintf(`[Unit]
Description=Clash Party Privileged Helper Service
Requires=%s
After=%s nftables.service iptables.service
StartLimitIntervalSec=60
StartLimitBurst=5

[Service]
Type=simple
ExecStart=%s serve
UMask=0007
Environment=CLASH_PARTY_HELPER_OWNER_UID=%d
Environment=CLASH_PARTY_HELPER_OWNER_GID=%d
Environment=CLASH_PARTY_HELPER_IDLE_TIMEOUT=20s
KillMode=control-group
TimeoutStopSec=8s
Restart=on-failure
RestartSec=2s
`, socketUnitName, socketUnitName, quotedUnitArg(helperPath), ownerUID, ownerGID)
}

func readInstalledUnitOwnerUID(servicePath string) (uint32, bool, error) {
	raw, err := os.ReadFile(servicePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	const prefix = "Environment=CLASH_PARTY_HELPER_OWNER_UID="
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, prefix) {
			val := strings.TrimSpace(strings.TrimPrefix(line, prefix))
			existingUID, parseErr := strconv.ParseUint(val, 10, 32)
			if parseErr == nil && existingUID > 0 {
				return uint32(existingUID), true, nil
			}
		}
	}
	return 0, false, nil
}

func checkExistingUnitOwner(servicePath string, targetOwnerUID uint32) error {
	existingUID, found, err := readInstalledUnitOwnerUID(servicePath)
	if err != nil || !found {
		return err
	}
	if existingUID != targetOwnerUID {
		return fmt.Errorf("already_installed_for_other_user: service is owned by uid %d", existingUID)
	}
	return nil
}

func areInstalledUnitsUpToDate(unitDir, helperExe string, ownerUID, ownerGID uint32) bool {
	if unitDir == "" {
		return true
	}
	socketRaw, err := os.ReadFile(filepath.Join(unitDir, socketUnitName))
	if err != nil || string(socketRaw) != renderSocketUnit(ownerGID) {
		return false
	}
	serviceRaw, err := os.ReadFile(filepath.Join(unitDir, serviceUnitName))
	if err != nil || string(serviceRaw) != renderServiceUnit(helperExe, ownerUID, ownerGID) {
		return false
	}
	return true
}

func resolveInvokerOwnerUID() (uint32, error) {
	for _, key := range []string{"PKEXEC_UID", "SUDO_UID", "CLASH_PARTY_HELPER_OWNER_UID"} {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			continue
		}
		uid, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || uid == 0 {
			return 0, fmt.Errorf("invalid non-root owner uid in %s=%q", key, raw)
		}
		return uint32(uid), nil
	}
	return 0, fmt.Errorf("missing non-root caller UID (PKEXEC_UID or SUDO_UID)")
}

func atomicWriteUnitFile(targetPath, content string) error {
	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, ".clash-party-unit-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func writeAndActivateUnits(ownerUID uint32) error {
	account, err := lookupUserAccount(ownerUID)
	if err != nil {
		return err
	}
	if account.GID == 0 {
		return fmt.Errorf("refusing to bind helper socket to root group (gid 0)")
	}

	selfExe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	realExe, err := filepath.EvalSymlinks(selfExe)
	if err != nil {
		return fmt.Errorf("eval symlinks for %q: %w", selfExe, err)
	}
	verifiedExe, err := verifyTrustedBinary(realExe, "/", 0)
	if err != nil {
		return fmt.Errorf("untrusted helper path: %w", err)
	}

	socketPath := filepath.Join(systemdUnitDir, socketUnitName)
	servicePath := filepath.Join(systemdUnitDir, serviceUnitName)
	if err := checkExistingUnitOwner(servicePath, account.UID); err != nil {
		return err
	}

	if err := atomicWriteUnitFile(socketPath, renderSocketUnit(account.GID)); err != nil {
		return fmt.Errorf("write %s: %w", socketPath, err)
	}
	if err := atomicWriteUnitFile(servicePath, renderServiceUnit(verifiedExe, account.UID, account.GID)); err != nil {
		return fmt.Errorf("write %s: %w", servicePath, err)
	}

	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("systemctl", "enable", socketUnitName).CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl enable %s: %v (%s)", socketUnitName, err, strings.TrimSpace(string(out)))
	}
	_ = exec.Command("systemctl", "stop", serviceUnitName).Run()
	if out, err := exec.Command("systemctl", "restart", socketUnitName).CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl restart %s: %v (%s)", socketUnitName, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runInstall(args []string) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("install requires root privileges")
	}
	var specificCorePath string
	for i := 0; i < len(args); i++ {
		if args[i] == "--specific-core" && i+1 < len(args) {
			specificCorePath = args[i+1]
			i++
		} else {
			return fmt.Errorf("unknown install flag %q", args[i])
		}
	}
	ownerUID, err := resolveInvokerOwnerUID()
	if err != nil {
		return err
	}
	if err := checkExistingUnitOwner(filepath.Join(systemdUnitDir, serviceUnitName), ownerUID); err != nil {
		return err
	}
	if specificCorePath != "" {
		if err := stageVerifiedCoreBinary(specificCorePath, blessedStateDir, ownerUID, 0); err != nil {
			return err
		}
	}
	return writeAndActivateUnits(ownerUID)
}

func runAuthorizeCore(args []string) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("authorize-core requires root privileges")
	}
	if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
		return fmt.Errorf("usage: clash-party-helper authorize-core <core-path>")
	}
	ownerUID, err := resolveInvokerOwnerUID()
	if err != nil {
		return err
	}
	if err := checkExistingUnitOwner(filepath.Join(systemdUnitDir, serviceUnitName), ownerUID); err != nil {
		return err
	}
	return stageVerifiedCoreBinary(args[0], blessedStateDir, ownerUID, 0)
}

func runRefreshUnit() error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("refresh-unit requires root privileges")
	}
	servicePath := filepath.Join(systemdUnitDir, serviceUnitName)
	ownerUID, found, err := readInstalledUnitOwnerUID(servicePath)
	if err != nil || !found {
		return err
	}
	return writeAndActivateUnits(ownerUID)
}

func runUninstall() error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("uninstall requires root privileges")
	}
	_ = exec.Command("systemctl", "disable", "--now", socketUnitName, serviceUnitName).Run()
	_ = os.Remove(filepath.Join(systemdUnitDir, socketUnitName))
	_ = os.Remove(filepath.Join(systemdUnitDir, serviceUnitName))
	_ = exec.Command("systemctl", "daemon-reload").Run()
	_ = os.Remove(helperSocketPath)
	if matches, err := filepath.Glob(filepath.Join(helperRuntimeDir, "core-*")); err == nil {
		for _, m := range matches {
			_ = os.Remove(m)
		}
	}
	_ = os.Remove(helperRuntimeDir)
	cleanupBlessedCores(blessedStateDir)
	return nil
}
