# Coding agents

An agent that knows about bgraph runs the tests its change can affect after every edit, instead of the whole suite or no
test at all. Telling it takes two things: a way to ask (the CLI or the MCP server) and a few lines of guidance it reads at
the right moment. This page covers both, and the Go API for tools that drive agents themselves.

## Quick setup

```sh
bgraph agent install            # guidance block in CLAUDE.md / AGENTS.md
bgraph agent install --skill    # also the /bgraph-test skill
claude mcp add bgraph -- bgraph mcp --root .
```

`bgraph agent uninstall` removes everything `install` can write.

## What `bgraph agent install` writes

| Piece | Where | Default |
|---|---|---|
| Guidance block | `CLAUDE.md` and/or `AGENTS.md` (see targets) | always |
| `bgraph-test` skill | `.claude/skills/bgraph-test/SKILL.md`, `.agents/skills/bgraph-test/SKILL.md` | `--skill` |
| PostToolUse hook | `.claude/settings.local.json` (Claude Code), `.codex/hooks.json` (Codex) | `--hook` |
| MCP server entry | `.mcp.json` (Claude Code), `.cursor/mcp.json` (Cursor), `.vscode/mcp.json` (VS Code), `.codex/config.toml` (Codex) | `--mcp[=auto\|all\|claude,cursor,vscode,codex]` / `--mcp-target` |

**Targets.** `--target claude` writes `CLAUDE.md` (Claude Code), `--target agents` writes `AGENTS.md` (Codex, Cursor,
Antigravity, opencode and other agents that read it). The default, `auto`, updates whichever of the two exist, and both
when neither does. A `CLAUDE.md` that imports `AGENTS.md` (an `@AGENTS.md` line) is skipped when `AGENTS.md` is written,
so the guidance is never read twice.

**The block** sits between `<!-- bgraph:start -->` and `<!-- bgraph:end -->`. A new install replaces it; text outside
the markers is never touched, and the file's line endings are kept. It is a few lines of plain statements: run
`bgraph command` after a change and run what it prints, `scope: full` means the whole suite, `bgraph explain` says why,
CI remains the final check. It names the CLI rather than the MCP tools because subagents do not see MCP server
instructions, and because it then works without the server.

**The skill** runs the affected tests on request (`/bgraph-test`) or before a change is reported as done. A
`SKILL.md` that bgraph did not write is never overwritten or removed.

**The hook** runs `bgraph agent hook` after every shell command (Claude Code's `Bash` and, on Windows, `PowerShell`
tools; Codex's `Bash`). When the command ran a whole test suite across any of bgraph's 11 ecosystems (`go test ./...`,
`npm test`, `pytest` or `cargo test` without a filter, `mvn test`, `./gradlew test`, `dotnet test`, `rspec`, `phpunit`
or `composer test`, `swift test`, `ctest`, `meson test`, `dart test` or `flutter test`, `make test` and similar), it adds
one sentence to the agent's context pointing at `bgraph command`, at most once per session. Targeted or filtered runs
(`go test ./pkg`, `pytest -k ...`, `swift test --skip ...`, `ctest -R ...`, `meson test -C build foo`,
`dart test test/a_test.dart`, `composer test -- --filter ...`) are left alone. It never blocks a command and never fails
one. Both agents share the hook protocol, so one command serves both:

- Claude Code: the hook goes to `settings.local.json`, which Claude Code keeps out of git, because it needs `bgraph` on
  `PATH` on every machine that runs it.
- Codex: the hook goes to the project's `.codex/hooks.json`. Codex reads it only in a trusted project, and runs it only
  after the user approves it once (`/hooks` in the Codex TUI; `codex exec --dangerously-bypass-hook-trust` skips the
  approval for one run).

Every step is idempotent: a second `install` reports each file `unchanged`, and unreferenced agent configuration files
(`.mcp.json`, `.claude/settings*.json`, `.codex/{hooks.json,config.toml}`, `.cursor/mcp.json`, `.vscode/mcp.json`) are
classified as harmless so local untracked hooks or MCP files never widen working-tree selections (any repository whose
tests explicitly import or read those files stays 100% fail-closed). JSON files keep their content and user-customized
`bgraph` entries untouched. `--json` prints the changes as JSON.

### Why this shape

Agents ignore tools they are not told about, and tool descriptions alone rarely change what they do. General code-graph
tools reached the same conclusion and added instruction-file blocks and hooks. Their experience also showed what to
avoid: long imperative blocks (`MUST`, `NEVER`) that are re-read on every turn and get flagged as prompt injection,
hooks that deny file reads (agents work around them, and runs get slower), and guidance written into a repository
without being asked. bgraph's guidance is short, factual, opt-in, and removable.

bgraph also has it easier than a general code graph: an agent already runs tests after an edit, so the guidance only
replaces *which* tests, at a moment the agent has already chosen.

## MCP server and tools

```sh
bgraph mcp [--root DIR] [--state-dir DIR] [--remote[=ADDR]] [--local-fallback] [--text-only] [--ops-log FILE] [--python EXE] [--node EXE] [--ruby EXE] [--php EXE] [--go EXE] [--cargo EXE] [--dart EXE] [--flutter EXE] [--elixir EXE] [--trust-native-env]
```

`bgraph mcp` serves seven tools over stdio (all read-only except `test_commands`, which writes runner list files into
`list_dir`: a relative `list_dir` goes under the state directory, never the working tree, and a directory inside the
repository is refused), keeping one `*bgraph.Index` open for the session so the scan cache, racy-safe working-tree
analysis memo and dynamic-layer interpreter probes stay warm (or proxying to a shared cross-OS `bgraph serve` background
daemon when `--remote` is passed, with automatic `--local-fallback` when the daemon is not running). Durable cache
warnings (`ix.Warnings()`) are surfaced in `notes` across tool responses. The server instructions tell the agent to call
`impact_preview` before editing manifests, configs or shared modules, to call `test_commands` after editing code and run
what it returns, to treat `scope: full` as "run the whole suite", and to read the `widening` section.

| Tool | Arguments | When an agent uses it |
|---|---|---|
| `impact_preview` | `files?`, `status?`, `changes?`, `rev?`, `order?`, `dynamic?`, `full_threshold?`, `no_runner_args?`, `limit?`, `compact?`, `budget_tokens?`, `text_only?` | before editing manifests, configs, lockfiles or shared files: simulate true fail-closed `scope`, `risk` (`UNKNOWN\|HIGH\|MEDIUM\|LOW`), `blast_share`, `widening`, bottleneck `hubs` and preview `commands` without touching disk |
| `test_commands` | `base?`, `head?`, `previously_failed?`, `exclude?`, `order?`, `list_dir?`, `full_threshold?`, `build_dir?`, `build_config?`, `rust_runner?`, `no_runner_args?`, `reuse_passed?`, `limit?`, `dynamic?`, `text_only?` | after a change: the shell lines that run the affected tests (never truncated; `order="fail_fast"` runs previously-failed and 1-hop `RTP_add` tests first) |
| `affected_tests` | `base?`, `head?`, `previously_failed?`, `exclude?`, `order?`, `reuse_passed?`, `limit?`, `dynamic?`, `compact?`, `budget_tokens?`, `text_only?` | the selection itself: tests (with reasons unless `compact=true`), widenings, warnings, narrowed units, `cached_passed` |
| `dependents_of` | `files`, `rev?`, `limit?`, `compact?`, `budget_tokens?`, `text_only?` | before changing a source file: direct file-graph dependents, `risk`, and unresolved imports in scope |
| `explain_selection` | `target`, `base?`, `head?`, `previously_failed?`, `exclude?`, `reuse_passed?`, `limit?`, `dynamic?`, `text_only?` | why a test unit is, or is not, selected, or where a changed file leads |
| `unresolved_imports` | `rev?`, `class?`, `path_prefix?`, `limit?`, `text_only?` | inspect unresolved or dynamic imports, widening scopes, `by_class` counts and ready-to-paste `bgraph.toml` `[[rule]]` / `[[config]]` / `[[dynamic]]` suggestions |
| `repo_status` | `eco?`, `text_only?` | check repository health: `HEAD`, `default_base`, `bgraph.toml` validity, graph stats, detected ecosystems/runners, cache warnings and dynamic record stores |

**Token-saving `compact`, `text_only` and `budget_tokens` modes.** On large repositories or high-fan-out files, per-item
`reasons`, `files` and `chain` arrays dominate `affected_tests`, `dependents_of` and `impact_preview` payloads. Passing
`"compact": true` sets those verbose arrays to null in JSON (`runner_paths` and `test_modules`, which a runner needs, are
kept) and condenses preview lists in `Text()`; passing `"text_only": true` (or `bgraph mcp --text-only`) omits duplicate
`structuredContent` JSON on the MCP wire (saving another 40–65% of wire tokens); and passing `"budget_tokens": N` applies
max-min fair `waterFill` truncation across queried files or projects so small buckets are never starved while every
fail-closed section (`scope`, `risk`, `widening`, `warnings`, `unresolved`, `test_commands`, `truncated` and `*_total`
counts) stays 100% intact. `--ops-log FILE` appends per-call JSONL latency and token telemetry. When an agent needs the
exact dependency chain for a specific test or file, it can follow up with `explain_selection`.

### Bare agent (without bgraph) vs. bgraph MCP

Compared directly to a bare coding agent without bgraph — which must either run the full test suite after every edit or
guess which tests to run with `grep` — bgraph trades milliseconds and a small prompt-cached schema for `5x–30x+` faster
edit-test loops with zero silent misses:

| Mode | Selection overhead per edit | Session prompt cost | Tests executed | Silent miss risk | Pre-edit blast radius |
|---|---|---|---|---|---|
| **Bare — run full suite** | `0 ms` | `0` tok | `100%` every edit (`30 s – 10+ min`; `2,000–20,000+` stdout tok) | `0%` | None |
| **Bare — guess via `grep`** | `2–5` LLM turns (`10–30 s`, `~3k–15k` tok) | `0` tok | Unpredictable subset | **High** (general code-graph tools missed `14%–44%` of real tasks; `grep` misses manifests, lockfiles, barrels, configs & `.proto` consumers) | Manual grepping |
| **`bgraph mcp --text-only`** | **`8–25 ms`** (1.5k–4k files) · **`98–289 ms`** (12.4k files) · **`~35–106` tok** (`test_commands`) | **`~3,543` tok** once (prompt-cached) | **`3%–13%`** median (`-50%` to `-95%` on barrels, Go symbols, Gradle catalogs, lockfiles & `.proto`; `0%` on `--skip-noop` / `--reuse-passed`) | **`0` real violations** (fails closed to `scope: full` when unsure) | **`impact_preview`** (`~10–100 ms`, `~232–335` tok) |
| **`bgraph` CLI-only (no MCP)** | CLI startup + selection (`~30–150 ms`) | **`~192` tok** (`CLAUDE.md`/`AGENTS.md` block only) | Same exact selection as MCP | Same `0`-miss fail-closed guarantee | `bgraph impact` CLI |

On `bgraph`'s own 62-package repository (12-core Linux desktop), a bare `go test -count=1 ./...` takes **`~88 s`** (`~984`
tokens of quiet Go summary output), whereas `bgraph mcp` (`8 ms`, `~106` tok) + running 1–4 affected packages finishes in
**`0.19–0.53 s`** (**`~167x–465x` faster**, **`6x–8x` fewer per-edit tokens**).

### MCP overhead vs. efficiency

MCP servers carry a fixed system-prompt cost (tool schemas + server instructions) plus a per-call response cost. bgraph
keeps both small so the server pays for itself on the first few edit-and-test loops:

| Dimension | Measured cost (`bgraph mcp --text-only`) | Benefit / tradeoff |
|---|---|---|
| **Session schema (`tools/list`, 7 tools)** | `13,050 B` (`~3,262` tok) | Fixed once per session (prompt-cached after turn 1); capped at `<= 8` tools with zero `outputSchema` bloat under `--text-only` |
| **Server `instructions`** | `1,124 B` (`~281` tok) | Fixed once per session (prompt-cached) |
| **Instruction-file block (`CLAUDE.md` / `AGENTS.md`)** | `766 B` (`~192` tok) | Optional; CLI-only mode (`bgraph agent install` without `--mcp`) pays **only** these `~192` tok (`0` MCP schema tokens) |
| **Per-call `test_commands`** | `138–424 B` (`~35–106` tok) | Main post-edit call (`-99.5%` wire tokens vs verbose output); avoids `2,000–20,000+` tokens of full-suite test-runner stdout per edit |
| **Per-call `impact_preview` / `dependents_of`** | `911–1,339 B` (`~228–335` tok) | With `compact + text_only + budget_tokens=400`; lets the agent see risk & hubs *before* touching shared files |
| **Per-call `affected_tests` (40-pkg diff)** | `6,805 B` (`~1,702` tok) | `-84.5%` wire tokens vs full JSON (`compact + text_only + budget_tokens=400`) while keeping every fail-closed count and widening |
| **Warm per-call latency** | `8–25 ms` (1.5k–4k files) · `45–95 ms` (2.2k polyglot) · `98–289 ms` (12.4k files) | Replaces `87%–97%` of a full test suite (turning `30 s – 10 min` runs into seconds) with `0` missed required tests |

**When to choose MCP, CLI-only, or bare:**

- **Use `bgraph mcp --text-only`** for multi-package repos and monorepos (suites `> 15–30 s`): the one-time `~3.5k`-token
  cached prompt cost breaks even within **1–4 edits** (1–2 edits on verbose `pytest`/`vitest`/`jest` output), cuts
  edit-test loops by **`80%–95%+`**, and prevents silent test misses before CI.
- **Use CLI-only (`bgraph agent install`, no `--mcp`)** for short-lived subagents or ultra-tight prompt budgets: total
  prompt overhead is just `~192` tokens, with the exact same selection semantics via `bgraph command` and `bgraph impact`.
- **Skip bgraph (run bare)** on tiny single-package repos whose full test suite already finishes in `< 2–3 s`.

## Go API

Everything above is a library, for tools that drive agents themselves (an orchestrator, an IDE, a review bot). Two
packages, so a host that runs its own MCP server does not depend on the MCP SDK:

- [`github.com/qxbao/bgraph/agent`](https://pkg.go.dev/github.com/qxbao/bgraph/agent), no MCP dependency:
  - `NewTools(ix)` returns the tools as typed calls (`ImpactPreview`, `Affected`, `TestCommands`, `Dependents`, `Explain`,
    `Unresolved`, `RepoStatus`). Each result has a `Text()` summary for the agent.
  - `Specs()` returns each tool's name, description and JSON schemas. `Tools.Call(ctx, name, args)` decodes JSON
    arguments and dispatches, so any MCP server can serve the same tools.
  - `Instructions`, `Block()` and `Skill()` are the guidance texts. `UpsertBlock` and `RemoveBlock` manage the marked
    block in any file.
  - `Install` and `Uninstall` do what `bgraph agent` does.
  - `IsFullSuiteCommand` and `Hook` are the hook logic, for a host with its own hook pipeline.
- [`github.com/qxbao/bgraph/mcpserver`](https://pkg.go.dev/github.com/qxbao/bgraph/mcpserver), with the
  [official Go SDK](https://github.com/modelcontextprotocol/go-sdk): `New` / `Run` (what `bgraph mcp` runs) and
  `AddTools(srv, tools)`, which adds the tools to a server of your own.

```go
ix, err := bgraph.Open(ctx, repoDir, bgraph.Options{})
if err != nil {
	return err
}
defer ix.Close()

tools := agent.NewTools(ix)
specs, _ := agent.Specs() // register these on your server...
res, err := tools.Call(ctx, agent.ToolTestCommands, json.RawMessage(`{}`)) // ...and dispatch calls here
// res.Structured is an agent.TestCommandsOutput, res.Text its summary.
```

A host that runs tests itself should take the plan from `TestCommands` (or `bgraph.Commands`) and treat
`Scope == bgraph.TierFull` as "run the whole suite": a full plan has no command.
