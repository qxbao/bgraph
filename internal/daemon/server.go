package daemon

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/agent"
	"github.com/qxbao/bgraph/internal/scancache"
)

const maxRPCBodyBytes = 16 << 20

// ServerOptions configures a warm bgraph daemon instance.
type ServerOptions struct {
	Index       *bgraph.Index // warm Index served by this daemon (required)
	StateDir    string        // where daemon.json (and daemon.sock on Unix) lives; defaults to Index.StateDir() or DefaultDir
	Addr        string        // optional explicit socket path (Unix) or loopback host:port
	Version     string        // reported by health endpoint
	IdleTimeout time.Duration // optional automatic shutdown after inactivity (<= 0 disables)
	OwnIndex    bool          // if true, Server.Shutdown closes Index
}

// Server serves one warm *bgraph.Index over Unix domain socket (Linux/macOS) or loopback TCP (Windows).
type Server struct {
	ix          *bgraph.Index
	tools       *agent.Tools
	ownIndex    bool
	mu          sync.Mutex // serializes all *bgraph.Index and *agent.Tools calls
	ln          net.Listener
	httpSrv     *http.Server
	info        EndpointInfo
	infoPath    string
	cleanup     func()
	version     string
	started     time.Time
	lastActive  atomic.Int64
	stopIdle    chan struct{}
	idleWG      sync.WaitGroup
	serveDone   chan struct{}
	serveErrMu  sync.Mutex
	serveErr    error
	shutdownOne sync.Once
}

// Start opens the listener, writes 0600 daemon.json, and begins serving HTTP/JSON-RPC requests immediately.
func Start(ctx context.Context, opt ServerOptions) (*Server, error) {
	if opt.Index == nil {
		return nil, errors.New("daemon: nil Index")
	}
	stateDir := strings.TrimSpace(opt.StateDir)
	if stateDir == "" {
		stateDir = opt.Index.StateDir()
	}
	if stateDir == "" {
		d, err := scancache.DefaultDir(opt.Index.Root())
		if err != nil {
			return nil, fmt.Errorf("daemon: resolve state dir: %w", err)
		}
		stateDir = d
	}
	token, err := generateToken()
	if err != nil {
		return nil, fmt.Errorf("daemon: generate token: %w", err)
	}
	ln, network, addr, cleanup, err := listenEndpoint(stateDir, opt.Addr)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	info := EndpointInfo{
		Version:   ProtocolVersion,
		Network:   network,
		Address:   addr,
		Token:     token,
		PID:       os.Getpid(),
		Root:      opt.Index.Root(),
		StateDir:  stateDir,
		StartedAt: now,
	}
	infoPath, err := WriteInfo(stateDir, info)
	if err != nil {
		_ = ln.Close()
		cleanup()
		return nil, err
	}

	s := &Server{
		ix:        opt.Index,
		tools:     agent.NewTools(opt.Index),
		ownIndex:  opt.OwnIndex,
		ln:        ln,
		info:      info,
		infoPath:  infoPath,
		cleanup:   cleanup,
		version:   opt.Version,
		started:   now,
		stopIdle:  make(chan struct{}),
		serveDone: make(chan struct{}),
	}
	s.lastActive.Store(time.Now().UnixNano())

	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/rpc", s.handleRPC)
	s.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		defer close(s.serveDone)
		err := s.httpSrv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			s.serveErrMu.Lock()
			s.serveErr = err
			s.serveErrMu.Unlock()
		}
	}()

	if opt.IdleTimeout > 0 {
		s.idleWG.Add(1)
		go s.idleLoop(opt.IdleTimeout)
	}

	if ctx != nil && ctx.Done() != nil {
		s.idleWG.Add(1)
		go func() {
			defer s.idleWG.Done()
			select {
			case <-ctx.Done():
				sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = s.Shutdown(sctx)
			case <-s.stopIdle:
			}
		}()
	}

	return s, nil
}

// Info returns the endpoint metadata (network, address, token, pid, root).
func (s *Server) Info() EndpointInfo { return s.info }

// InfoPath returns the path of the 0600 daemon.json metadata file.
func (s *Server) InfoPath() string { return s.infoPath }

// Wait blocks until the server stops serving, all shutdown cleanup (daemon.json/socket removal) completes,
// and background goroutines exit, returning any non-shutdown error.
func (s *Server) Wait() error {
	<-s.serveDone
	_ = s.Shutdown(context.Background())
	s.idleWG.Wait()
	s.serveErrMu.Lock()
	defer s.serveErrMu.Unlock()
	return s.serveErr
}

// Shutdown gracefully stops the HTTP server, removes daemon.json and the Unix socket (if any),
// and optionally closes the owned Index. Safe to call multiple times.
func (s *Server) Shutdown(ctx context.Context) error {
	var outErr error
	s.shutdownOne.Do(func() {
		close(s.stopIdle)
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		if err := s.httpSrv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			outErr = err
		}
		<-s.serveDone
		RemoveInfoIfOwner(s.infoPath, s.info.Token)
		if s.cleanup != nil {
			s.cleanup()
		}
		if s.ownIndex && s.ix != nil {
			s.mu.Lock()
			cerr := s.ix.Close()
			s.mu.Unlock()
			if cerr != nil && outErr == nil {
				outErr = cerr
			}
		}
	})
	return outErr
}

func (s *Server) idleLoop(idle time.Duration) {
	defer s.idleWG.Done()
	interval := idle / 4
	if interval < 25*time.Millisecond {
		interval = 25 * time.Millisecond
	}
	if interval > 5*time.Second {
		interval = 5 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-s.stopIdle:
			return
		case <-t.C:
			last := time.Unix(0, s.lastActive.Load())
			if time.Since(last) >= idle {
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_ = s.Shutdown(ctx)
				}()
				return
			}
		}
	}
}

func (s *Server) touch() { s.lastActive.Store(time.Now().UnixNano()) }

func (s *Server) authorize(r *http.Request) bool {
	if s.info.Token == "" {
		return true
	}
	hdr := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(hdr, prefix) {
		return false
	}
	got := hdr[len(prefix):]
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.info.Token)) == 1
}

func (s *Server) healthResult() HealthResult {
	return HealthResult{
		OK:       true,
		Version:  s.version,
		PID:      s.info.PID,
		Root:     s.info.Root,
		Network:  s.info.Network,
		Address:  s.info.Address,
		UptimeMS: time.Since(s.started).Milliseconds(),
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.touch()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.healthResult())
}

func (s *Server) handleRPC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.touch()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRPCBodyBytes+1))
	if err != nil {
		writeRPC(w, RPCResponse{JSONRPC: "2.0", Error: &RPCError{Code: -32700, Message: "read body: " + err.Error()}})
		return
	}
	if len(body) > maxRPCBodyBytes {
		writeRPC(w, RPCResponse{JSONRPC: "2.0", Error: &RPCError{Code: -32600, Message: "request body too large"}})
		return
	}
	var req RPCRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeRPC(w, RPCResponse{JSONRPC: "2.0", Error: &RPCError{Code: -32700, Message: "invalid JSON: " + err.Error()}})
		return
	}

	resp := s.dispatch(r.Context(), req)
	writeRPC(w, resp)
	s.touch()
}

func (s *Server) dispatch(ctx context.Context, req RPCRequest) RPCResponse {
	okResp := func(v any) RPCResponse {
		b, err := json.Marshal(v)
		if err != nil {
			return RPCResponse{JSONRPC: "2.0", ID: req.ID, Error: &RPCError{Code: -32603, Message: err.Error()}}
		}
		return RPCResponse{JSONRPC: "2.0", ID: req.ID, Result: b}
	}
	errResp := func(code int, msg string) RPCResponse {
		return RPCResponse{JSONRPC: "2.0", ID: req.ID, Error: &RPCError{Code: code, Message: msg}}
	}

	switch req.Method {
	case MethodHealth:
		return okResp(s.healthResult())

	case MethodShutdown:
		go func() {
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.Shutdown(sctx)
		}()
		return okResp(map[string]bool{"ok": true})

	case MethodMCPCall:
		var p MCPCallParams
		if err := decodeParams(req.Params, &p); err != nil {
			return errResp(-32602, err.Error())
		}
		s.mu.Lock()
		res, err := s.tools.Call(ctx, p.Name, p.Arguments)
		s.mu.Unlock()
		if err != nil {
			return okResp(MCPCallResult{IsError: true, Error: err.Error()})
		}
		var sb json.RawMessage
		if !res.TextOnly && res.Structured != nil {
			b, merr := json.Marshal(res.Structured)
			if merr != nil {
				return errResp(-32603, merr.Error())
			}
			sb = b
		}
		return okResp(MCPCallResult{Text: res.Text, Structured: sb, TextOnly: res.TextOnly})

	case MethodSelect:
		var ch bgraph.Change
		if err := decodeParams(req.Params, &ch); err != nil {
			return errResp(-32602, err.Error())
		}
		s.mu.Lock()
		sel, err := s.ix.Select(ctx, ch)
		s.mu.Unlock()
		if err != nil {
			return errResp(-32000, err.Error())
		}
		return okResp(sel)

	case MethodDependents:
		var q bgraph.DependentsQuery
		if err := decodeParams(req.Params, &q); err != nil {
			return errResp(-32602, err.Error())
		}
		s.mu.Lock()
		res, err := s.ix.Dependents(ctx, q)
		s.mu.Unlock()
		if err != nil {
			return errResp(-32000, err.Error())
		}
		return okResp(res)

	case MethodUnresolved:
		var p RevParams
		if err := decodeParams(req.Params, &p); err != nil {
			return errResp(-32602, err.Error())
		}
		s.mu.Lock()
		rev, list, err := s.ix.UnresolvedAt(ctx, p.Rev)
		s.mu.Unlock()
		if err != nil {
			return errResp(-32000, err.Error())
		}
		return okResp(UnresolvedResult{Rev: rev, Unresolved: list})

	case MethodIndex:
		var p RevParams
		if err := decodeParams(req.Params, &p); err != nil {
			return errResp(-32602, err.Error())
		}
		s.mu.Lock()
		st, err := s.ix.AnalyzeRev(ctx, p.Rev)
		s.mu.Unlock()
		if err != nil {
			return errResp(-32000, err.Error())
		}
		return okResp(st)

	case MethodRepoStatus:
		var p RepoStatusParams
		if err := decodeParams(req.Params, &p); err != nil {
			return errResp(-32602, err.Error())
		}
		s.mu.Lock()
		st, err := s.ix.RepoStatusFor(ctx, p.Eco)
		s.mu.Unlock()
		if err != nil {
			return errResp(-32000, err.Error())
		}
		return okResp(st)

	default:
		return errResp(-32601, fmt.Sprintf("unknown method %q", req.Method))
	}
}

func decodeParams(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func writeRPC(w http.ResponseWriter, resp RPCResponse) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
