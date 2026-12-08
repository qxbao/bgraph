package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/mcpserver"
)

func initImpactCLIRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	os.WriteFile(cfg, nil, 0o644)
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
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "init")
	return root
}

func TestCLIImpactOrderAndMCPFlags(t *testing.T) {
	root := initImpactCLIRepo(t, map[string]string{
		"package.json":  `{"name":"cli-impact","devDependencies":{"vitest":"^1.0.0"}}`,
		"tsconfig.json": `{"compilerOptions":{"strict":true}}`,
		"src/a.ts":      "export const a = 1\n",
		"src/a.test.ts": "import { a } from './a'\nconsole.log(a)\n",
		"src/z.test.ts": "console.log('z')\n",
	})
	stateDir := t.TempDir()

	// 1. bgraph impact human output + --json output on tsconfig.json
	var out, errBuf bytes.Buffer
	code := run([]string{"impact", "--root", root, "--state-dir", stateDir, "tsconfig.json"}, &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), "risk: HIGH") || !strings.Contains(out.String(), "scope: module") {
		t.Fatalf("bgraph impact human failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = run([]string{"impact", "--root", root, "--state-dir", stateDir, "--status", "M", "--order", "fail-fast", "--json", "tsconfig.json"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("bgraph impact --json failed: code=%d err=%q", code, errBuf.String())
	}
	var impRes bgraph.ImpactResult
	if err := json.Unmarshal(out.Bytes(), &impRes); err != nil {
		t.Fatalf("unmarshal impact JSON: %v\n%s", err, out.String())
	}
	if impRes.Scope != bgraph.TierModule || impRes.Risk != bgraph.RiskHigh || impRes.SelectedTotal != 2 {
		t.Fatalf("unexpected impact JSON: %+v", impRes)
	}

	// Usage validation errors on bgraph impact and --order.
	for _, badArgs := range [][]string{
		{"impact", "--root", root},
		{"impact", "--root", root, "--status", "X", "src/a.ts"},
		{"impact", "--root", root, "--order", "bogus", "src/a.ts"},
		{"command", "--root", root, "--order", "bogus"},
	} {
		out.Reset()
		errBuf.Reset()
		if c := run(badArgs, &out, &errBuf); c != 2 {
			t.Errorf("run(%v) = %d, want exit code 2 (err=%q)", badArgs, c, errBuf.String())
		}
	}

	// 2. bgraph affected --order fail-fast and bgraph command --order fail-fast
	if err := os.WriteFile(filepath.Join(root, "src", "a.ts"), []byte("export const a = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = run([]string{"command", "--root", root, "--state-dir", stateDir, "--base", "HEAD", "--failed", "src/z.test.ts", "--order", "fail-fast"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("bgraph command --order fail-fast failed: code=%d err=%q", code, errBuf.String())
	}
	if strings.Index(out.String(), "src/z.test.ts") > strings.Index(out.String(), "src/a.test.ts") {
		t.Errorf("expected previously_failed src/z.test.ts before src/a.test.ts in command output:\n%s", out.String())
	}

	// 3. bgraph mcp --text-only --ops-log
	opsFile := filepath.Join(t.TempDir(), "logs", "mcp-ops.jsonl")
	var captured mcpserver.Options
	errBuf.Reset()
	code = runMCPWithOptions(context.Background(), []string{"--root", root, "--state-dir", stateDir, "--text-only", "--ops-log", opsFile}, &errBuf,
		func(_ context.Context, _ *bgraph.Index, _ string, opt mcpserver.Options) error {
			captured = opt
			return nil
		})
	if code != 0 || !captured.TextOnly || captured.OpsLog == nil {
		t.Fatalf("runMCPWithOptions failed: code=%d opt=%+v err=%q", code, captured, errBuf.String())
	}
}
