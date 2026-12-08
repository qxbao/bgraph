package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/agent"
	"github.com/qxbao/bgraph/internal/scancache"
)

// TransportError wraps network/connection failures when talking to the daemon (distinct from tool errors),
// so FallbackCaller knows when to transparently fall back to a local in-process Index.
type TransportError struct {
	Err error
}

func (e *TransportError) Error() string { return e.Err.Error() }
func (e *TransportError) Unwrap() error { return e.Err }

// Client talks to a warm bgraph daemon over Unix domain socket or loopback HTTP/JSON-RPC.
type Client struct {
	info      EndpointInfo
	transport *http.Transport
	http      *http.Client
	nextID    atomic.Int64
}

// NewClient creates a Client targeting info.
func NewClient(info EndpointInfo) *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialEndpoint(ctx, info)
		},
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		DisableCompression:    false,
		ResponseHeaderTimeout: 5 * time.Minute,
	}
	return &Client{
		info:      info,
		transport: tr,
		http:      &http.Client{Transport: tr},
	}
}

// Info returns the endpoint metadata this client targets.
func (c *Client) Info() EndpointInfo { return c.info }

// Close releases idle HTTP connections.
func (c *Client) Close() {
	if c != nil && c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

// ResolveEndpoint locates the daemon EndpointInfo from remoteAddr or <stateDir>/daemon.json.
func ResolveEndpoint(root, stateDir, remoteAddr string) (EndpointInfo, error) {
	if stateDir == "" && root != "" {
		if d, err := scancache.DefaultDir(root); err == nil {
			stateDir = d
		}
	}
	addr := strings.TrimSpace(remoteAddr)
	if addr == "" || addr == "auto" {
		if stateDir == "" {
			return EndpointInfo{}, errors.New("daemon: no state directory to locate daemon.json")
		}
		return ReadInfo(InfoPath(stateDir))
	}
	// If remoteAddr is a daemon.json file or a directory containing daemon.json, read it directly.
	if st, err := os.Stat(addr); err == nil {
		if st.IsDir() {
			return ReadInfo(InfoPath(addr))
		}
		if strings.HasSuffix(addr, ".json") {
			return ReadInfo(addr)
		}
	}
	token := strings.TrimSpace(os.Getenv("BGRAPH_DAEMON_TOKEN"))
	if token == "" && stateDir != "" {
		if info, err := ReadInfo(InfoPath(stateDir)); err == nil {
			token = info.Token
		}
	}
	if strings.HasPrefix(addr, "unix://") || strings.HasSuffix(addr, ".sock") {
		sock := strings.TrimPrefix(addr, "unix://")
		if token == "" {
			if info, err := ReadInfo(filepath.Join(filepath.Dir(sock), InfoFileName)); err == nil {
				token = info.Token
			}
		}
		return EndpointInfo{Version: ProtocolVersion, Network: "unix", Address: sock, Token: token}, nil
	}
	tcpAddr := strings.TrimPrefix(addr, "http://")
	tcpAddr = strings.TrimSuffix(tcpAddr, "/")
	if !isLoopbackAddr(tcpAddr) {
		return EndpointInfo{}, fmt.Errorf("daemon: refusing non-loopback remote address %q", remoteAddr)
	}
	return EndpointInfo{Version: ProtocolVersion, Network: "tcp", Address: tcpAddr, Token: token}, nil
}

// Connect resolves the daemon endpoint, verifies liveness via /health, and confirms the daemon serves root.
func Connect(ctx context.Context, root, stateDir, remoteAddr string) (*Client, HealthResult, error) {
	info, err := ResolveEndpoint(root, stateDir, remoteAddr)
	if err != nil {
		return nil, HealthResult{}, err
	}
	c := NewClient(info)
	hctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	health, err := c.Health(hctx)
	if err != nil {
		c.Close()
		return nil, HealthResult{}, err
	}
	if root != "" && health.Root != "" && !sameRepoRoot(root, health.Root) {
		c.Close()
		return nil, HealthResult{}, fmt.Errorf("daemon at %s serves %s, not %s", info.Address, health.Root, root)
	}
	return c, health, nil
}

// Health calls GET /health on the daemon.
func (c *Client) Health(ctx context.Context) (HealthResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://bgraph.local/health", nil)
	if err != nil {
		return HealthResult{}, err
	}
	if c.info.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.info.Token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return HealthResult{}, &TransportError{Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return HealthResult{}, &TransportError{Err: fmt.Errorf("daemon /health HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))}
	}
	var out HealthResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return HealthResult{}, &TransportError{Err: fmt.Errorf("daemon /health decode: %w", err)}
	}
	return out, nil
}

func (c *Client) rpc(ctx context.Context, method string, params any, out any) error {
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	payload, err := json.Marshal(RPCRequest{
		JSONRPC: "2.0",
		ID:      c.nextID.Add(1),
		Method:  method,
		Params:  rawParams,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://bgraph.local/rpc", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.info.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.info.Token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return &TransportError{Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &TransportError{Err: fmt.Errorf("daemon /rpc HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))}
	}
	var r RPCResponse
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return &TransportError{Err: fmt.Errorf("daemon /rpc decode: %w", err)}
	}
	if r.Error != nil {
		return r.Error
	}
	if out != nil && len(r.Result) > 0 {
		if err := json.Unmarshal(r.Result, out); err != nil {
			return fmt.Errorf("daemon %s result decode: %w", method, err)
		}
	}
	return nil
}

// Call invokes an agent MCP tool via the warm daemon (implements mcpserver.ToolCaller).
func (c *Client) Call(ctx context.Context, name string, args json.RawMessage) (agent.Result, error) {
	var res MCPCallResult
	if err := c.rpc(ctx, MethodMCPCall, MCPCallParams{Name: name, Arguments: args}, &res); err != nil {
		return agent.Result{}, err
	}
	if res.IsError {
		return agent.Result{}, errors.New(res.Error)
	}
	var structured any
	if len(res.Structured) > 0 && string(res.Structured) != "null" {
		if err := json.Unmarshal(res.Structured, &structured); err != nil {
			return agent.Result{}, fmt.Errorf("daemon mcp.call structured decode: %w", err)
		}
	}
	return agent.Result{Text: res.Text, Structured: structured, TextOnly: res.TextOnly}, nil
}

// Select runs Index.Select on the warm daemon.
func (c *Client) Select(ctx context.Context, ch bgraph.Change) (bgraph.Selection, error) {
	var out bgraph.Selection
	err := c.rpc(ctx, MethodSelect, ch, &out)
	return out, err
}

// Dependents runs Index.Dependents on the warm daemon.
func (c *Client) Dependents(ctx context.Context, q bgraph.DependentsQuery) (bgraph.DependentsResult, error) {
	var out bgraph.DependentsResult
	err := c.rpc(ctx, MethodDependents, q, &out)
	return out, err
}

// Unresolved runs Index.UnresolvedAt on the warm daemon.
func (c *Client) Unresolved(ctx context.Context, rev string) (UnresolvedResult, error) {
	var out UnresolvedResult
	err := c.rpc(ctx, MethodUnresolved, RevParams{Rev: rev}, &out)
	return out, err
}

// IndexStats runs Index.AnalyzeRev on the warm daemon.
func (c *Client) IndexStats(ctx context.Context, rev string) (bgraph.AnalysisStats, error) {
	var out bgraph.AnalysisStats
	err := c.rpc(ctx, MethodIndex, RevParams{Rev: rev}, &out)
	return out, err
}

// RepoStatus runs Index.RepoStatusFor on the warm daemon.
func (c *Client) RepoStatus(ctx context.Context, eco string) (bgraph.RepoStatus, error) {
	var out bgraph.RepoStatus
	err := c.rpc(ctx, MethodRepoStatus, RepoStatusParams{Eco: eco}, &out)
	return out, err
}

// Shutdown asks the warm daemon to exit gracefully.
func (c *Client) Shutdown(ctx context.Context) error {
	return c.rpc(ctx, MethodShutdown, nil, nil)
}

// FallbackCaller wraps a daemon *Client and transparently falls back to a lazily-opened local *bgraph.Index
// if the daemon becomes unreachable (used by `bgraph mcp --remote --local-fallback`).
type FallbackCaller struct {
	client    *Client
	openLocal func(context.Context) (*bgraph.Index, error)
	stderr    io.Writer

	mu        sync.Mutex
	localMu   sync.Mutex // serializes local fallback calls on localIx/localTool
	localIx   *bgraph.Index
	localTool *agent.Tools
	fellBack  bool
}

// NewFallbackCaller creates a ToolCaller that proxies through client and falls back to openLocal on TransportError.
func NewFallbackCaller(client *Client, openLocal func(context.Context) (*bgraph.Index, error), stderr io.Writer) *FallbackCaller {
	return &FallbackCaller{client: client, openLocal: openLocal, stderr: stderr}
}

// Call invokes tool name on the remote daemon, falling back to local execution if the daemon transport fails.
func (f *FallbackCaller) Call(ctx context.Context, name string, args json.RawMessage) (agent.Result, error) {
	f.mu.Lock()
	fellBack := f.fellBack
	f.mu.Unlock()

	var triggerErr error
	if !fellBack && f.client != nil {
		res, err := f.client.Call(ctx, name, args)
		if err == nil {
			return res, nil
		}
		var te *TransportError
		if !errors.As(err, &te) {
			return res, err // real tool/input error: propagate directly
		}
		if f.openLocal == nil {
			return agent.Result{}, err
		}
		triggerErr = te.Err
	}

	f.mu.Lock()
	if f.localTool == nil {
		if f.openLocal == nil {
			f.mu.Unlock()
			return agent.Result{}, errors.New("daemon unreachable and local fallback unavailable")
		}
		if f.stderr != nil && triggerErr != nil {
			fmt.Fprintf(f.stderr, "warning: daemon unreachable (%v); falling back to local index\n", triggerErr)
		}
		ix, err := f.openLocal(ctx)
		if err != nil {
			f.mu.Unlock()
			return agent.Result{}, err
		}
		f.localIx = ix
		f.localTool = agent.NewTools(ix)
		f.fellBack = true
	}
	local := f.localTool
	f.mu.Unlock()

	f.localMu.Lock()
	defer f.localMu.Unlock()
	return local.Call(ctx, name, args)
}

// FellBack reports whether FallbackCaller switched to a local in-process Index.
func (f *FallbackCaller) FellBack() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fellBack
}

// Close closes the remote client and any lazily-opened local Index.
func (f *FallbackCaller) Close() error {
	if f.client != nil {
		f.client.Close()
	}
	f.localMu.Lock()
	defer f.localMu.Unlock()
	f.mu.Lock()
	ix := f.localIx
	f.localIx = nil
	f.localTool = nil
	f.mu.Unlock()
	if ix != nil {
		return ix.Close()
	}
	return nil
}
