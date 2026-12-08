package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/mcpserver"
)

func initTestRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	_ = os.WriteFile(cfg, nil, 0o644)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	for _, k := range []string{"AUTHOR", "COMMITTER"} {
		t.Setenv("GIT_"+k+"_NAME", "t")
		t.Setenv("GIT_"+k+"_EMAIL", "t@example.com")
	}
	root := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-c", "core.autocrlf=false"}, args...)...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", "-b", "main")
	for rel, c := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "init")
	return root
}

func TestDaemonRoundTripConcurrentAndMCPProxy(t *testing.T) {
	root := initTestRepo(t, map[string]string{
		"go.mod":        "module example.com/d\n\ngo 1.25\n",
		"pkg/a.go":      "package pkg\nfunc A() int { return 1 }\n",
		"pkg/a_test.go": "package pkg\nimport \"testing\"\nfunc TestA(t *testing.T) { _ = A() }\n",
	})
	if err := os.WriteFile(filepath.Join(root, "pkg", "a.go"), []byte("package pkg\nfunc A() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := Start(ctx, ServerOptions{
		Index:    ix,
		StateDir: stateDir,
		Version:  "test-1",
		OwnIndex: true,
	})
	if err != nil {
		_ = ix.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	})

	// Check 0600 permissions on daemon.json (and socket on Unix).
	if runtime.GOOS != "windows" {
		st, err := os.Stat(srv.InfoPath())
		if err != nil {
			t.Fatal(err)
		}
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Errorf("daemon.json perm = %o, want 0600", perm)
		}
		if srv.Info().Network == "unix" {
			sst, err := os.Stat(srv.Info().Address)
			if err != nil {
				t.Fatal(err)
			}
			if perm := sst.Mode().Perm(); perm != 0o600 {
				t.Errorf("daemon socket perm = %o, want 0600", perm)
			}
		}
	}

	// Unauthenticated client MUST be rejected (401).
	badInfo := srv.Info()
	badInfo.Token = "wrong-token"
	badClient := NewClient(badInfo)
	defer badClient.Close()
	if _, err := badClient.Health(ctx); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 unauthorized, got %v", err)
	}

	// Wrong-repo root MUST be rejected by Connect.
	if _, _, err := Connect(ctx, t.TempDir(), stateDir, ""); err == nil || !strings.Contains(err.Error(), "serves") {
		t.Fatalf("expected repo mismatch error, got %v", err)
	}

	// Valid client via auto-discovery.
	client, health, err := Connect(ctx, root, stateDir, "")
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer client.Close()
	if !health.OK || health.Version != "test-1" || health.PID != os.Getpid() {
		t.Fatalf("unexpected health: %+v", health)
	}

	// Concurrent RPC round-trips under -race (Select, Dependents, Unresolved, IndexStats, RepoStatus, Call).
	var wg sync.WaitGroup
	errs := make(chan error, 24)
	for range 4 {
		wg.Add(6)
		go func() {
			defer wg.Done()
			sel, err := client.Select(ctx, bgraph.Change{Base: "HEAD", Worktree: true})
			if err != nil || len(sel.Tests) != 1 || sel.Tests[0].Unit != "go:pkg" {
				errs <- err
				if err == nil {
					t.Errorf("Select = %+v", sel)
				}
			}
		}()
		go func() {
			defer wg.Done()
			dep, err := client.Dependents(ctx, bgraph.DependentsQuery{Files: []string{"pkg/a.go"}})
			if err != nil || len(dep.Tests) != 1 {
				errs <- err
				if err == nil {
					t.Errorf("Dependents = %+v", dep)
				}
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := client.Unresolved(ctx, ""); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			st, err := client.IndexStats(ctx, "")
			if err != nil || st.Units != 1 {
				errs <- err
				if err == nil {
					t.Errorf("IndexStats = %+v", st)
				}
			}
		}()
		go func() {
			defer wg.Done()
			rs, err := client.RepoStatus(ctx, "")
			if err != nil || rs.Stats.Units != 1 {
				errs <- err
				if err == nil {
					t.Errorf("RepoStatus = %+v", rs)
				}
			}
		}()
		go func() {
			defer wg.Done()
			res, err := client.Call(ctx, "affected_tests", json.RawMessage(`{"base":"HEAD"}`))
			if err != nil || !strings.Contains(res.Text, "go:pkg") {
				errs <- err
				if err == nil {
					t.Errorf("Call affected_tests = %+v", res)
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent RPC error: %v", err)
		}
	}

	// Full MCP protocol round-trip backed by FallbackCaller -> warm daemon, THEN shut down daemon mid-session
	// and verify transparent local fallback!
	var fbErr bytes.Buffer
	fc := NewFallbackCaller(client, func(lctx context.Context) (*bgraph.Index, error) {
		return bgraph.Open(lctx, root, bgraph.Options{MemoryOnly: true})
	}, &fbErr)
	defer fc.Close()

	ct, st := mcp.NewInMemoryTransports()
	mcpSrv, err := mcpserver.NewWithCaller(fc, "test-1")
	if err != nil {
		t.Fatal(err)
	}
	ss, err := mcpSrv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	// Call over live warm daemon (validates MCP OutputSchema cleanly!).
	res1, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "affected_tests", Arguments: map[string]any{"base": "HEAD"}})
	if err != nil || res1.IsError {
		t.Fatalf("MCP via daemon failed: err=%v res=%+v", err, res1)
	}
	if fc.FellBack() {
		t.Fatal("should not have fallen back while daemon is alive")
	}

	// Gracefully shut down daemon via RPC and wait for exit; daemon.json must be cleaned up.
	if err := client.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown RPC failed: %v", err)
	}
	if err := srv.Wait(); err != nil {
		t.Fatalf("Wait after Shutdown: %v", err)
	}
	if _, err := os.Stat(srv.InfoPath()); !os.IsNotExist(err) {
		t.Errorf("daemon.json still exists after shutdown: err=%v", err)
	}

	// Next MCP tool call transparently falls back to local Index and still succeeds!
	res2, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "affected_tests", Arguments: map[string]any{"base": "HEAD"}})
	if err != nil || res2.IsError {
		t.Fatalf("MCP local fallback failed: err=%v res=%+v", err, res2)
	}
	if !fc.FellBack() {
		t.Fatal("expected FallbackCaller.FellBack() == true after daemon shutdown")
	}
	if !strings.Contains(fbErr.String(), "falling back to local index") {
		t.Errorf("expected fallback warning on stderr, got %q", fbErr.String())
	}
}

func TestDaemonIdleAutoShutdown(t *testing.T) {
	root := initTestRepo(t, map[string]string{
		"go.mod": "module example.com/idle\n\ngo 1.25\n",
		"a.go":   "package m\n",
	})
	stateDir := t.TempDir()
	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := Start(ctx, ServerOptions{
		Index:       ix,
		StateDir:    stateDir,
		Version:     "idle-test",
		IdleTimeout: 120 * time.Millisecond,
		OwnIndex:    true,
	})
	if err != nil {
		_ = ix.Close()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("idle Wait error: %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = srv.Shutdown(ctx)
		t.Fatal("daemon did not shut down after IdleTimeout")
	}
}

func TestDaemonPreservesTextOnlyFlag(t *testing.T) {
	root := initTestRepo(t, map[string]string{
		"go.mod": "module example.com/txtonly\n\ngo 1.25\n",
		"a.go":   "package m\n",
	})
	stateDir := t.TempDir()
	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := Start(ctx, ServerOptions{
		Index:    ix,
		StateDir: stateDir,
		Version:  "txtonly-test",
		OwnIndex: true,
	})
	if err != nil {
		_ = ix.Close()
		t.Fatal(err)
	}
	defer func() {
		_ = srv.Shutdown(context.Background())
		_ = srv.Wait()
	}()

	client := NewClient(srv.Info())
	defer client.Close()

	res, err := client.Call(ctx, "affected_tests", []byte(`{"base":"HEAD","text_only":true}`))
	if err != nil {
		t.Fatalf("client.Call text_only: %v", err)
	}
	if !res.TextOnly {
		t.Fatalf("expected TextOnly=true propagated through daemon RPC")
	}
	if res.Structured != nil {
		t.Fatalf("expected Structured=nil on wire when text_only=true, got %+v", res.Structured)
	}
	if !strings.Contains(res.Text, "scope:") {
		t.Fatalf("expected text summary, got %q", res.Text)
	}
}
