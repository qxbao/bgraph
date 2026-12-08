//go:build !windows

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// maxUnixSockPath stays safely below Linux (108) and macOS (104) sun_path limits.
const maxUnixSockPath = 95

// listenEndpoint creates a 0600 Unix domain socket listener on Linux/macOS (or loopback TCP if explicitly requested).
func listenEndpoint(stateDir, explicitAddr string) (ln net.Listener, network, addr string, cleanup func(), err error) {
	if explicitAddr != "" && !strings.HasPrefix(explicitAddr, "unix://") && isLoopbackAddr(explicitAddr) {
		l, lerr := net.Listen("tcp", explicitAddr)
		if lerr != nil {
			return nil, "", "", nil, lerr
		}
		return l, "tcp", l.Addr().String(), func() {}, nil
	}

	sockPath := ""
	if explicitAddr != "" {
		sockPath = strings.TrimPrefix(explicitAddr, "unix://")
	} else {
		cand := filepath.Join(stateDir, "daemon.sock")
		if len(cand) <= maxUnixSockPath {
			sockPath = cand
		} else {
			h := sha256.Sum256([]byte(stateDir))
			// Place the short fallback socket inside a 0700 per-user directory so there is no world-accessible /tmp window.
			sockDir := filepath.Join(os.TempDir(), fmt.Sprintf("bgraph-u%d", os.Getuid()))
			sockPath = filepath.Join(sockDir, "d-"+hex.EncodeToString(h[:8])+".sock")
		}
	}
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		return nil, "", "", nil, err
	}
	// If an existing socket file responds to dial, refuse to clobber a live daemon; otherwise remove the stale socket.
	if _, statErr := os.Stat(sockPath); statErr == nil {
		if conn, derr := net.DialTimeout("unix", sockPath, 200*time.Millisecond); derr == nil {
			conn.Close()
			return nil, "", "", nil, fmt.Errorf("daemon already listening on %s", sockPath)
		}
		_ = os.Remove(sockPath)
	}
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, "", "", nil, err
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		l.Close()
		_ = os.Remove(sockPath)
		return nil, "", "", nil, fmt.Errorf("chmod socket %s: %w", sockPath, err)
	}
	return l, "unix", sockPath, func() { _ = os.Remove(sockPath) }, nil
}

// dialEndpoint dials a Unix domain socket or loopback TCP daemon endpoint.
func dialEndpoint(ctx context.Context, info EndpointInfo) (net.Conn, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	switch info.Network {
	case "unix":
		return d.DialContext(ctx, "unix", info.Address)
	case "tcp":
		if !isLoopbackAddr(info.Address) {
			return nil, fmt.Errorf("daemon: refusing non-loopback dial target %q", info.Address)
		}
		return d.DialContext(ctx, "tcp", info.Address)
	default:
		return nil, fmt.Errorf("daemon: unsupported network %q", info.Network)
	}
}
