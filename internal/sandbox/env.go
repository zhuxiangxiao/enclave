package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zhuxiangxiao/enclave/v3/internal/config"
)

// SharedTmpProxySocketPath is the well-known /tmp socket path used when an external
// sandbox remaps $HOME (such as Gemini Desktop) and shares /tmp with the host.
const SharedTmpProxySocketPath = "/tmp/enclave.sock"

// SocketPath returns the path for the daemon's Unix Domain Socket.
func SocketPath() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("enclave-unboxexec-%d.sock", os.Getpid()))
}

// ConfigDumpPath returns the path for the effective config dump file.
func ConfigDumpPath() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("enclave-config-%d.toml", os.Getpid()))
}

// DefaultProxySocketPath returns the default socket path for the enclave proxy.
// If ENCLAVE_UNBOXEXEC_SOCK environment variable is set, it returns its value.
// Otherwise, it returns proxy.sock inside the user config directory (~/.config/enclave/proxy.sock).
func DefaultProxySocketPath() string {
	if sock := os.Getenv("ENCLAVE_UNBOXEXEC_SOCK"); sock != "" {
		return sock
	}
	return filepath.Join(config.UserConfigDir(), "proxy.sock")
}

// ResolveUnboxexecSocketPath resolves the daemon socket path for `enclave unboxexec`.
// When $HOME is remapped inside an external sandbox and neither --socket nor ENCLAVE_UNBOXEXEC_SOCK
// is provided, it checks the default user config socket first and falls back to /tmp/enclave.sock
// if an active socket or filesystem spool exists there.
func ResolveUnboxexecSocketPath(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if sock := os.Getenv("ENCLAVE_UNBOXEXEC_SOCK"); sock != "" {
		return sock
	}
	if spool := os.Getenv("ENCLAVE_UNBOXEXEC_SPOOL"); spool != "" {
		if trimmed, ok := strings.CutSuffix(spool, ".spool"); ok && trimmed != "" {
			return trimmed
		}
		return spool
	}

	defaultSock := filepath.Join(config.UserConfigDir(), "proxy.sock")
	if pathOrSpoolExists(defaultSock) {
		return defaultSock
	}
	if pathOrSpoolExists(SharedTmpProxySocketPath) {
		return SharedTmpProxySocketPath
	}
	return defaultSock
}

func pathOrSpoolExists(sockPath string) bool {
	if sockPath == "" {
		return false
	}
	if _, err := os.Lstat(sockPath); err == nil {
		return true
	}
	if _, err := os.Lstat(sockPath + ".spool"); err == nil {
		return true
	}
	return false
}
