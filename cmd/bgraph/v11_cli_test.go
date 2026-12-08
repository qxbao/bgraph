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
	"time"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/agent"
	"github.com/qxbao/bgraph/internal/dynamic"
)

func TestCLIDynamicMergeBothFlagOrders(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "s1.jsonl")
	f2 := filepath.Join(dir, "s2.jsonl")
	out1 := filepath.Join(dir, "merged1.jsonl")
	out2 := filepath.Join(dir, "merged2.jsonl")

	now := time.Now().UTC()
	if err := dynamic.Save(f1, []dynamic.Record{{
		Eco: "python", Unit: "tests/a_test.py", Collector: "python-audit-1", Env: "e1",
		Deps: map[string]string{"tests/a_test.py": "1"}, Complete: true, Pass: true, Recorded: now,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := dynamic.Save(f2, []dynamic.Record{{
		Eco: "python", Unit: "tests/b_test.py", Collector: "python-audit-1", Env: "e1",
		Deps: map[string]string{"tests/b_test.py": "2"}, Complete: true, Pass: true, Recorded: now,
	}}); err != nil {
		t.Fatal(err)
	}

	// Order 1: FILE... -o OUT
	var stdout, stderr bytes.Buffer
	if code := run([]string{"dynamic", "merge", f1, f2, "-o", out1, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("merge FILE... -o OUT failed (%d): %s", code, stderr.String())
	}
	var resp struct {
		Files   int    `json:"files"`
		Records int    `json:"records"`
		Out     string `json:"out"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		t.Fatalf("json: %v (%s)", err, stdout.String())
	}
	if resp.Files != 2 || resp.Records != 2 || resp.Out != out1 {
		t.Fatalf("unexpected merge JSON: %+v", resp)
	}

	// Order 2: -o OUT FILE...
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"dynamic", "merge", "-o", out2, f1, f2}, &stdout, &stderr); code != 0 {
		t.Fatalf("merge -o OUT FILE... failed (%d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "merged 2 records from 2 files") {
		t.Fatalf("unexpected text output: %s", stdout.String())
	}

	// Invalid --shard flag on record returns exit 2.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"record", "--shard", "0/4"}, &stdout, &stderr); code != 2 {
		t.Fatalf("expected exit 2 on invalid --shard, got %d (%s)", code, stderr.String())
	}
}

func TestCLIAuditRecordResultsAndReusePassedAndMCP(t *testing.T) {
	repo := t.TempDir()
	state := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = repo
		c.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		b, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	runGit("init")
	write := func(rel, body string) {
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/cli\n\ngo 1.25\n")
	write("pkg/x.go", "package pkg\n\nfunc X() int { return 1 }\n")
	write("pkg/x_test.go", "package pkg\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { _ = X() }\n")
	runGit("add", ".")
	runGit("commit", "-m", "c1")
	c1 := runGit("rev-parse", "HEAD")

	write("pkg/x.go", "package pkg\n\nfunc X() int { return 2 }\n")
	runGit("add", "pkg/x.go")
	runGit("commit", "-m", "c2")
	c2 := runGit("rev-parse", "HEAD")

	resFile := filepath.Join(t.TempDir(), "go.json")
	if err := os.WriteFile(resFile, []byte("{\"Action\":\"pass\",\"Package\":\"example.com/cli/pkg\",\"Test\":\"TestX\",\"Elapsed\":0.01}\n{\"Action\":\"pass\",\"Package\":\"example.com/cli/pkg\",\"Elapsed\":0.01}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"audit", "--root", repo, "--state-dir", state, "--base", c1, "--head", c2, "--results", resFile, "--record-results"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("audit --record-results failed (%d): %s\n%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "recorded 1 verified passing unit") {
		t.Fatalf("expected recorded message, got: %s", stdout.String())
	}

	// CLI affected --reuse-passed elides go:pkg.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"affected", "--root", repo, "--state-dir", state, "--base", c1, "--head", c2, "--reuse-passed"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("affected --reuse-passed failed (%d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "scope: none") || !strings.Contains(stdout.String(), "elided by result cache: 1") {
		t.Fatalf("unexpected affected output:\n%s", stdout.String())
	}

	// CLI command --reuse-passed emits scope: none.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"command", "--root", repo, "--state-dir", state, "--base", c1, "--head", c2, "--reuse-passed"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("command --reuse-passed failed (%d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "# scope: none") {
		t.Fatalf("unexpected command output:\n%s", stdout.String())
	}

	// MCP tools with reuse_passed=true.
	ctx := context.Background()
	ix, err := bgraph.Open(ctx, repo, bgraph.Options{StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	tools := agent.NewTools(ix)
	aff, err := tools.Affected(ctx, agent.AffectedInput{Base: c1, Head: c2, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if aff.Scope != bgraph.TierNone || aff.TestsTotal != 0 || aff.CachedPassedTotal != 1 {
		t.Fatalf("MCP Affected reuse_passed failed: %+v", aff)
	}
	if !strings.Contains(aff.Text(), "elided by result cache: 1") {
		t.Fatalf("MCP Affected Text missing cache summary:\n%s", aff.Text())
	}
	cmdOut, err := tools.TestCommands(ctx, agent.TestCommandsInput{Base: c1, Head: c2, ReusePassed: true})
	if err != nil {
		t.Fatal(err)
	}
	if cmdOut.Scope != bgraph.TierNone || len(cmdOut.Commands) != 0 {
		t.Fatalf("MCP TestCommands reuse_passed failed: %+v", cmdOut)
	}
}
