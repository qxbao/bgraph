//go:build windows

package daemon

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"
)

// listenEndpoint binds a loopback-only TCP listener (127.0.0.1:0 by default) on Windows;
// the ephemeral port and random bearer token are stored in 0600 daemon.json under stateDir.
func listenEndpoint(_ string, explicitAddr string) (ln net.Listener, network, addr string, cleanup func(), err error) {
	bind := strings.TrimSpace(explicitAddr)
	if bind == "" {
		bind = "127.0.0.1:0"
	}
	bind = strings.TrimPrefix(bind, "http://")
	if !isLoopbackAddr(bind) {
		return nil, "", "", nil, fmt.Errorf("daemon: refusing non-loopback bind address %q (use 127.0.0.1:<port>)", explicitAddr)
	}
	l, err := net.Listen("tcp", bind)
	if err != nil {
		return nil, "", "", nil, err
	}
	return l, "tcp", l.Addr().String(), func() {}, nil
}

// dialEndpoint dials a loopback TCP daemon endpoint on Windows.
func dialEndpoint(ctx context.Context, info EndpointInfo) (net.Conn, error) {
	if info.Network != "tcp" {
		return nil, fmt.Errorf("daemon: unsupported network %q on windows", info.Network)
	}
	if !isLoopbackAddr(info.Address) {
		return nil, fmt.Errorf("daemon: refusing non-loopback dial target %q", info.Address)
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	return d.DialContext(ctx, "tcp", info.Address)
}
