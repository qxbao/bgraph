package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph"
)

func TestUpsertRemoveBlock(t *testing.T) {
	for name, orig := range map[string]string{
		"empty":     "",
		"lf":        "# Project\n\nSome rules.\n",
		"crlf":      "# Project\r\n\r\nSome rules.\r\n",
		"no-eol":    "# Project",
		"trailing":  "# Project\n\n\n",
		"only-text": "x\n",
	} {
		t.Run(name, func(t *testing.T) {
			once := UpsertBlock(orig, Block())
			if strings.Count(once, BlockStart) != 1 || strings.Count(once, BlockEnd) != 1 {
				t.Fatalf("markers: %q", once)
			}
			if twice := UpsertBlock(once, Block()); twice != once {
				t.Errorf("not idempotent:\n%q\n%q", once, twice)
			}
			if strings.Contains(orig, "\r\n") && strings.Count(once, "\n") != strings.Count(once, "\r\n") {
				t.Errorf("mixed line endings: %q", once)
			}
			updated := UpsertBlock(once, "new text\n")
			if !strings.Contains(updated, "new text") || strings.Contains(updated, "Running tests") {
				t.Errorf("replace: %q", updated)
			}
			back, ok := RemoveBlock(once)
			if !ok {
				t.Fatal("block not found")
			}
			if strings.TrimRight(back, "\r\n") != strings.TrimRight(orig, "\r\n") {
				t.Errorf("remove: got %q, want %q", back, orig)
			}
		})
	}
	// A block in the middle keeps the text around it.
	mid := "a\n\n" + BlockStart + "\nold\n" + BlockEnd + "\n\nb\n"
	if got, _ := RemoveBlock(mid); got != "a\n\nb\n" {
		t.Errorf("middle: %q", got)
	}
	// A start marker without an end marker is never treated as a block: nothing is lost.
	broken := "a\n" + BlockStart + "\nuser text\n"
	if got := UpsertBlock(broken, "x"); !strings.Contains(got, "user text") || !strings.HasPrefix(got, broken[:len(broken)-1]) {
		t.Errorf("broken: %q", got)
	}
	if _, ok := RemoveBlock(broken); ok {
		t.Error("broken block removed")
	}
}

func TestGuidanceText(t *testing.T) {
	if b := Block(); !strings.Contains(b, "bgraph command") || !strings.Contains(b, "scope: full") || strings.Contains(b, "MUST") {
		t.Errorf("block: %s", b)
	}
	s := Skill()
	if !strings.HasPrefix(s, "---\nname: "+SkillName+"\ndescription: ") || !strings.Contains(s, skillMarker) {
		t.Errorf("skill: %s", s)
	}
	if !strings.Contains(Instructions, ToolTestCommands) || !strings.Contains(Instructions, ToolDependents) ||
		!strings.Contains(Instructions, ToolUnresolved) || !strings.Contains(Instructions, ToolRepoStatus) ||
		!strings.Contains(Instructions, "compact=true") {
		t.Errorf("instructions: %s", Instructions)
	}
}

func TestIsFullSuiteCommand(t *testing.T) {
	full := []string{
		"go test ./...",
		"go test -count=1 -race ./...",
		"cd sub && go test ./... 2>&1 | tail -20",
		"cd D:/Projects/bgraph && go test ./...",
		"npm test",
		"npm run test",
		"pnpm test -- --coverage",
		"yarn test",
		"bun test",
		"pytest",
		"pytest -q -x",
		"python -m pytest",
		"uv run pytest -q",
		"cargo test",
		"cargo test --workspace -- --nocapture",
		"cargo nextest run",
		"mvn -q test",
		"./mvnw verify",
		"./gradlew test",
		"gradlew.bat check",
		"dotnet test",
		"dotnet test App.sln",
		"npx vitest run",
		"npx jest --ci",
		"bundle exec rspec",
		"bin/rails test",
		"bundle exec rake test",
		"vendor/bin/phpunit",
		"composer test",
		"composer run test",
		"composer run-script test",
		"composer test -- --colors=always",
		"swift test",
		"swift test --parallel",
		"swift test -c release",
		"xcrun swift test --parallel",
		"ctest",
		"ctest --test-dir build --output-on-failure",
		"ctest -C Release build",
		"meson test",
		"meson test -C build --print-errorlogs",
		"meson test -C build -t 2",
		"dart test",
		"dart test -r compact",
		"dart run test",
		"fvm dart test",
		"flutter test",
		"flutter test --coverage",
		"flutter test --no-pub",
		"flutter test -d chrome",
		"fvm flutter test",
		"make test",
		"CI=1 npm test",
		"tox",
	}
	partial := []string{
		"go test ./internal/foo",
		"go test -run TestX ./...",
		"go test",
		"go build ./...",
		"npm run build",
		"npm test -- src/a.test.ts",
		"pytest tests/test_a.py",
		"pytest -k slow",
		"cargo test parser",
		"cargo test -p core",
		"mvn -Dtest=FooTest test",
		"mvn -pl core test",
		"./gradlew test --tests com.x.FooTest",
		"dotnet test --filter Name~Foo",
		"dotnet test src/App.Tests/App.Tests.csproj",
		"npx vitest run src/a.test.ts",
		"npx jest -t parses",
		"bundle exec rspec spec/models/user_spec.rb",
		"composer test -- tests/Unit/FooTest.php",
		"composer test -- --filter FooTest",
		"composer test -- --testsuite unit",
		"composer install",
		"swift test --filter FooTests",
		"swift test --skip ^(?:OtherTests)\\.",
		"swift test -s FooTests.testBar",
		"swift test list",
		"swift test --package-path Packages/Core",
		"ctest --test-dir build -R '^foo$'",
		"ctest -L unit",
		"ctest -E slow",
		"ctest --rerun-failed",
		"ctest -N",
		"ctest -S ci.cmake",
		"ctest --version",
		"ctest --test-dir build --tests-from-file failed.txt",
		"ctest --exclude-from-file=skip.txt",
		"ctest -U -R a -L b",
		"ctest --union -R a",
		"ctest --print-labels",
		"meson test -C build unit_a",
		"meson test -C build --suite fast",
		"meson test --list",
		"dart test test/a_test.dart",
		"dart test -n parses",
		"dart test -t unit",
		"dart run build_runner build",
		"flutter test test/widget_test.dart",
		"flutter test integration_test",
		"flutter test --plain-name login",
		"bgraph command",
		"bgraph command | sh",
		"cd /d/Projects/bgraph && go test ./internal/foo",
		"git status",
		"make build",
		"",
	}
	for _, c := range full {
		if !IsFullSuiteCommand(c) {
			t.Errorf("IsFullSuiteCommand(%q) = false, want true", c)
		}
	}
	for _, c := range partial {
		if IsFullSuiteCommand(c) {
			t.Errorf("IsFullSuiteCommand(%q) = true, want false", c)
		}
	}
}

func TestHook(t *testing.T) {
	h := Hook{StateDir: t.TempDir()}
	input := func(session, tool, cmd string) []byte {
		b, _ := json.Marshal(map[string]any{"session_id": session, "hook_event_name": "PostToolUse", "tool_name": tool,
			"tool_input": map[string]any{"command": cmd}})
		return b
	}
	out, err := h.Handle(input("s/1", "Bash", "go test ./..."))
	if err != nil || out == nil {
		t.Fatalf("first: %s %v", out, err)
	}
	var obj struct {
		HSO struct {
			Event   string `json:"hookEventName"`
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out, &obj); err != nil || obj.HSO.Event != "PostToolUse" || obj.HSO.Context != Nudge {
		t.Errorf("output: %s %v", out, err)
	}
	if out, _ := h.Handle(input("s/1", "Bash", "npm test")); out != nil {
		t.Errorf("second nudge in the same session: %s", out)
	}
	if out, _ := h.Handle(input("s2", "Bash", "npm test")); out == nil {
		t.Error("another session is nudged")
	}
	if out, _ := h.Handle(input("ps", "PowerShell", "go test ./... 2>&1 | Select-Object -Last 20")); out == nil {
		t.Error("Claude Code's PowerShell tool is not nudged")
	}
	for _, in := range [][]byte{input("s3", "Bash", "go test ./pkg"), input("s3", "Edit", "go test ./..."), []byte("not json")} {
		if out, err := h.Handle(in); out != nil || err != nil {
			t.Errorf("Handle(%s) = %s, %v", in, out, err)
		}
	}
	// s3 was never nudged, so a real full run still is.
	if out, _ := h.Handle(input("s3", "Bash", "pytest")); out == nil {
		t.Error("s3 full run not nudged")
	}
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, root, rel string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	return string(b), err == nil
}

func actions(cs []Change) map[string]string {
	m := map[string]string{}
	for _, c := range cs {
		m[c.Path] = c.Action
	}
	return m
}

func TestInstallUninstall(t *testing.T) {
	root := t.TempDir()
	claude := "# Rules\n\n@AGENTS.md\n"
	agentsMD := "# Agents\n\nBe careful.\n"
	settings := `{"permissions":{"allow":["Bash(go test:*)"]},"hooks":{"PostToolUse":[{"matcher":"Edit","hooks":[{"type":"command","command":"fmt && lint"}]}]}}`
	write(t, root, "CLAUDE.md", claude)
	write(t, root, "AGENTS.md", agentsMD)
	write(t, root, ".claude/settings.local.json", settings)
	write(t, root, ".mcp.json", `{"mcpServers":{"other":{"command":"x"}}}`)

	opt := InstallOptions{Skill: true, Hook: true, MCP: true}
	cs, err := Install(root, opt)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"CLAUDE.md":                           "skipped", // imports AGENTS.md
		"AGENTS.md":                           "updated",
		".claude/skills/bgraph-test/SKILL.md": "created",
		".agents/skills/bgraph-test/SKILL.md": "created",
		".claude/settings.local.json":         "updated",
		".codex/hooks.json":                   "created",
		".mcp.json":                           "updated",
	}
	if got := actions(cs); len(got) != len(want) {
		t.Errorf("install = %v", got)
	} else {
		for k, v := range want {
			if got[k] != v {
				t.Errorf("install %s = %s, want %s", k, got[k], v)
			}
		}
	}
	if s, _ := read(t, root, "AGENTS.md"); !strings.HasPrefix(s, agentsMD) || !strings.Contains(s, BlockStart) {
		t.Errorf("AGENTS.md = %q", s)
	}
	s, _ := read(t, root, ".claude/settings.local.json")
	if !strings.Contains(s, `"fmt && lint"`) || !strings.Contains(s, HookCommand) || !strings.Contains(s, "Bash(go test:*)") ||
		!strings.Contains(s, `"Bash|PowerShell"`) {
		t.Errorf("settings = %s", s)
	}
	if s, _ := read(t, root, ".codex/hooks.json"); !strings.Contains(s, HookCommand) || !strings.Contains(s, `"PostToolUse"`) {
		t.Errorf(".codex/hooks.json = %s", s)
	}
	if s, _ := read(t, root, ".mcp.json"); !strings.Contains(s, `"other"`) || !strings.Contains(s, `"bgraph"`) {
		t.Errorf(".mcp.json = %s", s)
	}

	// Idempotent.
	cs, err = Install(root, opt)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.Action != "unchanged" && c.Action != "skipped" {
			t.Errorf("second install changed %s: %s", c.Path, c.Action)
		}
	}

	// Uninstall restores the user's files and removes what bgraph created.
	if _, err := Uninstall(root); err != nil {
		t.Fatal(err)
	}
	if s, _ := read(t, root, "AGENTS.md"); s != agentsMD {
		t.Errorf("AGENTS.md after uninstall = %q", s)
	}
	if s, _ := read(t, root, "CLAUDE.md"); s != claude {
		t.Errorf("CLAUDE.md after uninstall = %q", s)
	}
	for _, rel := range []string{".claude/skills/bgraph-test/SKILL.md", ".agents/skills/bgraph-test"} {
		if _, ok := read(t, root, rel); ok {
			t.Errorf("%s still exists", rel)
		}
		if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
			t.Errorf("%s still exists", rel)
		}
	}
	var got, orig map[string]any
	s, _ = read(t, root, ".claude/settings.local.json")
	json.Unmarshal([]byte(s), &got)
	json.Unmarshal([]byte(settings), &orig)
	gb, _ := json.Marshal(got)
	ob, _ := json.Marshal(orig)
	if string(gb) != string(ob) {
		t.Errorf("settings after uninstall = %s, want %s", gb, ob)
	}
	if s, _ := read(t, root, ".mcp.json"); strings.Contains(s, "bgraph") || !strings.Contains(s, "other") {
		t.Errorf(".mcp.json after uninstall = %s", s)
	}
	if cs, _ := Uninstall(root); len(cs) != 0 {
		t.Errorf("second uninstall = %v", cs)
	}
}

func TestInstallFreshRepo(t *testing.T) {
	root := t.TempDir()
	cs, err := Install(root, InstallOptions{Skill: true, Hook: true, MCP: true})
	if err != nil {
		t.Fatal(err)
	}
	a := actions(cs)
	if a["CLAUDE.md"] != "created" || a["AGENTS.md"] != "created" || a[".claude/settings.local.json"] != "created" {
		t.Errorf("install = %v", a)
	}
	if _, err := Uninstall(root); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		t.Errorf("left behind: %s", e.Name())
	}
	if _, ok := read(t, root, ".claude/settings.local.json"); ok {
		t.Error("empty settings file left behind")
	}
}

func TestInstallKeepsUserSkill(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".claude/skills/bgraph-test/SKILL.md", "my own skill\n")
	cs, err := Install(root, InstallOptions{Targets: []Target{TargetClaude}, Skill: true})
	if err != nil {
		t.Fatal(err)
	}
	if a := actions(cs); a[".claude/skills/bgraph-test/SKILL.md"] != "skipped" || a["AGENTS.md"] != "" {
		t.Errorf("install = %v", a)
	}
	Uninstall(root)
	if s, _ := read(t, root, ".claude/skills/bgraph-test/SKILL.md"); s != "my own skill\n" {
		t.Errorf("user skill = %q", s)
	}
	// A customized MCP entry is the user's: neither replaced nor removed.
	write(t, root, ".mcp.json", `{"mcpServers":{"bgraph":{"command":"/opt/bgraph","args":["mcp","--root","."]}}}`)
	Install(root, InstallOptions{MCP: true})
	Uninstall(root)
	if s, _ := read(t, root, ".mcp.json"); !strings.Contains(s, "/opt/bgraph") {
		t.Errorf(".mcp.json = %s", s)
	}
}

func TestParseTargets(t *testing.T) {
	if ts, err := ParseTargets("auto"); err != nil || ts != nil {
		t.Errorf("auto = %v %v", ts, err)
	}
	if ts, err := ParseTargets("claude, agents"); err != nil || len(ts) != 2 {
		t.Errorf("both = %v %v", ts, err)
	}
	if _, err := ParseTargets("cursor"); err == nil {
		t.Error("unknown target accepted")
	}
}

func TestSpecs(t *testing.T) {
	specs, err := Specs()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range specs {
		names = append(names, s.Name)
		var in, out map[string]any
		if err := json.Unmarshal(s.InputSchema, &in); err != nil || in["type"] != "object" {
			t.Errorf("%s input schema: %s", s.Name, s.InputSchema)
		}
		if err := json.Unmarshal(s.OutputSchema, &out); err != nil || out["type"] != "object" {
			t.Errorf("%s output schema: %s", s.Name, s.OutputSchema)
		}
		if s.ReadOnly == (s.Name == ToolTestCommands) || s.Description == "" {
			t.Errorf("%s: %+v (only test_commands, which writes list files, is not read-only)", s.Name, s)
		}
	}
	if len(specs) > 8 {
		t.Errorf("MCP tool count = %d, must stay <= 8", len(specs))
	}
	if strings.Join(names, ",") != "affected_tests,test_commands,dependents_of,explain_selection,unresolved_imports,repo_status,impact_preview" {
		t.Errorf("names = %v", names)
	}
	// The embedded Command is flattened, as encoding/json does.
	tc := string(specs[1].OutputSchema)
	for _, k := range []string{`"argv"`, `"shell"`, `"runner"`, `"project"`} {
		if !strings.Contains(tc, k) {
			t.Errorf("test_commands output schema lacks %s: %s", k, tc)
		}
	}
	if _, err := (&Tools{}).Call(context.Background(), "nope", nil); err == nil {
		t.Error("unknown tool accepted")
	}
}

func TestAgentTestCommandsRunnerArgsParity(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@e", "-c", "core.autocrlf=false"}, args...)...)
		c.Dir = root
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("init", "-q", "-b", "main")
	write("pyproject.toml", "[tool.pytest.ini_options]\n")
	write("src/root_mod.py", "X = 1\n")
	write("tests/test_root.py", "from src.root_mod import X\ndef test_r(): assert X == 1\n")
	write("services/api/pyproject.toml", "[tool.pytest.ini_options]\n")
	write("services/api/api_mod.py", "Y = 1\n")
	write("services/api/test_api.py", "from api_mod import Y\ndef test_a(): assert Y == 1\n")
	write("bgraph.toml", `[runner_args]
pytest = ["-k", "smoke"]
"pytest@services/api" = ["-m", "not slow"]

[runner_env]
pytest = ["GLOBAL_PY=1"]
"pytest@services/api" = ["API_ENV=staging"]
`)
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "init")
	write("src/root_mod.py", "X = 2\n")
	write("services/api/api_mod.py", "Y = 2\n")

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	tools := NewTools(ix)
	out, err := tools.TestCommands(ctx, TestCommandsInput{Base: "HEAD"})
	if err != nil || len(out.Commands) != 2 {
		t.Fatalf("TestCommands: %+v (%v)", out, err)
	}
	// Commands sorted by project: "." then "services/api".
	cRoot, cAPI := out.Commands[0], out.Commands[1]
	if !slices.Equal(cRoot.Env, []string{"GLOBAL_PY=1"}) || !strings.HasSuffix(cRoot.Shell, "tests/test_root.py -k smoke") ||
		!strings.HasPrefix(cRoot.Shell, "GLOBAL_PY=1 ") {
		t.Errorf("root command mismatch: %+v", cRoot)
	}
	wantAPIShell := "(cd services/api && API_ENV=staging python -m pytest --rootdir . -c pyproject.toml test_api.py -m 'not slow')"
	if !slices.Equal(cAPI.Env, []string{"API_ENV=staging"}) || cAPI.Shell != wantAPIShell {
		t.Errorf("services/api command = %+v, want shell %q", cAPI, wantAPIShell)
	}

	raw, err := tools.TestCommands(ctx, TestCommandsInput{Base: "HEAD", NoRunnerArgs: true})
	if err != nil || len(raw.Commands) != 2 {
		t.Fatalf("TestCommands(NoRunnerArgs): %+v (%v)", raw, err)
	}
	if len(raw.Commands[0].Env) != 0 || strings.Contains(raw.Commands[0].Shell, "-k smoke") ||
		len(raw.Commands[1].Env) != 0 || strings.Contains(raw.Commands[1].Shell, "not slow") {
		t.Errorf("NoRunnerArgs failed to omit setup: %+v", raw.Commands)
	}
}

func TestMultiHostMCPInstallAutoDetectAndPreservation(t *testing.T) {
	root := t.TempDir()
	write(t, root, "AGENTS.md", "# Agents\n")
	write(t, root, ".cursor/mcp.json", `{"mcpServers":{"existing":{"command":"cursor-tool"}}}`)
	write(t, root, ".vscode/mcp.json", `{"inputs":[{"id":"key","type":"promptString"}],"servers":{"existing":{"type":"stdio","command":"vs-tool"}}}`)
	codexOrig := "# User Codex config\nmodel = \"gpt-5\"\n\n[mcp_servers.other]\ncommand = \"other-mcp\"\nargs = [\"serve\"]\n"
	write(t, root, ".codex/config.toml", codexOrig)

	// Auto-detects .cursor, .vscode and .codex (without writing .mcp.json when no Claude files exist).
	cs, err := Install(root, InstallOptions{MCP: true})
	if err != nil {
		t.Fatal(err)
	}
	got := actions(cs)
	want := map[string]string{
		"AGENTS.md":          "updated",
		".cursor/mcp.json":   "updated",
		".vscode/mcp.json":   "updated",
		".codex/config.toml": "updated",
	}
	if len(got) != len(want) {
		t.Fatalf("install actions = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("install %s = %s, want %s", k, got[k], v)
		}
	}

	if s, _ := read(t, root, ".cursor/mcp.json"); !strings.Contains(s, `"existing"`) || !strings.Contains(s, `"bgraph"`) {
		t.Errorf(".cursor/mcp.json = %s", s)
	}
	if s, _ := read(t, root, ".vscode/mcp.json"); !strings.Contains(s, `"inputs"`) || !strings.Contains(s, `"vs-tool"`) ||
		!strings.Contains(s, `"type": "stdio"`) || !strings.Contains(s, `"bgraph"`) {
		t.Errorf(".vscode/mcp.json = %s", s)
	}
	if s, _ := read(t, root, ".codex/config.toml"); !strings.Contains(s, "# User Codex config") ||
		!strings.Contains(s, `model = "gpt-5"`) || !strings.Contains(s, "[mcp_servers.other]") ||
		!strings.Contains(s, "[mcp_servers.bgraph]") {
		t.Errorf(".codex/config.toml = %s", s)
	}

	// Idempotent second run.
	cs, err = Install(root, InstallOptions{MCP: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.Action != "unchanged" {
			t.Errorf("second install changed %s: %s", c.Path, c.Action)
		}
	}

	// Uninstall removes bgraph entries while keeping user comments and sibling servers intact.
	if _, err := Uninstall(root); err != nil {
		t.Fatal(err)
	}
	if s, _ := read(t, root, ".cursor/mcp.json"); strings.Contains(s, "bgraph") || !strings.Contains(s, `"existing"`) {
		t.Errorf(".cursor/mcp.json after uninstall = %s", s)
	}
	if s, _ := read(t, root, ".vscode/mcp.json"); strings.Contains(s, "bgraph") || !strings.Contains(s, `"inputs"`) || !strings.Contains(s, `"vs-tool"`) {
		t.Errorf(".vscode/mcp.json after uninstall = %s", s)
	}
	if s, _ := read(t, root, ".codex/config.toml"); s != codexOrig {
		t.Errorf(".codex/config.toml after uninstall:\ngot:  %q\nwant: %q", s, codexOrig)
	}
}

func TestMultiHostMCPCustomizedEntriesPreservedAndCleanRemoval(t *testing.T) {
	// 1. Fresh repo with all 4 MCP hosts removes all generated files and empty dirs on Uninstall.
	fresh := t.TempDir()
	allMCP, err := ParseMCPTargets("all")
	if err != nil || len(allMCP) != 4 {
		t.Fatalf("ParseMCPTargets(all) = %v, %v", allMCP, err)
	}
	if _, err := Install(fresh, InstallOptions{Skill: true, Hook: true, MCP: true, MCPTargets: allMCP}); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{".mcp.json", ".cursor/mcp.json", ".vscode/mcp.json", ".codex/config.toml"} {
		if _, ok := read(t, fresh, rel); !ok {
			t.Errorf("missing %s", rel)
		}
	}
	if _, err := Uninstall(fresh); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(fresh); len(entries) != 0 {
		t.Errorf("files left behind after uninstall: %v", entries)
	}

	// 2. User-customized bgraph MCP entries are neither clobbered by Install nor deleted by Uninstall.
	cust := t.TempDir()
	write(t, cust, ".cursor/mcp.json", `{"mcpServers":{"bgraph":{"command":"/custom/bgraph","args":["mcp"]}}}`)
	write(t, cust, ".vscode/mcp.json", `{"servers":{"bgraph":{"type":"stdio","command":"/custom/bgraph","args":["mcp"]}}}`)
	customCodex := "[mcp_servers.bgraph]\ncommand = \"/custom/bgraph\"\nargs = [\"mcp\", \"--trust-native-env\"]\n"
	write(t, cust, ".codex/config.toml", customCodex)

	if _, err := Install(cust, InstallOptions{MCP: true, MCPTargets: allMCP}); err != nil {
		t.Fatal(err)
	}
	if _, err := Uninstall(cust); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{".cursor/mcp.json", ".vscode/mcp.json", ".codex/config.toml"} {
		if s, _ := read(t, cust, rel); !strings.Contains(s, "/custom/bgraph") {
			t.Errorf("customized %s was altered: %s", rel, s)
		}
	}
}

func TestAgentInstallDoesNotWidenWorkingTreeSelection(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root := t.TempDir()
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(cfg, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	runGit := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@e", "-c", "core.autocrlf=false"}, args...)...)
		c.Dir = root
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	runGit("init", "-q", "-b", "main")
	write(t, root, "package.json", `{"name":"demo","devDependencies":{"vitest":"^2.0.0"}}`)
	write(t, root, "src/a.ts", "export const a = 1;\n")
	write(t, root, "src/a.test.ts", "import { a } from './a';\n")
	write(t, root, "src/b.ts", "export const b = 1;\n")
	write(t, root, "src/b.test.ts", "import { b } from './b';\n")
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "init")

	allMCP, _ := ParseMCPTargets("all")
	if _, err := Install(root, InstallOptions{Skill: true, Hook: true, MCP: true, MCPTargets: allMCP}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, root, bgraph.Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// 1. Agent install files alone in the working tree must NOT trigger ReasonUnknownFile widening.
	sel, err := ix.Select(ctx, bgraph.Change{Base: "HEAD", Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if sel.Scope != bgraph.TierNone || len(sel.Tests) != 0 || len(sel.Widening) != 0 {
		t.Fatalf("agent install widened clean repo: scope=%s tests=%v widening=%+v", sel.Scope, sel.Tests, sel.Widening)
	}

	// 2. Editing src/a.ts with untracked agent configs present selects ONLY src/a.test.ts at TierGraph.
	write(t, root, "src/a.ts", "export const a = 2;\n")
	sel, err = ix.Select(ctx, bgraph.Change{Base: "HEAD", Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if sel.Scope != bgraph.TierGraph || len(sel.Tests) != 1 || sel.Tests[0].Unit != "src/a.test.ts" || len(sel.Widening) != 0 {
		t.Fatalf("unexpected selection with untracked agent configs: scope=%s tests=%+v widening=%+v", sel.Scope, sel.Tests, sel.Widening)
	}

	// 3. Fail-closed check: if a test explicitly imports .mcp.json, changing .mcp.json still selects that test.
	write(t, root, "src/a.ts", "export const a = 1;\n")
	write(t, root, "src/mcp.test.ts", "import cfg from '../.mcp.json';\nconsole.log(cfg);\n")
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "commit agent files and importer test")
	write(t, root, ".mcp.json", "{\n  \"mcpServers\": {\n    \"bgraph\": {\n      \"args\": [\"mcp\"],\n      \"command\": \"bgraph\"\n    },\n    \"extra\": {\"command\": \"x\"}\n  }\n}\n")
	sel, err = ix.Select(ctx, bgraph.Change{Base: "HEAD", Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	if sel.Scope != bgraph.TierGraph || len(sel.Tests) != 1 || sel.Tests[0].Unit != "src/mcp.test.ts" {
		t.Fatalf("graph-referenced .mcp.json failed open: scope=%s tests=%+v", sel.Scope, sel.Tests)
	}
}

func TestAgentInstallIdempotentCursorVSCodeAndInlineCodexTOML(t *testing.T) {
	// 1. In a .cursor-only or .vscode-only repo without pre-existing CLAUDE.md/AGENTS.md,
	// repeated Install({Skill: true, Hook: true, MCP: true}) must stay 100% idempotent and NEVER create .mcp.json.
	for _, hostDir := range []string{".cursor", ".vscode"} {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, hostDir), 0o755); err != nil {
			t.Fatal(err)
		}
		opt := InstallOptions{Skill: true, Hook: true, MCP: true}
		if _, err := Install(root, opt); err != nil {
			t.Fatalf("%s first install: %v", hostDir, err)
		}
		if _, exists := read(t, root, ".mcp.json"); exists {
			t.Fatalf("%s first install unexpectedly created .mcp.json", hostDir)
		}
		cs2, err := Install(root, opt)
		if err != nil {
			t.Fatalf("%s second install: %v", hostDir, err)
		}
		for _, c := range cs2 {
			if c.Action != "unchanged" {
				t.Errorf("%s second install modified %s (%s)", hostDir, c.Path, c.Action)
			}
		}
		if _, exists := read(t, root, ".mcp.json"); exists {
			t.Fatalf("%s second install unexpectedly created .mcp.json", hostDir)
		}
	}

	// 2. Inline `mcp_servers = { other = { command = "x" } }` in .codex/config.toml must produce valid TOML on Install & Uninstall.
	codexRoot := t.TempDir()
	write(t, codexRoot, ".codex/config.toml", "model = \"gpt-5\"\nmcp_servers = { other = { command = \"x\" } }\n")
	if _, err := Install(codexRoot, InstallOptions{MCP: true}); err != nil {
		t.Fatalf("codex inline table install: %v", err)
	}
	if _, exists := read(t, codexRoot, ".mcp.json"); exists {
		t.Fatalf("codex-only repo unexpectedly created .mcp.json")
	}
	// Second install must succeed (valid TOML) and report unchanged on .codex/config.toml.
	cs2, err := Install(codexRoot, InstallOptions{MCP: true})
	if err != nil {
		t.Fatalf("codex inline table second install (invalid TOML?): %v", err)
	}
	for _, c := range cs2 {
		if c.Action != "unchanged" {
			t.Errorf("codex second install changed %s: %s", c.Path, c.Action)
		}
	}
	if _, err := Uninstall(codexRoot); err != nil {
		t.Fatalf("codex inline table uninstall: %v", err)
	}
	after, ok := read(t, codexRoot, ".codex/config.toml")
	if !ok || strings.Contains(after, "bgraph") || !strings.Contains(after, "other") || !strings.Contains(after, "gpt-5") {
		t.Fatalf("unexpected .codex/config.toml after uninstall:\n%s", after)
	}
}
