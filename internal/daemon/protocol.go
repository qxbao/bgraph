// Package daemon implements bgraph's optional cross-OS warm daemon (`bgraph serve`) and client/proxy
// (`bgraph mcp --remote` with `--local-fallback`).
//
// Transport is 100% pure Go stdlib net + HTTP/JSON-RPC:
//   - Linux/macOS (daemon_unix.go): Unix domain socket (0600) + 0600 per-user daemon.json metadata & bearer token.
//   - Windows (daemon_windows.go): loopback 127.0.0.1:0 TCP listener + 0600 per-user daemon.json token/port file.
package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/qxbao/bgraph/internal/model"
)

// InfoFileName is the per-user endpoint descriptor stored inside the state directory (0600 permissions).
const InfoFileName = "daemon.json"

// ProtocolVersion identifies the daemon wire schema.
const ProtocolVersion = "1"

// JSON-RPC 2.0 method names exposed over POST /rpc.
const (
	MethodHealth     = "health"
	MethodMCPCall    = "mcp.call"
	MethodSelect     = "select"
	MethodDependents = "dependents"
	MethodUnresolved = "unresolved"
	MethodIndex      = "index"
	MethodRepoStatus = "repo_status"
	MethodShutdown   = "shutdown"
)

// EndpointInfo describes a running daemon endpoint and its authentication token.
type EndpointInfo struct {
	Version   string    `json:"version"`
	Network   string    `json:"network"` // "unix" or "tcp"
	Address   string    `json:"address"` // socket path or "127.0.0.1:<port>"
	Token     string    `json:"token"`
	PID       int       `json:"pid"`
	Root      string    `json:"root"`
	StateDir  string    `json:"state_dir,omitempty"`
	StartedAt time.Time `json:"started_at"`
}

// RPCRequest is a JSON-RPC 2.0 request envelope.
type RPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// RPCError is a JSON-RPC 2.0 error payload.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return e.Message }

// RPCResponse is a JSON-RPC 2.0 response envelope.
type RPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// HealthResult is returned by GET /health and JSON-RPC "health".
type HealthResult struct {
	OK       bool   `json:"ok"`
	Version  string `json:"version"`
	PID      int    `json:"pid"`
	Root     string `json:"root"`
	Network  string `json:"network"`
	Address  string `json:"address"`
	UptimeMS int64  `json:"uptime_ms"`
}

// MCPCallParams is the parameter payload for JSON-RPC "mcp.call".
type MCPCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// MCPCallResult is the result payload for JSON-RPC "mcp.call".
type MCPCallResult struct {
	Text       string          `json:"text"`
	Structured json.RawMessage `json:"structured,omitempty"`
	TextOnly   bool            `json:"text_only,omitempty"`
	IsError    bool            `json:"is_error,omitempty"`
	Error      string          `json:"error,omitempty"`
}

// RevParams passes an optional git revision ("" = working tree).
type RevParams struct {
	Rev string `json:"rev,omitempty"`
}

// UnresolvedResult is returned by JSON-RPC "unresolved".
type UnresolvedResult struct {
	Rev        string             `json:"rev,omitempty"`
	Unresolved []model.Unresolved `json:"unresolved"`
}

// RepoStatusParams passes an optional ecosystem filter.
type RepoStatusParams struct {
	Eco string `json:"eco,omitempty"`
}

// InfoPath returns the default daemon.json path under stateDir.
func InfoPath(stateDir string) string {
	return filepath.Join(stateDir, InfoFileName)
}

// WriteInfo atomically writes info to <stateDir>/daemon.json with 0600 permissions.
func WriteInfo(stateDir string, info EndpointInfo) (string, error) {
	if stateDir == "" {
		return "", errors.New("daemon: empty state directory")
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	dest := InfoPath(stateDir)
	tmp, err := os.CreateTemp(stateDir, InfoFileName+".tmp*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	_ = os.Chmod(dest, 0o600)
	return dest, nil
}

// ReadInfo reads and validates an EndpointInfo file.
func ReadInfo(file string) (EndpointInfo, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return EndpointInfo{}, err
	}
	var info EndpointInfo
	if err := json.Unmarshal(b, &info); err != nil {
		return EndpointInfo{}, fmt.Errorf("daemon info %s: %w", file, err)
	}
	if info.Network == "" || info.Address == "" {
		return EndpointInfo{}, fmt.Errorf("daemon info %s: missing network or address", file)
	}
	if info.Network == "tcp" && !isLoopbackAddr(info.Address) {
		return EndpointInfo{}, fmt.Errorf("daemon info %s: refusing non-loopback address %q", file, info.Address)
	}
	return info, nil
}

// RemoveInfoIfOwner removes infoPath only when its token still matches token.
func RemoveInfoIfOwner(infoPath, token string) {
	if infoPath == "" {
		return
	}
	cur, err := ReadInfo(infoPath)
	if err != nil {
		return
	}
	if cur.Token == token {
		_ = os.Remove(infoPath)
	}
}

func generateToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// isLoopbackAddr reports whether host:port resolves strictly to a loopback host (127.0.0.1, ::1, localhost).
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// sameRepoRoot compares two repository root paths canonically (resolving symlinks when possible).
func sameRepoRoot(a, b string) bool {
	if a == "" || b == "" {
		return true
	}
	norm := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if ev, err := filepath.EvalSymlinks(p); err == nil {
			p = ev
		}
		return filepath.Clean(p)
	}
	return norm(a) == norm(b)
}
