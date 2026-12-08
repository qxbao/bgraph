package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/qxbao/bgraph"
)

func connectWithOptions(t *testing.T, root string, opt Options) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	ct, st := mcp.NewInMemoryTransports()
	srv, err := NewWithOptions(ix, "test", opt)
	if err != nil {
		t.Fatal(err)
	}
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func wirePayloadBytes(res *mcp.CallToolResult) int {
	n := 0
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			n += len(tc.Text)
		}
	}
	if res.StructuredContent != nil {
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			n += len(b)
		}
	}
	return n
}

func TestMCPv3ImpactPreviewTextOnlyBudgetAndOpsLog(t *testing.T) {
	files := map[string]string{
		"package.json":  `{"name":"mcp-v3","devDependencies":{"vitest":"^1.0.0"}}`,
		"tsconfig.json": `{"compilerOptions":{"strict":true}}`,
		"src/core.ts":   "export const core = 1\n",
	}
	for i := 0; i < 30; i++ {
		files[fmt.Sprintf("src/t%02d.test.ts", i)] = "import { core } from './core'\nconsole.log(core)\n"
	}
	root := testRepo(t, files)

	var opsBuf bytes.Buffer
	cs := connectWithOptions(t, root, Options{OpsLog: &opsBuf})

	// 1. Pre-edit impact_preview on tsconfig.json catches test_config_changed widening (while repo stays clean).
	res, obj, text := call(t, cs, "impact_preview", map[string]any{
		"files":   "tsconfig.json", // forgiving string coercion!
		"order":   "fail_fast",
		"compact": true,
	})
	if res.IsError {
		t.Fatalf("impact_preview error: %s", text)
	}
	if obj["scope"] != "module" || obj["risk"] != "HIGH" || obj["selected_total"] != float64(30) {
		t.Fatalf("impact_preview(tsconfig.json) = %v", obj)
	}
	if !strings.Contains(text, "risk: HIGH") || !strings.Contains(text, "complete: true") || !strings.Contains(text, "next:") {
		t.Errorf("impact_preview text missing machine headers:\n%s", text)
	}

	// 2. Compare wire payload bytes: default -> compact -> compact+text_only -> compact+text_only+budget_tokens!
	if err := os.WriteFile(filepath.Join(root, "src", "core.ts"), []byte("export const core = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resFull, _, _ := call(t, cs, "affected_tests", map[string]any{"base": "HEAD"})
	resCompact, _, _ := call(t, cs, "affected_tests", map[string]any{"base": "HEAD", "compact": true})
	resTextOnly, _, _ := call(t, cs, "affected_tests", map[string]any{"base": "HEAD", "compact": true, "text_only": true})
	// Pass stringified "budget_tokens": "180" to verify both forgiving input coercion AND OpsLog BudgetTokens parsing.
	resBudget, _, textBudget := call(t, cs, "affected_tests", map[string]any{"base": "HEAD", "compact": "true", "text_only": "true", "budget_tokens": "180"})

	if resTextOnly.StructuredContent != nil {
		t.Fatalf("expected StructuredContent=nil when text_only=true, got %T", resTextOnly.StructuredContent)
	}
	bFull := wirePayloadBytes(resFull)
	bCompact := wirePayloadBytes(resCompact)
	bTextOnly := wirePayloadBytes(resTextOnly)
	bBudget := wirePayloadBytes(resBudget)
	t.Logf("MCP wire bytes (30 affected tests): full=%dB -> compact=%dB -> compact+text_only=%dB (-%.1f%% vs compact) -> budget_tokens(180)=%dB",
		bFull, bCompact, bTextOnly, (1.0-float64(bTextOnly)/float64(bCompact))*100, bBudget)

	if !(bFull > bCompact && bCompact > bTextOnly && bTextOnly > bBudget) {
		t.Fatalf("expected strictly decreasing wire payload sizes: full=%d compact=%d textOnly=%d budget=%d",
			bFull, bCompact, bTextOnly, bBudget)
	}
	// text_only must cut at least 40% of wire bytes on top of compact=true.
	if float64(bTextOnly) > float64(bCompact)*0.60 {
		t.Errorf("expected text_only to save >=40%% over compact, got %dB vs %dB", bTextOnly, bCompact)
	}
	if !strings.Contains(textBudget, "TRUNCATED") || !strings.Contains(textBudget, "scope: graph") {
		t.Errorf("budgeted text missing expected lines:\n%s", textBudget)
	}

	// 3. Server-wide Options{TextOnly: true} omits OutputSchema advertisement and StructuredContent on every call.
	csServerTextOnly := connectWithOptions(t, root, Options{TextOnly: true})
	listed, err := csServerTextOnly.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range listed.Tools {
		if tl.OutputSchema != nil {
			t.Errorf("expected nil OutputSchema in server TextOnly mode for %s", tl.Name)
		}
	}
	resSrvTO, _, _ := call(t, csServerTextOnly, "test_commands", map[string]any{"base": "HEAD", "order": "fail_fast"})
	if resSrvTO.IsError || resSrvTO.StructuredContent != nil {
		t.Fatalf("server TextOnly test_commands: err=%v structured=%v", resSrvTO.IsError, resSrvTO.StructuredContent)
	}

	// 4. Verify OpsLog JSONL ledger captured every call with valid JSON lines.
	lines := strings.Split(strings.TrimSpace(opsBuf.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 JSONL ops records, got %d:\n%s", len(lines), opsBuf.String())
	}
	var lastRec OpsRecord
	for i, ln := range lines {
		var rec OpsRecord
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("ops record %d invalid JSON: %v (%s)", i, err, ln)
		}
		if rec.Tool == "" || rec.WireBytes <= 0 || rec.EstTokens <= 0 {
			t.Errorf("ops record %d incomplete: %+v", i, rec)
		}
		lastRec = rec
	}
	if !lastRec.Compact || !lastRec.TextOnly || lastRec.BudgetTokens != 180 {
		t.Fatalf("expected coerced string flags logged in OpsRecord (compact=true text_only=true budget_tokens=180), got %+v", lastRec)
	}
}

func BenchmarkMCPWireTokens(b *testing.B) {
	t := &testing.T{}
	_ = t
	files := map[string]string{
		"package.json": `{"name":"bench","devDependencies":{"vitest":"^1.0.0"}}`,
		"src/core.ts":  "export const core = 1\n",
	}
	for i := 0; i < 60; i++ {
		files[fmt.Sprintf("src/t%02d.test.ts", i)] = "import { core } from './core'\nconsole.log(core)\n"
	}
	cfg := filepath.Join(b.TempDir(), "gitconfig")
	_ = os.WriteFile(cfg, nil, 0o644)
	b.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	b.Setenv("GIT_CONFIG_GLOBAL", cfg)
	b.Setenv("GIT_AUTHOR_NAME", "t")
	b.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	b.Setenv("GIT_COMMITTER_NAME", "t")
	b.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	root := b.TempDir()
	for rel, c := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(c), 0o644)
	}
	runGitBench(b, root, "init", "-q", "-b", "main")
	runGitBench(b, root, "add", "-A")
	runGitBench(b, root, "commit", "-q", "-m", "init")
	_ = os.WriteFile(filepath.Join(root, "src", "core.ts"), []byte("export const core = 2\n"), 0o644)

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		b.Fatal(err)
	}
	defer ix.Close()
	ct, st := mcp.NewInMemoryTransports()
	srv, _ := New(ix, "bench")
	ss, _ := srv.Connect(ctx, st, nil)
	defer ss.Close()
	cs, _ := mcp.NewClient(&mcp.Implementation{Name: "bench", Version: "0"}, nil).Connect(ctx, ct, nil)
	defer cs.Close()

	for _, mode := range []struct {
		name string
		args map[string]any
	}{
		{"Full", map[string]any{"base": "HEAD"}},
		{"Compact", map[string]any{"base": "HEAD", "compact": true}},
		{"CompactTextOnly", map[string]any{"base": "HEAD", "compact": true, "text_only": true}},
		{"CompactTextOnlyBudget150", map[string]any{"base": "HEAD", "compact": true, "text_only": true, "budget_tokens": 150}},
	} {
		b.Run(mode.name, func(b *testing.B) {
			var lastBytes int
			for i := 0; i < b.N; i++ {
				res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "affected_tests", Arguments: mode.args})
				if err != nil {
					b.Fatal(err)
				}
				lastBytes = wirePayloadBytes(res)
			}
			b.ReportMetric(float64(lastBytes), "wire_B/op")
			b.ReportMetric(float64((lastBytes+3)/4), "wire_tok/op")
		})
	}
}

func runGitBench(b *testing.B, dir string, args ...string) {
	b.Helper()
	cmd := exec.Command("git", append([]string{"-c", "core.autocrlf=false"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		b.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
