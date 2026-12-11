//go:build linux

package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		fatalf("usage: clash-party-helper <serve|install|authorize-core|refresh-unit|uninstall|version>")
	}

	switch os.Args[1] {
	case "version":
		fmt.Println(version)
	case "install":
		if err := runInstall(os.Args[2:]); err != nil {
			fatalf("install failed: %v", err)
		}
	case "authorize-core":
		if err := runAuthorizeCore(os.Args[2:]); err != nil {
			fatalf("authorize-core failed: %v", err)
		}
	case "refresh-unit":
		if err := runRefreshUnit(); err != nil {
			fatalf("refresh-unit failed: %v", err)
		}
	case "uninstall":
		if err := runUninstall(); err != nil {
			fatalf("uninstall failed: %v", err)
		}
	case "serve":
		if err := runServe(os.Args[2:]); err != nil {
			fatalf("serve failed: %v", err)
		}
	default:
		fatalf("unknown subcommand %q", os.Args[1])
	}
}

func runServe(args []string) error {
	var devSocket string
	for i := 0; i < len(args); i++ {
		if args[i] == "--dev-socket" && i+1 < len(args) {
			devSocket = args[i+1]
			i++
		} else {
			return fmt.Errorf("unknown serve flag %q", args[i])
		}
	}

	var (
		unixLn      *net.UnixListener
		err         error
		trustedRoot = "/"
		trustedUID  = uint32(0)
		runDir      = helperRuntimeDir
		stateDir    = blessedStateDir
		unitDir     = systemdUnitDir
		ownerUID    uint32
	)

	if devSocket != "" {
		ownerUID = uint32(os.Getuid())
		trustedUID = ownerUID
		runDir = filepath.Dir(devSocket)
		stateDir = filepath.Join(runDir, "state")
		unitDir = ""
		unixLn, err = listenDevUnixSocket(devSocket)
		if err != nil {
			return err
		}
	} else {
		syscall.Umask(0o007)
		rawUID := strings.TrimSpace(os.Getenv("CLASH_PARTY_HELPER_OWNER_UID"))
		parsedUID, parseErr := strconv.ParseUint(rawUID, 10, 32)
		if parseErr != nil || parsedUID == 0 {
			return fmt.Errorf("invalid CLASH_PARTY_HELPER_OWNER_UID=%q", rawUID)
		}
		ownerUID = uint32(parsedUID)
		unixLn, err = adoptSystemdUnixListener()
		if err != nil {
			return err
		}
	}
	defer unixLn.Close()

	account, err := lookupUserAccount(ownerUID)
	if err != nil {
		return err
	}
	if rawGID := strings.TrimSpace(os.Getenv("CLASH_PARTY_HELPER_OWNER_GID")); rawGID != "" {
		if parsedGID, parseErr := strconv.ParseUint(rawGID, 10, 32); parseErr == nil && parsedGID > 0 {
			account.GID = uint32(parsedGID)
		}
	}

	selfExe, err := os.Executable()
	if err != nil {
		return err
	}
	realExe, err := filepath.EvalSymlinks(selfExe)
	if err != nil {
		return err
	}
	if devSocket != "" {
		trustedRoot = filepath.Dir(filepath.Dir(filepath.Dir(realExe)))
	}
	verifiedExe, err := verifyTrustedBinary(realExe, trustedRoot, trustedUID)
	if err != nil {
		return fmt.Errorf("helper executable verification failed: %w", err)
	}

	idleTimeout := 20 * time.Second
	if rawIdle := strings.TrimSpace(os.Getenv("CLASH_PARTY_HELPER_IDLE_TIMEOUT")); rawIdle != "" {
		if parsed, parseErr := time.ParseDuration(rawIdle); parseErr == nil {
			idleTimeout = parsed
		}
	}

	logger := newDiagLogger()
	logger.Printf("helper=%s version=%s owner=%d:%d", verifiedExe, version, account.UID, account.GID)

	srv := newHelperServer(version, account, supervisorConfig{
		HelperExe:   verifiedExe,
		TrustedRoot: trustedRoot,
		TrustedUID:  trustedUID,
		RunDir:      runDir,
		StateDir:    stateDir,
		UnitDir:     unitDir,
	}, idleTimeout, logger)

	return srv.Serve(unixLn)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
