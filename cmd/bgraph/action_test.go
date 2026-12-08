package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/qxbao/bgraph"
)

func TestActionAndWorkflowYAMLValid(t *testing.T) {
	for _, rel := range []string{
		"../../action.yml",
		"../../.github/workflows/ci.yml",
		"../../docs/ci/select-github-actions.yml",
		"../../docs/ci/shadow-github-actions.yml",
		"../../docs/ci/record-github-actions.yml",
		"../../docs/ci/gitlab-ci.yml",
		"../../docs/ci/buildkite.pipeline.yml",
		"../../docs/ci/circleci-config.yml",
	} {
		b, err := os.ReadFile(filepath.FromSlash(rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		var doc map[string]any
		if err := yaml.Unmarshal(b, &doc); err != nil {
			t.Fatalf("invalid YAML in %s: %v", rel, err)
		}
	}
}

func TestCLICommandJSONShellAndStateDir(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	gitEnvFor(t)
	root := t.TempDir()
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "core.autocrlf", "false")
	write(t, root, "packages/ui/package.json", `{"name":"ui","devDependencies":{"vitest":"^1.0.0"}}`)
	write(t, root, "packages/ui/src/a.ts", "export const a = 1\n")
	write(t, root, "packages/ui/src/a.test.ts", "import { a } from './a'\nconsole.log(a)\n")
	write(t, root, "packages/ui/src/b.test.ts", "console.log('b')\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "init")
	write(t, root, "packages/ui/src/a.ts", "export const a = 2\n")

	stateDir := filepath.Join(t.TempDir(), "custom-state")
	var out, errb bytes.Buffer
	if code := run([]string{"command", "--root", root, "--state-dir", stateDir, "--base", "HEAD", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("command --json: exit %d, stderr=%s", code, errb.String())
	}
	var plan bgraph.Plan
	if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
		t.Fatalf("unmarshal plan: %v\n%s", err, out.String())
	}
	wantShell := "(cd packages/ui && npx vitest run src/a.test.ts)"
	if plan.Scope != bgraph.TierGraph || len(plan.Commands) != 1 || plan.Commands[0].Shell != wantShell {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "scan.sqlite")); err != nil {
		t.Fatalf("expected scan.sqlite in --state-dir %s: %v", stateDir, err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "analysis")); err != nil {
		t.Fatalf("expected analysis/ in --state-dir %s: %v", stateDir, err)
	}

	// Exercise --state-dir across index, unresolved, affected, explain, dynamic status, and audit.
	junitPath := filepath.Join(t.TempDir(), "junit.xml")
	if err := os.WriteFile(junitPath, []byte(`<testsuite name="s"><testcase file="packages/ui/src/a.test.ts" name="ok"/></testsuite>`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, argv := range [][]string{
		{"index", "--root", root, "--state-dir", stateDir},
		{"unresolved", "--root", root, "--state-dir", stateDir},
		{"affected", "--root", root, "--state-dir", stateDir, "--base", "HEAD"},
		{"explain", "--root", root, "--state-dir", stateDir, "--base", "HEAD", "packages/ui/src/a.test.ts"},
		{"dynamic", "status", "--root", root, "--state-dir", stateDir, "--eco", "node", "--json"},
		{"audit", "--root", root, "--state-dir", stateDir, "--base", "HEAD", "--results", junitPath},
	} {
		out.Reset()
		errb.Reset()
		if code := run(argv, &out, &errb); code != 0 {
			t.Fatalf("%v failed: exit %d stderr=%s", argv, code, errb.String())
		}
	}

	// Verify BGRAPH_CACHE_DIR env var when --state-dir is omitted.
	envCache := filepath.Join(t.TempDir(), "env-cache")
	t.Setenv("BGRAPH_CACHE_DIR", envCache)
	out.Reset()
	errb.Reset()
	if code := run([]string{"index", "--root", root}, &out, &errb); code != 0 {
		t.Fatalf("index with BGRAPH_CACHE_DIR: exit %d stderr=%s", code, errb.String())
	}
	ents, err := os.ReadDir(envCache)
	if err != nil || len(ents) != 1 || len(ents[0].Name()) != 16 {
		t.Fatalf("expected 16-hex repo dir inside BGRAPH_CACHE_DIR, got %v (err=%v)", ents, err)
	}

	// A state directory inside the repository is refused, from --state-dir or BGRAPH_CACHE_DIR: its files would be
	// untracked changes of the working tree being diffed. Nothing is created there.
	inRepo := filepath.Join(root, ".bgraph-state")
	for _, tc := range []struct {
		name string
		argv []string
		env  string
	}{
		{"flag", []string{"index", "--root", root, "--state-dir", inRepo}, envCache},
		{"flag_root", []string{"dynamic", "import", "--root", root, "--state-dir", root, junitPath}, envCache},
		{"env", []string{"index", "--root", root}, inRepo},
	} {
		t.Setenv("BGRAPH_CACHE_DIR", tc.env)
		out.Reset()
		errb.Reset()
		if code := run(tc.argv, &out, &errb); code == 0 || !strings.Contains(errb.String(), "inside the repository") {
			t.Errorf("%s: state dir in the repo must fail: exit %d stderr=%s", tc.name, code, errb.String())
		}
		if _, err := os.Stat(inRepo); err == nil {
			t.Fatalf("%s: %s must not be created", tc.name, inRepo)
		}
	}
}

func TestActionRunSinglePassAndArgsParsing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX bash test harness")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	runSh, err := filepath.Abs(filepath.FromSlash("../../action/run.sh"))
	if err != nil {
		t.Fatal(err)
	}

	gitEnvFor(t)
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "config", "core.autocrlf", "false")
	write(t, repo, "packages/ui/package.json", `{"name":"ui","devDependencies":{"vitest":"^1.0.0"}}`)
	write(t, repo, "packages/ui/src/a.ts", "export const a = 1\n")
	write(t, repo, "packages/ui/src/a.test.ts", "import { a } from './a'\nconsole.log(a)\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "init")
	write(t, repo, "packages/ui/src/a.ts", "export const a = 2\n")
	git(t, repo, "commit", "-q", "-a", "-m", "change")

	// Build a real bgraph binary once and wrap it to count invocations.
	binDir := t.TempDir()
	realBin := filepath.Join(binDir, "bgraph-real")
	buildCmd := exec.Command("go", "build", "-o", realBin, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build bgraph: %v\n%s", err, out)
	}

	for _, withJQ := range []bool{true, false} {
		name := "with_jq"
		if !withJQ {
			name = "without_jq_awk_fallback"
		}
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			callsFile := filepath.Join(work, "calls.log")
			wrapper := filepath.Join(work, "bgraph-wrap.sh")
			wrapScript := fmt.Sprintf("#!/usr/bin/env bash\necho \"$*\" >> %q\nexec %q \"$@\"\n", callsFile, realBin)
			if err := os.WriteFile(wrapper, []byte(wrapScript), 0o755); err != nil {
				t.Fatal(err)
			}

			pathEnv := os.Getenv("PATH")
			if !withJQ {
				noJQDir := filepath.Join(work, "bin-no-jq")
				if err := os.MkdirAll(noJQDir, 0o755); err != nil {
					t.Fatal(err)
				}
				for _, tool := range []string{"bash", "sh", "git", "awk", "sed", "tr", "mktemp", "date", "dirname", "basename", "cat", "mkdir", "cp", "mv", "rm", "chmod", "pwd", "head", "grep"} {
					if p, err := exec.LookPath(tool); err == nil {
						_ = os.Symlink(p, filepath.Join(noJQDir, tool))
					}
				}
				pathEnv = noJQDir
			}

			ghOut := filepath.Join(work, "gh_output.txt")
			ghSum := filepath.Join(work, "gh_summary.md")
			runnerTemp := filepath.Join(work, "runner_temp")
			if err := os.MkdirAll(runnerTemp, 0o755); err != nil {
				t.Fatal(err)
			}
			// GITHUB_WORKSPACE spelled through a symlink (as macOS /var → /private/var) is still the checkout git
			// reports in its canonical form: the workspace state dir applies.
			wsLink := filepath.Join(work, "workspace-link")
			if err := os.Symlink(repo, wsLink); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command(bash, runSh)
			cmd.Env = append(os.Environ(),
				"PATH="+pathEnv,
				"BGRAPH="+wrapper,
				"MODE=command",
				"ROOT="+repo,
				"BASE=HEAD~1",
				"CACHE=true",
				"GITHUB_WORKSPACE="+wsLink,
				"RUNNER_TEMP="+runnerTemp,
				"GITHUB_OUTPUT="+ghOut,
				"GITHUB_STEP_SUMMARY="+ghSum,
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("run.sh failed: %v\n%s", err, out)
			}

			// Verify single-pass execution: wrapper called EXACTLY once!
			callsBytes, err := os.ReadFile(callsFile)
			if err != nil {
				t.Fatalf("read calls: %v", err)
			}
			// The --state-dir support probe (`command -h`, cache: true) runs no analysis; it is not counted.
			var callLines []string
			for _, l := range strings.Split(strings.TrimSpace(string(callsBytes)), "\n") {
				if l != "command -h" {
					callLines = append(callLines, l)
				}
			}
			if len(callLines) != 1 {
				t.Fatalf("expected 1 bgraph invocation in mode=command, got %d:\n%s", len(callLines), callsBytes)
			}
			if !strings.Contains(callLines[0], "--state-dir "+filepath.Join(runnerTemp, "bgraph-cache", "workspace")) {
				t.Errorf("expected CACHE=true workspace --state-dir in invocation, got %q", callLines[0])
			}

			ghOutStr := string(mustRead(t, ghOut))
			wantCmd := "(cd packages/ui && npx vitest run src/a.test.ts)"
			if !strings.Contains(ghOutStr, "scope=graph\n") || !strings.Contains(ghOutStr, "full=false\n") || !strings.Contains(ghOutStr, wantCmd) {
				t.Fatalf("unexpected GITHUB_OUTPUT:\n%s", ghOutStr)
			}
			if !strings.Contains(string(out), "# scope: graph\n") || !strings.Contains(string(out), wantCmd) {
				t.Fatalf("unexpected stdout:\n%s", out)
			}
			if !strings.Contains(string(mustRead(t, ghSum)), "### bgraph (command)") {
				t.Fatalf("missing step summary")
			}
		})
	}

	// Verify quote/newline/backslash/glob/injection-safe ARGS parsing + dynamic import state-dir forwarding.
	t.Run("args_parsing_and_anti_injection", func(t *testing.T) {
		work := t.TempDir()
		argvLog := filepath.Join(work, "argv.log")
		pwnFile := filepath.Join(work, "pwned")
		stub := filepath.Join(work, "stub-bgraph.sh")
		stubSrc := fmt.Sprintf(`#!/usr/bin/env bash
{
  echo "---CALL---"
  for a in "$@"; do
    printf 'ARG:%%s\n' "$a"
  done
} >> %q
if [ "$1" = "dynamic" ]; then exit 0; fi
printf '{\n  "scope": "none",\n  "commands": []\n}\n'
`, argvLog)
		if err := os.WriteFile(stub, []byte(stubSrc), 0o755); err != nil {
			t.Fatal(err)
		}

		recFile := filepath.Join(work, "records.jsonl")
		if err := os.WriteFile(recFile, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		customState := filepath.Join(work, "explicit state")
		ghOut := filepath.Join(work, "gh_output.txt")

		multilineArgs := strings.Join([]string{
			`# leading comment line should be ignored`,
			`--state-dir "` + customState + `"`,
			`--build-args "-c Release -p:Foo=Bar"`,
			`--units 'tests/**/*.py'`,
			`--results "D:\a\_temp\test results\out.trx"`,
			`D:\a\_temp\raw.trx`,
			`--define '-p:Name="A B"'`,
			`--failed go:pkg#TestFoo #42 --list-dir D:\a\_temp\ --jobs 2`,
			`  # indented comment line`,
			`--build-dir "C:\out dir\" \`,
			`--timeout 5m`,
			`'$(touch ` + pwnFile + `)'`,
			`"$(touch ` + pwnFile + `)"`,
		}, "\n")

		cmd := exec.Command(bash, runSh)
		cmd.Dir = repo // contains files, so unquoted globs would expand if unsafe
		cmd.Env = append(os.Environ(),
			"BGRAPH="+stub,
			"MODE=affected",
			"ROOT="+repo,
			"BASE=HEAD~1",
			"RECORDS="+recFile,
			"ARGS="+multilineArgs,
			"RUNNER_TEMP="+work,
			"GITHUB_OUTPUT="+ghOut,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("run.sh failed: %v\n%s", err, out)
		}
		if _, err := os.Stat(pwnFile); err == nil {
			t.Fatal("command substitution inside ARGS was executed!")
		}

		gotLog := string(mustRead(t, argvLog))
		calls := strings.Split(strings.TrimSpace(gotLog), "---CALL---\n")
		// calls[0] is empty before first ---CALL---, calls[1] is dynamic import, calls[2] is affected.
		if len(calls) != 3 {
			t.Fatalf("expected 2 calls (dynamic import + affected), got:\n%s", gotLog)
		}
		if !strings.Contains(calls[1], "ARG:--state-dir\nARG:"+customState+"\n") {
			t.Errorf("dynamic import did not receive --state-dir:\n%s", calls[1])
		}
		// Ensure --state-dir was NOT duplicated on the primary affected call when user supplied --state-dir in ARGS.
		if n := strings.Count(calls[2], "ARG:--state-dir\n"); n != 1 {
			t.Errorf("expected exactly 1 --state-dir on primary command, got %d:\n%s", n, calls[2])
		}
		wantArgs := []string{
			"ARG:--build-args",
			"ARG:-c Release -p:Foo=Bar",
			"ARG:--units",
			"ARG:tests/**/*.py",
			`ARG:--results`,
			`ARG:D:\a\_temp\test results\out.trx`,
			`ARG:D:\a\_temp\raw.trx`,
			`ARG:--define`,
			`ARG:-p:Name="A B"`,
			`ARG:--failed`,
			`ARG:go:pkg#TestFoo`,
			`ARG:#42`,
			`ARG:--list-dir`,
			`ARG:D:\a\_temp\`,
			`ARG:--jobs`,
			`ARG:2`,
			`ARG:--build-dir`,
			`ARG:C:\out dir\`,
			`ARG:--timeout`,
			`ARG:5m`,
			"ARG:$(touch " + pwnFile + ")",
		}
		gotLines := strings.Split(strings.TrimSpace(calls[2]), "\n")
		for _, w := range wantArgs {
			if !slices.Contains(gotLines, w) {
				t.Errorf("missing parsed arg %q in:\n%s", w, calls[2])
			}
		}
		// Comment lines and the line-continuation backslash are not arguments.
		for _, l := range gotLines {
			if strings.Contains(l, "comment") || l == `ARG:\` {
				t.Errorf("unexpected arg %q in:\n%s", l, calls[2])
			}
		}

		// Unterminated quote must fail fast with exit 1.
		badCmd := exec.Command(bash, runSh)
		badCmd.Env = append(os.Environ(),
			"BGRAPH="+stub,
			"MODE=affected",
			"ROOT="+repo,
			"BASE=HEAD~1",
			"ARGS=--build-args \"unclosed",
			"RUNNER_TEMP="+work,
			"GITHUB_OUTPUT="+ghOut,
		)
		badOut, err := badCmd.CombinedOutput()
		if err == nil || !strings.Contains(string(badOut), "unterminated quote") {
			t.Fatalf("expected unterminated quote error, got err=%v out=%s", err, badOut)
		}
	})

	// Verify MODE=audit handles exit code 3 as warning + clean=false without failing the step.
	t.Run("mode_audit_exit_3", func(t *testing.T) {
		work := t.TempDir()
		stub := filepath.Join(work, "stub-audit.sh")
		stubSrc := "#!/usr/bin/env bash\nprintf '{\\n  \"scope\": \"graph\",\\n  \"clean\": false\\n}\\n'\nexit 3\n"
		if err := os.WriteFile(stub, []byte(stubSrc), 0o755); err != nil {
			t.Fatal(err)
		}
		ghOut := filepath.Join(work, "gh_output.txt")
		cmd := exec.Command(bash, runSh)
		cmd.Env = append(os.Environ(),
			"BGRAPH="+stub,
			"MODE=audit",
			"ROOT="+repo,
			"BASE=HEAD~1",
			"RUNNER_TEMP="+work,
			"GITHUB_OUTPUT="+ghOut,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("audit exit 3 should not fail step: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "::warning title=bgraph audit::") || !strings.Contains(string(mustRead(t, ghOut)), "clean=false\n") {
			t.Fatalf("expected warning and clean=false, got stdout=%s\ngh_out=%s", out, mustRead(t, ghOut))
		}
	})

	// Backward compatibility: older bgraph releases (< v0.2.8) omit `shell` in `command --json`; run.sh must fall back
	// to text-mode `bgraph command` rather than silently producing an empty script (tested both with and without jq).
	for _, withJQ := range []bool{true, false} {
		subName := "legacy_binary_without_shell_jq"
		if !withJQ {
			subName = "legacy_binary_without_shell_no_jq"
		}
		t.Run(subName, func(t *testing.T) {
			work := t.TempDir()
			callsLog := filepath.Join(work, "legacy-calls.log")
			stub := filepath.Join(work, "stub-legacy.sh")
			stubSrc := fmt.Sprintf(`#!/usr/bin/env bash
echo "$*" >> %q
if [[ " $* " == *" --json "* ]]; then
  cat <<'JSON'
{
  "scope": "graph",
  "commands": [
    {
      "runner": "go",
      "project": ".",
      "argv": [
        "go",
        "test",
        "./a"
      ]
    }
  ]
}
JSON
else
  printf '# scope: graph\ngo test ./a\n'
fi
`, callsLog)
			if err := os.WriteFile(stub, []byte(stubSrc), 0o755); err != nil {
				t.Fatal(err)
			}

			pathEnv := os.Getenv("PATH")
			if !withJQ {
				noJQDir := filepath.Join(work, "bin-no-jq")
				if err := os.MkdirAll(noJQDir, 0o755); err != nil {
					t.Fatal(err)
				}
				for _, tool := range []string{"bash", "sh", "git", "awk", "sed", "tr", "mktemp", "date", "dirname", "basename", "cat", "mkdir", "cp", "mv", "rm", "chmod", "pwd", "head", "grep"} {
					if p, err := exec.LookPath(tool); err == nil {
						_ = os.Symlink(p, filepath.Join(noJQDir, tool))
					}
				}
				pathEnv = noJQDir
			}

			ghOut := filepath.Join(work, "gh_output.txt")
			cmd := exec.Command(bash, runSh)
			cmd.Env = append(os.Environ(),
				"PATH="+pathEnv,
				"BGRAPH="+stub,
				"MODE=command",
				"ROOT="+repo,
				"BASE=HEAD~1",
				"RUNNER_TEMP="+work,
				"GITHUB_OUTPUT="+ghOut,
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("legacy run.sh failed: %v\n%s", err, out)
			}
			ghOutStr := string(mustRead(t, ghOut))
			if !strings.Contains(ghOutStr, "go test ./a\n") {
				t.Fatalf("expected fallback commands output 'go test ./a', got:\n%s", ghOutStr)
			}
			// Find script path from GITHUB_OUTPUT and check its content.
			var scriptPath string
			for _, ln := range strings.Split(ghOutStr, "\n") {
				if p, ok := strings.CutPrefix(ln, "script="); ok {
					scriptPath = p
				}
			}
			if scriptPath == "" || !strings.Contains(string(mustRead(t, scriptPath)), "go test ./a\n") {
				t.Fatalf("expected 'go test ./a' in script %q", scriptPath)
			}
			callLines := strings.Split(strings.TrimSpace(string(mustRead(t, callsLog))), "\n")
			if len(callLines) != 2 {
				t.Fatalf("expected 2 calls (json + text fallback) for legacy binary, got %d:\n%s", len(callLines), mustRead(t, callsLog))
			}
		})
	}

	// cache: true with a release that predates --state-dir must not pass the flag (it would fail with "flag provided but
	// not defined"); cache: true whose state lands outside the cached directory warns instead of caching nothing silently.
	t.Run("cache_probe_and_warnings", func(t *testing.T) {
		work := t.TempDir()
		argvLog := filepath.Join(work, "argv.log")
		stubFor := func(name string, knowsStateDir bool) string {
			help := `echo "  -root string" >&2`
			if knowsStateDir {
				help += `; echo "  -state-dir string" >&2`
			}
			src := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${2:-}" = "-h" ]; then %s; exit 0; fi
for a in "$@"; do
  case "$a" in -state-dir|--state-dir) echo "flag provided but not defined: -state-dir" >&2; [ %q = yes ] || exit 2 ;; esac
done
printf 'CALL %%s\n' "$*" >> %q
printf '{\n  "scope": "none",\n  "commands": []\n}\n'
`, help, map[bool]string{true: "yes", false: "no"}[knowsStateDir], argvLog)
			p := filepath.Join(work, name)
			if err := os.WriteFile(p, []byte(src), 0o755); err != nil {
				t.Fatal(err)
			}
			return p
		}
		runWith := func(bin string, extraEnv ...string) string {
			t.Helper()
			_ = os.Remove(argvLog)
			var env []string
			for _, kv := range os.Environ() {
				if !strings.HasPrefix(kv, "BGRAPH_CACHE_DIR=") {
					env = append(env, kv)
				}
			}
			cmd := exec.Command(bash, runSh)
			cmd.Env = append(env, append([]string{
				"BGRAPH=" + bin,
				"MODE=command",
				"ROOT=" + repo,
				"BASE=HEAD~1",
				"CACHE=true",
				"GITHUB_WORKSPACE=" + repo,
				"RUNNER_TEMP=" + work,
				"GITHUB_OUTPUT=" + filepath.Join(work, "gh_output.txt"),
			}, extraEnv...)...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("run.sh failed: %v\n%s", err, out)
			}
			return string(out)
		}

		old := stubFor("old-bgraph.sh", false)
		out := runWith(old)
		if calls := string(mustRead(t, argvLog)); strings.Contains(calls, "state-dir") {
			t.Errorf("an old release must not get --state-dir:\n%s", calls)
		}
		if !strings.Contains(out, "::warning title=bgraph::cache is on, but this bgraph release has no --state-dir") {
			t.Errorf("expected a warning that nothing is cached, got:\n%s", out)
		}

		cur := stubFor("new-bgraph.sh", true)
		out = runWith(cur, "ARGS=--state-dir "+filepath.Join(work, "elsewhere"))
		if !strings.Contains(out, "--state-dir in args keeps bgraph's state in") {
			t.Errorf("expected a warning for a --state-dir outside the cache, got:\n%s", out)
		}
		out = runWith(cur, "ARGS=--state-dir "+filepath.Join(work, "bgraph-cache", "mine"))
		if strings.Contains(out, "::warning") {
			t.Errorf("a --state-dir inside the cached directory needs no warning, got:\n%s", out)
		}
		// BGRAPH_CACHE_DIR set elsewhere and no workspace state dir (the repository is not the workspace).
		out = runWith(cur, "BGRAPH_CACHE_DIR="+filepath.Join(work, "preset"), "GITHUB_WORKSPACE="+work)
		if !strings.Contains(out, "BGRAPH_CACHE_DIR="+filepath.Join(work, "preset")+" keeps bgraph's state outside") {
			t.Errorf("expected a warning for a preset BGRAPH_CACHE_DIR, got:\n%s", out)
		}
	})

	// Verify RUNNER_OS=Windows + cygpath converts BGRAPH_CACHE_DIR and workspace --state-dir to native Windows paths.
	t.Run("windows_native_cache_paths", func(t *testing.T) {
		work := t.TempDir()
		fakeBin := filepath.Join(work, "win-bin")
		if err := os.MkdirAll(fakeBin, 0o755); err != nil {
			t.Fatal(err)
		}
		// Stub cygpath: -w prefixes WIN: and replaces / with \; -u strips WIN: and replaces \ with /.
		cygpathStub := filepath.Join(fakeBin, "cygpath")
		cygSrc := `#!/usr/bin/env bash
mode="$1"
val="$2"
if [ "$mode" = "-w" ]; then
  val="${val#WIN:}"
  printf 'WIN:%s' "${val//\//\\}"
else
  val="${val#WIN:}"
  printf '%s' "${val//\\//}"
fi
`
		if err := os.WriteFile(cygpathStub, []byte(cygSrc), 0o755); err != nil {
			t.Fatal(err)
		}

		envLog := filepath.Join(work, "win-env.log")
		stub := filepath.Join(work, "stub-win.sh")
		stubSrc := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${2:-}" = "-h" ]; then echo "  -state-dir string" >&2; exit 0; fi
{
  printf 'CACHE_ENV=%%s\n' "${BGRAPH_CACHE_DIR:-}"
  for a in "$@"; do
    printf 'ARG:%%s\n' "$a"
  done
} >> %q
printf '{\n  "scope": "none",\n  "commands": []\n}\n'
`, envLog)
		if err := os.WriteFile(stub, []byte(stubSrc), 0o755); err != nil {
			t.Fatal(err)
		}

		runnerTempPosix := filepath.Join(work, "rtemp")
		if err := os.MkdirAll(runnerTempPosix, 0o755); err != nil {
			t.Fatal(err)
		}
		runnerTempWin := "WIN:" + strings.ReplaceAll(runnerTempPosix, "/", `\`)
		wsWin := "WIN:" + strings.ReplaceAll(repo, "/", `\`)
		ghOut := filepath.Join(work, "gh_output.txt")

		cmd := exec.Command(bash, runSh)
		// Clear BGRAPH_CACHE_DIR from inherited env so run.sh sets it.
		var cleanEnv []string
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "BGRAPH_CACHE_DIR=") {
				cleanEnv = append(cleanEnv, kv)
			}
		}
		cmd.Env = append(cleanEnv,
			"PATH="+fakeBin+":"+os.Getenv("PATH"),
			"RUNNER_OS=Windows",
			"BGRAPH="+stub,
			"MODE=command",
			"ROOT="+repo,
			"BASE=HEAD~1",
			"CACHE=true",
			"GITHUB_WORKSPACE="+wsWin,
			"RUNNER_TEMP="+runnerTempWin,
			"GITHUB_OUTPUT="+ghOut,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("windows run.sh failed: %v\n%s", err, out)
		}
		got := string(mustRead(t, envLog))
		wantCacheEnv := "CACHE_ENV=" + runnerTempWin + `\bgraph-cache`
		wantStateArg := "ARG:" + runnerTempWin + `\bgraph-cache\workspace`
		if !strings.Contains(got, wantCacheEnv+"\n") {
			t.Errorf("expected Windows native BGRAPH_CACHE_DIR %q, got:\n%s", wantCacheEnv, got)
		}
		if !strings.Contains(got, "ARG:--state-dir\n"+wantStateArg+"\n") {
			t.Errorf("expected Windows native --state-dir %q, got:\n%s", wantStateArg, got)
		}
	})
}

func TestActionInstallToolCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX bash test harness")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	installSh, err := filepath.Abs(filepath.FromSlash("../../action/install.sh"))
	if err != nil {
		t.Fatal(err)
	}

	work := t.TempDir()
	// Create a valid bgraph_1.2.3_linux_amd64.tar.gz archive + checksums.txt.
	assetName := "bgraph_1.2.3_linux_amd64.tar.gz"
	archivePath := filepath.Join(work, assetName)
	var tgz bytes.Buffer
	gz := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(gz)
	binContent := []byte("#!/usr/bin/env bash\necho 'bgraph 1.2.3'\n")
	if err := tw.WriteHeader(&tar.Header{Name: "bgraph", Mode: 0o755, Size: int64(len(binContent))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binContent); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archivePath, tgz.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(tgz.Bytes())
	checksumsPath := filepath.Join(work, "checksums.txt")
	if err := os.WriteFile(checksumsPath, []byte(fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), assetName)), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fake curl on PATH that logs downloads and serves local archive/checksums.txt. FAIL_ASSET=1 makes the archive
	// download fail (checksums.txt still works), to prove a cache hit does not download it.
	fakeBin := filepath.Join(work, "fake-bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	curlCalls := filepath.Join(work, "curl.log")
	fakeCurl := filepath.Join(fakeBin, "curl")
	curlScript := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
echo "$*" >> %q
out=""
url=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    --retry) shift 2 ;;
    -w) shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
case "$url" in
  *checksums.txt) cp %q "$out" ;;
  *%s) [ "${FAIL_ASSET:-0}" = "1" ] && exit 22; cp %q "$out" ;;
  *) exit 22 ;;
esac
`, curlCalls, checksumsPath, assetName, archivePath)
	if err := os.WriteFile(fakeCurl, []byte(curlScript), 0o755); err != nil {
		t.Fatal(err)
	}

	toolCache := filepath.Join(work, "tool-cache")
	ghPath := filepath.Join(work, "gh_path.txt")
	ghOut := filepath.Join(work, "gh_out.txt")
	runnerTemp := filepath.Join(work, "runner_temp")

	runInstall := func(repo string, failAsset bool) (string, error) {
		fa := "0"
		if failAsset {
			fa = "1"
		}
		_ = os.Remove(curlCalls)
		_ = os.Remove(ghOut)
		cmd := exec.Command(bash, installSh)
		cmd.Env = append(os.Environ(),
			"PATH="+fakeBin+":"+os.Getenv("PATH"),
			"FAIL_ASSET="+fa,
			"RUNNER_OS=Linux",
			"RUNNER_ARCH=X64",
			"BGRAPH_VERSION=v1.2.3",
			"BGRAPH_REPO="+repo,
			"RUNNER_TOOL_CACHE="+toolCache,
			"RUNNER_TEMP="+runnerTemp,
			"GITHUB_PATH="+ghPath,
			"GITHUB_OUTPUT="+ghOut,
		)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	assetDownloads := func() int {
		b, _ := os.ReadFile(curlCalls)
		return strings.Count(string(b), "/releases/download/v1.2.3/"+assetName)
	}
	installedBin := func() string {
		for _, ln := range strings.Split(string(mustRead(t, ghOut)), "\n") {
			if p, ok := strings.CutPrefix(ln, "path="); ok {
				return p
			}
		}
		t.Fatalf("no path= in GITHUB_OUTPUT: %s", mustRead(t, ghOut))
		return ""
	}

	// 1. Cold install: downloads, verifies the checksum, keeps the verified archive in
	// $RUNNER_TOOL_CACHE/bgraph/<owner>/<name>/<version>/<arch>/.
	out1, err := runInstall("qxbao/bgraph", false)
	if err != nil {
		t.Fatalf("cold install failed: %v\n%s", err, out1)
	}
	cachedArchive := filepath.Join(toolCache, "bgraph", "qxbao", "bgraph", "1.2.3", "amd64", assetName)
	if _, err := os.Stat(cachedArchive); err != nil {
		t.Fatalf("expected the verified archive at %s: %v", cachedArchive, err)
	}
	if !strings.Contains(out1, "Installing bgraph from github.com/qxbao/bgraph") || assetDownloads() != 1 {
		t.Fatalf("cold install must name the repository and download once:\n%s", out1)
	}
	if b := installedBin(); strings.HasPrefix(b, toolCache) {
		t.Fatalf("the binary must be extracted outside the tool cache, got %s", b)
	}

	// 2. Warm install: the archive is not downloaded again (the download would fail), but checksums.txt is, and the
	// cached archive is verified against it.
	out2, err := runInstall("qxbao/bgraph", true)
	if err != nil {
		t.Fatalf("warm install from RUNNER_TOOL_CACHE failed: %v\n%s", err, out2)
	}
	if !strings.Contains(out2, "Using cached "+assetName) || assetDownloads() != 0 {
		t.Errorf("expected a verified cache hit without downloading the archive, got:\n%s", out2)
	}
	if !strings.Contains(string(mustRead(t, curlCalls)), "checksums.txt") {
		t.Errorf("a cache hit must still fetch checksums.txt")
	}
	if b, err := exec.Command(installedBin(), "version").Output(); err != nil || !strings.Contains(string(b), "bgraph 1.2.3") {
		t.Errorf("installed binary does not run: %v %s", err, b)
	}

	// 3. A replaced (or truncated) cached archive fails verification: warn, download again, and fix the cache.
	if err := os.WriteFile(cachedArchive, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	out3, err := runInstall("qxbao/bgraph", false)
	if err != nil || !strings.Contains(out3, "does not match checksums.txt") || !strings.Contains(out3, "Checksum OK") || assetDownloads() != 1 {
		t.Fatalf("expected a re-download when the cached archive does not verify: err=%v\n%s", err, out3)
	}
	if b := mustRead(t, cachedArchive); !bytes.Equal(b, tgz.Bytes()) {
		t.Fatal("the tool cache must hold the verified archive again")
	}
	// ...and with the download failing, a bad cached archive is an error, never run.
	if err := os.WriteFile(cachedArchive, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runInstall("qxbao/bgraph", true); err == nil {
		t.Fatalf("a cached archive that does not verify must not be used:\n%s", out)
	}

	// 4. Another repository's release with the same tag does not reuse the cache entry.
	out4, err := runInstall("someone/bgraph", false)
	if err != nil || strings.Contains(out4, "Using cached") || assetDownloads() != 1 {
		t.Fatalf("a different repository must download its own release: err=%v\n%s", err, out4)
	}
	if _, err := os.Stat(filepath.Join(toolCache, "bgraph", "someone", "bgraph", "1.2.3", "amd64", assetName)); err != nil {
		t.Fatalf("expected a separate cache entry per repository: %v", err)
	}

	// 5. An invalid repository is refused before any download.
	if out, err := runInstall("../../etc", false); err == nil || !strings.Contains(out, "invalid repository") {
		t.Fatalf("expected an invalid repository error, got err=%v\n%s", err, out)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return b
}
