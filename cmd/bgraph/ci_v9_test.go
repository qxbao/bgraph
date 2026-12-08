package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph"
)

func TestCLIShardingMatrixStripCoverageAndDurationFeedback(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	gitEnvFor(t)
	root := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")

	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "core.autocrlf", "false")
	write(t, root, "bgraph.toml", "[options]\nstrip_coverage = true\n\n[runner_args]\nvitest = [\"--coverage\"]\n")
	write(t, root, "package.json", `{"name":"web","devDependencies":{"vitest":"^1.0.0"}}`)
	write(t, root, "src/core.ts", "export const core = 1\n")
	write(t, root, "src/fast1.test.ts", "import { core } from './core'\nconsole.log(core)\n")
	write(t, root, "src/fast2.test.ts", "import { core } from './core'\nconsole.log(core)\n")
	write(t, root, "src/heavy.test.ts", "import { core } from './core'\nconsole.log(core)\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "base")
	baseSHA := strings.TrimSpace(gitOut(t, root, "rev-parse", "HEAD"))

	// Seed per-unit durations into <stateDir>/audit_history.sqlite via a passing JUnit audit run on base.
	junitSeed := filepath.Join(t.TempDir(), "seed.xml")
	_ = os.WriteFile(junitSeed, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="vitest">
  <testcase file="src/heavy.test.ts" name="heavy" time="25.0"/>
  <testcase file="src/fast1.test.ts" name="fast1" time="4.0"/>
  <testcase file="src/fast2.test.ts" name="fast2" time="5.0"/>
</testsuite>`), 0o644)
	if code, _, errs := runCLI("audit", "--root", root, "--state-dir", stateDir, "--base", baseSHA, "--head", baseSHA, "--results", junitSeed); code != 0 {
		t.Fatalf("seed audit failed: exit %d stderr=%s", code, errs)
	}

	// Edit src/core.ts so all 3 tests are selected.
	write(t, root, "src/core.ts", "export const core = 2\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "edit core")
	headSHA := strings.TrimSpace(gitOut(t, root, "rev-parse", "HEAD"))

	// 1. --matrix-json with --max-shards 2 uses LPT durations: shard 1 gets 25s (1 unit), shard 2 gets 4+5=9s (2 units).
	code, matOut, errs := runCLI("command", "--root", root, "--state-dir", stateDir, "--base", baseSHA, "--head", headSHA, "--matrix-json", "--max-shards", "2")
	if code != 0 {
		t.Fatalf("command --matrix-json: exit %d stderr=%s", code, errs)
	}
	var mat bgraph.MatrixPlan
	if err := json.Unmarshal([]byte(matOut), &mat); err != nil {
		t.Fatalf("unmarshal matrix: %v\n%s", err, matOut)
	}
	if mat.Scope != bgraph.TierGraph || mat.Full || mat.ShardCount != 2 || len(mat.Include) != 2 {
		t.Fatalf("unexpected matrix: %+v", mat)
	}
	if mat.Include[0].Units != 1 || mat.Include[1].Units != 2 {
		t.Fatalf("expected LPT [1 heavy unit (25s), 2 fast units (9s)], got %+v", mat.Include)
	}

	// 2. --shard 1/2 and --shard 2/2 cover all 3 test files disjointly and apply bgraph.toml strip_coverage=true.
	_, s1Out, _ := runCLI("command", "--root", root, "--state-dir", stateDir, "--base", baseSHA, "--head", headSHA, "--shard", "1/2")
	_, s2Out, _ := runCLI("command", "--root", root, "--state-dir", stateDir, "--base", baseSHA, "--head", headSHA, "--shard", "2/2")
	if !strings.Contains(s1Out, "src/heavy.test.ts") || strings.Contains(s1Out, "src/fast1.test.ts") || !strings.Contains(s1Out, "--coverage=false") {
		t.Errorf("shard 1/2 unexpected output:\n%s", s1Out)
	}
	if !strings.Contains(s2Out, "src/fast1.test.ts") || !strings.Contains(s2Out, "src/fast2.test.ts") || strings.Contains(s2Out, "src/heavy.test.ts") {
		t.Errorf("shard 2/2 unexpected output:\n%s", s2Out)
	}

	// 3. --strip-coverage=false overrides bgraph.toml [options] strip_coverage = true.
	_, keepCovOut, _ := runCLI("command", "--root", root, "--state-dir", stateDir, "--base", baseSHA, "--head", headSHA, "--strip-coverage=false")
	if strings.Contains(keepCovOut, "--coverage=false") || !strings.Contains(keepCovOut, "--coverage") {
		t.Errorf("--strip-coverage=false failed to preserve --coverage:\n%s", keepCovOut)
	}

	// 4. Empty diff (--base HEAD --head HEAD) collapses --matrix-json to shard_count: 0.
	code, emptyMatOut, _ := runCLI("command", "--root", root, "--state-dir", stateDir, "--base", headSHA, "--head", headSHA, "--matrix-json")
	var emptyMat bgraph.MatrixPlan
	if code != 0 || json.Unmarshal([]byte(emptyMatOut), &emptyMat) != nil || emptyMat.ShardCount != 0 || len(emptyMat.Include) != 0 {
		t.Fatalf("empty diff matrix expected 0 shards: %s", emptyMatOut)
	}
}

func TestCLIThreeStateFlakyAuditSummaryMarkdownAndGate(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	gitEnvFor(t)
	root := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")
	logFile := filepath.Join(t.TempDir(), "shadow.jsonl")

	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "core.autocrlf", "false")
	write(t, root, "package.json", `{"name":"web","devDependencies":{"vitest":"^1.0.0"}}`)
	write(t, root, "src/a.ts", "export const a = 1\n")
	write(t, root, "src/a.test.ts", "import { a } from './a'\nconsole.log(a)\n")
	write(t, root, "src/b.ts", "export const b = 1\n")
	write(t, root, "src/b.test.ts", "import { b } from './b'\nconsole.log(b)\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "base")
	baseSHA := strings.TrimSpace(gitOut(t, root, "rev-parse", "HEAD"))

	// Commit edit to src/a.ts only (src/b.test.ts is unselected).
	write(t, root, "src/a.ts", "export const a = 2\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "edit a")
	headSHA := strings.TrimSpace(gitOut(t, root, "rev-parse", "HEAD"))

	// Run 1 on headSHA: both tests PASS -> clean run logged, src/b.test.ts recorded as PASS on headSHA^{tree}.
	passXML := filepath.Join(t.TempDir(), "pass.xml")
	_ = os.WriteFile(passXML, []byte(`<testsuite name="s">
  <testcase file="src/a.test.ts" name="a" time="0.2"/>
  <testcase file="src/b.test.ts" name="b" time="0.3"/>
</testsuite>`), 0o644)
	if code, _, errs := runCLI("audit", "--root", root, "--state-dir", stateDir, "--base", baseSHA, "--head", headSHA, "--results", passXML, "--log", logFile); code != 0 {
		t.Fatalf("run 1 clean pass failed: exit %d stderr=%s", code, errs)
	}

	// Run 2 on IDENTICAL headSHA tree: unselected src/b.test.ts fails -> Git-Tree-SHA invariant classifies as missed_flaky!
	failXML := filepath.Join(t.TempDir(), "fail.xml")
	_ = os.WriteFile(failXML, []byte(`<testsuite name="s">
  <testcase file="src/a.test.ts" name="a" time="0.2"/>
  <testcase file="src/b.test.ts" name="b" time="0.3"><failure message="random timeout"/></testcase>
</testsuite>`), 0o644)
	code, out2, _ := runCLI("audit", "--root", root, "--state-dir", stateDir, "--base", baseSHA, "--head", headSHA, "--results", failXML, "--log", logFile, "--json")
	var rep2 bgraph.AuditReport
	if code != 3 || json.Unmarshal([]byte(out2), &rep2) != nil {
		t.Fatalf("run 2 expected exit 3 JSON: code=%d out=%s", code, out2)
	}
	if rep2.Status != bgraph.AuditStatusMissedFlaky || rep2.MissedFlaky != 1 || rep2.MissedRegression != 0 || !rep2.Missed[0].Flaky {
		t.Fatalf("expected missed_flaky via Git-Tree-SHA invariant, got %+v", rep2)
	}

	// Verify known-flaky test is annotated (Flaky=true) and NEVER omitted when its dependency changes!
	write(t, root, "src/b.ts", "export const b = 2\n")
	code, affOut, _ := runCLI("affected", "--root", root, "--state-dir", stateDir, "--base", headSHA, "--json")
	var sel bgraph.Selection
	if code != 0 || json.Unmarshal([]byte(affOut), &sel) != nil {
		t.Fatalf("affected failed: %d %s", code, affOut)
	}
	foundFlakySelected := false
	for _, st := range sel.Tests {
		if st.Unit == "src/b.test.ts" && st.Flaky {
			foundFlakySelected = true
		}
	}
	if !foundFlakySelected {
		t.Fatalf("expected src/b.test.ts kept in selection with Flaky=true, got %+v", sel.Tests)
	}

	// Dirty working-tree failure on a DIFFERENT content tree must NOT share headSHA^{tree} and must report missed_regression!
	// Revert b.ts, dirty-edit a.ts so b.test.ts is unselected on a dirty worktree tree != headSHA^{tree}.
	write(t, root, "src/b.ts", "export const b = 1\n")
	write(t, root, "src/a.ts", "export const a = 3\n")
	code, outDirty, _ := runCLI("audit", "--root", root, "--state-dir", stateDir, "--base", baseSHA, "--results", failXML, "--json")
	var repDirty bgraph.AuditReport
	if code != 3 || json.Unmarshal([]byte(outDirty), &repDirty) != nil {
		t.Fatalf("dirty audit: %d %s", code, outDirty)
	}
	if repDirty.Status != bgraph.AuditStatusMissedRegression || repDirty.MissedRegression != 1 || repDirty.Missed[0].Flaky {
		t.Fatalf("dirty worktree must not reuse clean HEAD^{tree} flake proof: %+v", repDirty)
	}

	// End-to-end JUnit soundness check on a fresh dirty tree: a unit with BOTH a <flakyFailure> testcase (retried & passed)
	// AND an unrelated deterministic <failure>+<rerunFailure> testcase (failed initial attempt + every retry) in the same
	// run MUST report missed_regression (never excusing the deterministic failure as missed_flaky!).
	write(t, root, "src/a.ts", "export const a = 4\n")
	mixedRerunXML := filepath.Join(t.TempDir(), "mixed_rerun.xml")
	_ = os.WriteFile(mixedRerunXML, []byte(`<testsuite name="s">
  <testcase file="src/b.test.ts" name="retried_ok" time="0.2"><flakyFailure message="transient"/></testcase>
  <testcase file="src/b.test.ts" name="deterministic_bug" time="0.4">
    <failure message="assertion failed"/>
    <rerunFailure message="attempt 2 assertion failed"/>
  </testcase>
</testsuite>`), 0o644)
	codeMixed, outMixed, _ := runCLI("audit", "--root", root, "--state-dir", stateDir, "--base", baseSHA, "--results", mixedRerunXML, "--json")
	var repMixed bgraph.AuditReport
	if codeMixed != 3 || json.Unmarshal([]byte(outMixed), &repMixed) != nil {
		t.Fatalf("mixed rerun audit: %d %s", codeMixed, outMixed)
	}
	if repMixed.Status != bgraph.AuditStatusMissedRegression || repMixed.MissedRegression != 1 || repMixed.MissedFlaky != 0 || repMixed.Missed[0].Flaky {
		t.Fatalf("mixed <flakyFailure> + deterministic <failure>+<rerunFailure> must be missed_regression: %+v", repMixed)
	}

	// Run 3: widened full run (Makefile added) logged so top_widening_reasons & top_widening_paths are populated.
	write(t, root, "src/a.ts", "export const a = 2\n")
	write(t, root, "Makefile", "test:\n\techo ok\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "add Makefile")
	fullSHA := strings.TrimSpace(gitOut(t, root, "rev-parse", "HEAD"))
	if code, _, errs := runCLI("audit", "--root", root, "--state-dir", stateDir, "--base", baseSHA, "--head", fullSHA, "--results", passXML, "--log", logFile); code != 0 {
		t.Fatalf("run 3 full pass: %d %s", code, errs)
	}

	// Summary + Graduation Gate:
	// Log now has: [Run1: clean, Run2: missed_flaky, Run3: clean (full, global_input Makefile)].
	// Strict gate (max_missed=0) fails (exit 3); deflaked gate (allow_flaky=true,max_missed=0,min_streak=3) PASSES (exit 0)!
	codeStrict, mdFail, _ := runCLI("audit", "--summary", "--log", logFile, "--markdown", "--gate", "min_streak=2,max_missed=0")
	if codeStrict != 3 || !strings.Contains(mdFail, "FAIL") || !strings.Contains(mdFail, "`global_input`") || !strings.Contains(mdFail, "`Makefile`") {
		t.Fatalf("strict gate markdown expected exit 3 with widening table:\ncode=%d\n%s", codeStrict, mdFail)
	}
	codeDeflaked, sumJSON, errs := runCLI("audit", "--summary", "--log", logFile, "--json", "--gate", "min_streak=3,max_missed=0,max_share=0.8,allow_flaky=true")
	if codeDeflaked != 0 {
		t.Fatalf("deflaked gate expected exit 0: code=%d stderr=%s\n%s", codeDeflaked, errs, sumJSON)
	}
	var sum auditSummary
	if err := json.Unmarshal([]byte(sumJSON), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.MissedFlakyRuns != 1 || sum.MissedRegressionRuns != 0 || sum.DeflakedCleanStreak != 3 || sum.Gate == nil || !sum.Gate.Passed {
		t.Fatalf("unexpected 3-state summary: %+v", sum)
	}

	// Fail-closed soundness check for split-suite logs sharing the same GitTreeSHA:
	// If Suite A passed with 0 failures on tree T, and Suite B recorded a real missed_regression (Flaky: false) on tree T,
	// summarizeAuditLog MUST keep MissedRegressionRuns == 1 (never excusing Suite B's real miss as missed_flaky!).
	splitSum := summarizeAuditLog([]auditLogLine{
		{Time: "2026-12-07T00:00:00Z", Tree: "aaaa", Status: bgraph.AuditStatusClean, Scope: bgraph.TierGraph, Selected: 1, Total: 4, Failed: 0, Clean: true},
		{
			Time: "2026-12-07T00:01:00Z", Tree: "aaaa", Status: bgraph.AuditStatusMissedRegression, Scope: bgraph.TierGraph, Selected: 1, Total: 4, Failed: 1, Clean: false,
			Missed: []bgraph.FailedTest{{File: "e2e/checkout.spec.ts", Test: "checkout", Reason: "not reached", Flaky: false}},
		},
	}, 0)
	if splitSum.MissedRegressionRuns != 1 || splitSum.MissedFlakyRuns != 0 || splitSum.DeflakedCleanStreak != 0 {
		t.Fatalf("split-suite missed_regression on shared tree was unsafely excused: %+v", splitSum)
	}
}

func TestActionRunShMatrixAndWideningSummary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX bash test harness")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	binPath := buildTestBgraphBinary(t)
	runSh, err := filepath.Abs(filepath.FromSlash("../../action/run.sh"))
	if err != nil {
		t.Fatal(err)
	}

	gitEnvFor(t)
	root := t.TempDir()
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "core.autocrlf", "false")
	write(t, root, "package.json", `{"name":"web","devDependencies":{"vitest":"^1.0.0"}}`)
	write(t, root, "src/a.ts", "export const a = 1\n")
	write(t, root, "src/a.test.ts", "import { a } from './a'\n")
	write(t, root, "src/b.test.ts", "import { a } from './a'\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "base")
	baseSHA := strings.TrimSpace(gitOut(t, root, "rev-parse", "HEAD"))

	write(t, root, "src/a.ts", "export const a = 2\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "edit a")

	// 1. Matrix mode (`ARGS="--matrix-json --max-shards 2"`).
	ghOut := filepath.Join(t.TempDir(), "gh_out.txt")
	ghSum := filepath.Join(t.TempDir(), "gh_sum.md")
	cmd := exec.Command("bash", runSh)
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"BGRAPH="+binPath,
		"MODE=command",
		"ROOT="+root,
		"BASE="+baseSHA,
		"ARGS=--matrix-json --max-shards 2",
		"RUNNER_TEMP="+t.TempDir(),
		"GITHUB_OUTPUT="+ghOut,
		"GITHUB_STEP_SUMMARY="+ghSum,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("action/run.sh --matrix-json failed: %v\n%s", err, out)
	}
	outBytes, _ := os.ReadFile(ghOut)
	sumBytes, _ := os.ReadFile(ghSum)
	if !strings.Contains(string(outBytes), "shard_count=2") || !strings.Contains(string(outBytes), `"shard":"1/2"`) {
		t.Errorf("GITHUB_OUTPUT missing matrix/shard_count:\n%s", outBytes)
	}
	if !strings.Contains(string(sumBytes), "Active matrix shards: `2`") {
		t.Errorf("GITHUB_STEP_SUMMARY missing active matrix shards:\n%s", sumBytes)
	}

	// 2. Widened run (`Makefile` -> global_input + `vitest.config.ts` -> test_config_changed + pipe-containing path)
	// renders identical collapsible widening table both WITH and WITHOUT jq.
	write(t, root, "Makefile", "all:\n\techo hi\n")
	write(t, root, "vitest.config.ts", "export default {}\n")
	write(t, root, "odd|file.dat", "blob\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "add widening triggers")

	var summaries [2]string
	for idx, hideJQ := range []bool{false, true} {
		ghOut2 := filepath.Join(t.TempDir(), "gh_out_w.txt")
		ghSum2 := filepath.Join(t.TempDir(), "gh_sum_w.md")
		env := append([]string(nil), os.Environ()...)
		if hideJQ {
			noJQDir := buildNoJQPath(t)
			env = replacePathEnv(env, noJQDir)
		}
		env = append(env,
			"BGRAPH="+binPath,
			"MODE=command",
			"ROOT="+root,
			"BASE="+baseSHA,
			"RUNNER_TEMP="+t.TempDir(),
			"GITHUB_OUTPUT="+ghOut2,
			"GITHUB_STEP_SUMMARY="+ghSum2,
		)
		c2 := exec.Command("bash", runSh)
		c2.Dir = root
		c2.Env = env
		if out, err := c2.CombinedOutput(); err != nil {
			t.Fatalf("action/run.sh widened (hideJQ=%v) failed: %v\n%s", hideJQ, err, out)
		}
		sb, _ := os.ReadFile(ghSum2)
		summaries[idx] = string(sb)
		for _, want := range []string{
			"Why selection widened &amp; how to shrink it",
			"| `global_input` | `full` | `Makefile` |",
			"| `test_config_changed` | `module` | `vitest.config.ts` | Declare `[[config]]`",
			`| ` + "`unknown_file`" + ` | ` + "`module`" + ` | ` + "`odd\\|file.dat`" + ` |`,
			"nested_global_inputs",
		} {
			if !strings.Contains(string(sb), want) {
				t.Errorf("hideJQ=%v: step summary missing %q:\n%s", hideJQ, want, sb)
			}
		}
	}
	if summaries[0] != summaries[1] {
		t.Errorf("jq and awk step summaries diverged:\n--- jq ---\n%s\n--- awk ---\n%s", summaries[0], summaries[1])
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func buildTestBgraphBinary(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "bgraph")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", exe, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build test binary: %v\n%s", err, out)
	}
	return exe
}

func buildNoJQPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"bash", "git", "awk", "sed", "grep", "tr", "head", "cat", "mkdir", "mktemp", "dirname", "basename", "pwd", "date", "printf", "uname"} {
		if p, err := exec.LookPath(tool); err == nil {
			_ = os.Symlink(p, filepath.Join(dir, tool))
		}
	}
	return dir
}

func replacePathEnv(env []string, newPath string) []string {
	out := slices.Clone(env)
	for i, kv := range out {
		if strings.HasPrefix(kv, "PATH=") {
			out[i] = "PATH=" + newPath
			return out
		}
	}
	return append(out, "PATH="+newPath)
}
