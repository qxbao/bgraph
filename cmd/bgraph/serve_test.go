package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/internal/daemon"
	"github.com/qxbao/bgraph/mcpserver"
)

func TestServeAndMCPRemoteLocalFallback(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"serve", "--help"}, &out, &errb); code != 0 {
		t.Fatalf("serve --help: exit %d stderr=%s", code, errb.String())
	}
	errb.Reset()
	if code := run([]string{"serve", "--status", "--stop"}, &out, &errb); code != 2 {
		t.Fatalf("serve --status --stop: exit %d want 2", code)
	}

	root := initSimpleRepo(t, map[string]string{
		"go.mod":        "module example.com/srv\n\ngo 1.25\n",
		"pkg/a.go":      "package pkg\nfunc A() int { return 1 }\n",
		"pkg/a_test.go": "package pkg\nimport \"testing\"\nfunc TestA(t *testing.T) { _ = A() }\n",
	})
	stateDir := t.TempDir()
	ctx := context.Background()

	// 1. No daemon running: --remote --local-fallback=false MUST fail (exit 1).
	errb.Reset()
	code := runMCPWithCaller(ctx, []string{"--root", root, "--state-dir", stateDir, "--remote", "--local-fallback=false"}, &errb,
		func(context.Context, *bgraph.Index, string) error { t.Fatal("should not serve local"); return nil },
		func(context.Context, mcpserver.ToolCaller, string) error {
			t.Fatal("should not serve remote")
			return nil
		},
	)
	if code != 1 || !strings.Contains(errb.String(), "warm daemon unavailable") {
		t.Fatalf("remote without fallback: code=%d stderr=%q", code, errb.String())
	}

	// 2. No daemon running: --remote --local-fallback=true MUST fall back seamlessly to local Index (exit 0).
	errb.Reset()
	localRan := false
	code = runMCPWithCaller(ctx, []string{"--root", root, "--state-dir", stateDir, "--remote", "--local-fallback=true"}, &errb,
		func(context.Context, *bgraph.Index, string) error { localRan = true; return nil },
		func(context.Context, mcpserver.ToolCaller, string) error {
			t.Fatal("should not serve remote")
			return nil
		},
	)
	if code != 0 || !localRan || !strings.Contains(errb.String(), "falling back to local index") {
		t.Fatalf("remote with fallback: code=%d localRan=%v stderr=%q", code, localRan, errb.String())
	}

	// 3. Start warm daemon via daemon.Start, verify `bgraph serve --status --json`, proxy via `bgraph mcp --remote`, then `bgraph serve --stop --json`!
	ix, err := bgraph.Open(ctx, root, bgraph.Options{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := daemon.Start(ctx, daemon.ServerOptions{
		Index:    ix,
		StateDir: stateDir,
		Version:  "cli-test",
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

	out.Reset()
	errb.Reset()
	if code := runServeCtx(ctx, []string{"--root", root, "--state-dir", stateDir, "--status", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("serve --status: code=%d stderr=%s", code, errb.String())
	}
	var health daemon.HealthResult
	if err := json.Unmarshal(out.Bytes(), &health); err != nil || !health.OK {
		t.Fatalf("serve --status json: err=%v out=%s", err, out.String())
	}

	// Proxy via `bgraph mcp --remote` hits the live warm daemon without falling back!
	errb.Reset()
	remoteRan := false
	code = runMCPWithCaller(ctx, []string{"--root", root, "--state-dir", stateDir, "--remote"}, &errb,
		func(context.Context, *bgraph.Index, string) error {
			t.Fatal("should proxy remotely, not local")
			return nil
		},
		func(cctx context.Context, caller mcpserver.ToolCaller, _ string) error {
			remoteRan = true
			res, err := caller.Call(cctx, "repo_status", json.RawMessage(`{}`))
			if err != nil {
				return err
			}
			if !strings.Contains(res.Text, "go") {
				t.Errorf("unexpected remote repo_status text: %s", res.Text)
			}
			return nil
		},
	)
	if code != 0 || !remoteRan {
		t.Fatalf("mcp --remote live: code=%d remoteRan=%v stderr=%q", code, remoteRan, errb.String())
	}

	// Stop via `bgraph serve --stop --json`.
	out.Reset()
	errb.Reset()
	if code := runServeCtx(ctx, []string{"--root", root, "--state-dir", stateDir, "--stop", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("serve --stop: code=%d stderr=%s", code, errb.String())
	}
	if err := srv.Wait(); err != nil {
		t.Fatalf("Wait after stop: %v", err)
	}
}
