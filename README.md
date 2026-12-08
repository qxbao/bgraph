<p align="center">
  <img src="docs/assets/banner.svg" alt="bgraph: one changed file glows amber, and a teal path through the dependency graph lights up the few tests that depend on it" width="900">
</p>

<h3 align="center">Your agent writes the code in minutes. Don't wait an hour for the tests.</h3>

<p align="center">
  <b>bgraph</b> runs only the tests a change can affect, across twelve language ecosystems,<br>
  and never silently skips one.
</p>

<p align="center">
  <a href="https://github.com/qxbao/bgraph/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/qxbao/bgraph/ci.yml?branch=main&style=flat&labelColor=0F172A&color=14B8A6&logo=githubactions&logoColor=white&label=CI" alt="CI"></a>
  <a href="https://github.com/qxbao/bgraph/releases/latest"><img src="https://img.shields.io/github/v/release/qxbao/bgraph?style=flat&labelColor=0F172A&color=14B8A6&label=release" alt="Latest release"></a>
  <a href="https://github.com/qxbao/bgraph/releases"><img src="https://img.shields.io/github/downloads/qxbao/bgraph/total?style=flat&labelColor=0F172A&color=14B8A6" alt="Downloads"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/qxbao/bgraph?style=flat&labelColor=0F172A&color=14B8A6&logo=go&logoColor=white&label=built%20with%20Go" alt="Built with Go"></a>
  <a href="https://pkg.go.dev/github.com/qxbao/bgraph"><img src="https://img.shields.io/badge/API%20docs-pkg.go.dev-14B8A6?style=flat&labelColor=0F172A" alt="API docs on pkg.go.dev"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-F59E0B?style=flat&labelColor=0F172A" alt="License: Apache-2.0"></a>
  <br>
  <a href="#supported-ecosystems"><img src="https://img.shields.io/badge/ecosystems-Node%20%C2%B7%20Python%20%C2%B7%20Rust%20%C2%B7%20JVM%20%C2%B7%20.NET%20%C2%B7%20Go%20%C2%B7%20Ruby%20%C2%B7%20PHP%20%C2%B7%20Swift%20%C2%B7%20C%2FC%2B%2B%20%C2%B7%20Dart%20%C2%B7%20Elixir%20%C2%B7%20Zig-white?style=flat&labelColor=0F172A" alt="Node, Python, Rust, JVM, .NET, Go, Ruby, PHP, Swift, C/C++, Dart, Elixir, Zig"></a>
  <a href="#built-for-coding-agents"><img src="https://img.shields.io/badge/MCP-server%20included-white?style=flat&labelColor=0F172A" alt="MCP server included"></a>
  <a href="#github-action"><img src="https://img.shields.io/badge/GitHub%20Action-qxbao%2Fbgraph%40v0-white?style=flat&labelColor=0F172A&logo=githubactions&logoColor=white" alt="GitHub Action: qxbao/bgraph@v0"></a>
  <img src="https://img.shields.io/badge/tested%20on-Linux%20%C2%B7%20macOS%20%C2%B7%20Windows-white?style=flat&labelColor=0F172A" alt="Tested on Linux, macOS and Windows">
</p>

---

## Why bgraph

Coding agents changed where the time goes. Writing a patch takes minutes; proving it did not break anything still means
running the whole suite, on every iteration and on every pull request. The test run has become the slowest step of the
loop.

Running fewer tests is easy. Running fewer tests **safely** is the hard part: one skipped test that should have failed
is a regression shipped to production. bgraph is built around that constraint:

- **It selects precisely.** A file-level dependency graph of the old and the new tree, walked backwards from the changed
  files, picks the test files, packages or modules that can be affected, nothing more.
- **It never guesses.** When it cannot be sure (a computed import, a build file it cannot evaluate, a CI definition, a
  lockfile bump), it widens the selection to the project or the full suite and **says why**, with a machine-readable
  reason and a suggested fix.
- **It is fast and local.** Pure Go, a single binary, no package manager, build tool or test runner is ever run to
  decide. A warm selection takes milliseconds to about a second.

<table>
  <tr>
    <td align="center" width="25%"><h3>2,137</h3>real bug-fix tasks replayed<br>across eleven ecosystems</td>
    <td align="center" width="25%"><h3>0</h3>missed failing tests<br>in 647 mutation kills</td>
    <td align="center" width="25%"><h3>3–13%</h3>of the suite selected on<br>well-structured repositories</td>
    <td align="center" width="25%"><h3>&lt; 1 s</h3>typical selection time,<br>index cached between runs</td>
  </tr>
</table>

<sub>Numbers from the project's own evaluation: FAIL_TO_PASS tasks from public benchmarks, mutation testing on 31 open-source
repositories, median selection on dayjs, hono and the Go holdout set. Method and every result:
<a href="docs/evaluation.md">docs/evaluation.md</a>.</sub>

## See it in action

A one-line fix in [prometheus/common](https://github.com/prometheus/common) (`version/info.go`), 10 test packages:

```console
$ bgraph affected --base f072bc2~1 --head f072bc2
scope: graph
changed files: 1

selected tests: 1
  go:version  (go)  <go:version> --implicit-> <golib:version> ; <golib:version> --implicit-> version/info.go ; version/info.go (changed)
```

One package out of ten, with the exact dependency chain that justifies it. A dependency bump in the same repository is a
different story, and bgraph says so instead of guessing:

```console
$ bgraph affected --base 6bd4fee~1 --head 6bd4fee
scope: module
changed files: 2

widenings:
  - manifest_changed  go.mod  scope=module .
      directives changed: require
  - lock_changed  go.sum  scope=module .
      go.sum at level L0 (checksums not compared)

selected tests: 10
```

Turn a selection into commands your runner understands:

```console
$ bgraph command --base origin/main
# scope: graph
(cd packages/core && npx vitest run src/a.test.ts src/b.test.ts)
```

## Benchmarks

Before writing bgraph, we measured whether a general code-graph tool could do the job. Each tool indexed the old and the
new tree of 58 real bug-fix tasks, and a test counted as selected when the tool's graph connected it to a changed file.
The oracle is the set of tests the upstream fix actually turned from failing to passing.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/bench-misses-dark.svg">
    <img src="docs/assets/bench-misses-light.svg" alt="Tasks where a required test was missed: bgraph 0 of 58, codegraph 8 of 58, graphify 16 of 43, GitNexus 19 of 43" width="760">
  </picture>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/bench-index-dark.svg">
    <img src="docs/assets/bench-index-light.svg" alt="Median time to index the old and new tree: bgraph under 1 s, codegraph 10 s, graphify 16 s, GitNexus 166 s" width="760">
  </picture>
</p>

|  | **bgraph** | codegraph 1.6.2 | graphify 0.8.47 | GitNexus 1.6.12 |
|---|:---:|:---:|:---:|:---:|
| Tasks with a missed required test | **0 / 58** | 8 / 58 | 16 / 43 | 19 / 43 |
| Trap fixtures with a missed test (code changes, 6 languages) | **0 / 30** | 5 / 30 | 9 / 30 | 6 / 30 |
| Median index time, old + new tree | **< 1 s** | 10 s | 16 s | 166 s |
| Says when it is unsure | ✅ widening with a reason | – | – | – |
| Emits ready-to-run test commands | ✅ | – | – | – |
| Understands manifests, runner configs and lockfiles | ✅ | – | – | – |

These are general-purpose code-graph tools, not test selectors, measured with test-selection criteria. Full method, scope
and per-task causes: [docs/benchmarks.md](docs/benchmarks.md).

## Supported ecosystems

| | Ecosystem | Unit of selection | Runners and build tools |
|:---:|---|---|---|
| <img src="https://cdn.simpleicons.org/typescript" width="20" alt=""> | [**Node** (JS / TS, CJS / ESM)](docs/ecosystems/node.md) | test file | Vitest, Jest, Playwright, Bun (`bun test`), Mocha, AVA, `node --test` (multi-runner packages supported) |
| <img src="https://cdn.simpleicons.org/python" width="20" alt=""> | [**Python**](docs/ecosystems/python.md) | test file | pytest, stdlib `unittest`, Django's test runner (`uv run` / `poetry run` launchers) |
| <img src="https://cdn.simpleicons.org/rust/DEA584" width="20" alt=""> | [**Rust**](docs/ecosystems/rust.md) | Cargo target | `cargo test`, `cargo nextest`, workspaces |
| <img src="https://cdn.simpleicons.org/openjdk/ED8B00" width="20" alt=""> | [**JVM** (Java / Kotlin / Scala / Groovy)](docs/ecosystems/jvm.md) | Maven module, Gradle project, sbt subproject, Mill module | Maven, Gradle (incl. version catalog alias diffing), sbt, Mill (wrappers detected) |
| <img src="https://cdn.simpleicons.org/dotnet" width="20" alt=""> | [**.NET** (C# / F# / VB)](docs/ecosystems/dotnet.md) | MSBuild project | `dotnet test` (VSTest, Microsoft.Testing.Platform) |
| <img src="https://cdn.simpleicons.org/go" width="20" alt=""> | [**Go**](docs/ecosystems/go.md) | package | `go test`, modules, `go.work`, vendoring, fail-closed AST symbol narrowing |
| <img src="https://cdn.simpleicons.org/php" width="20" alt=""> | [**PHP**](docs/ecosystems/php.md) | Composer project | PHPUnit, Pest |
| <img src="https://cdn.simpleicons.org/ruby" width="20" alt=""> | [**Ruby**](docs/ecosystems/ruby.md) | test file | RSpec, Minitest, Test::Unit, Rails test, Cucumber, Bundler |
| <img src="https://cdn.simpleicons.org/swift" width="20" alt=""> | [**Swift**](docs/ecosystems/swift.md) | SwiftPM test target or package | `swift test`, XCTest, Swift Testing |
| <img src="https://cdn.simpleicons.org/cplusplus" width="20" alt=""> | [**C / C++**](docs/ecosystems/cpp.md) | registered test or build project | CMake/CTest and Meson |
| <img src="https://cdn.simpleicons.org/dart" width="20" alt=""> | [**Dart / Flutter**](docs/ecosystems/dart.md) | test file | `dart test`, `flutter test`, pub workspaces, melos, Flutter host-app inputs |
| <img src="https://cdn.simpleicons.org/elixir" width="20" alt=""> | [**Elixir**](docs/ecosystems/elixir.md) | test file | `mix test` (ExUnit), Mix umbrellas, path dependencies |
| <img src="https://cdn.simpleicons.org/zig/F7A41D" width="20" alt=""> | [**Zig**](docs/ecosystems/zig.md) | test root or project | `zig test`, `zig build test`, `build.zig`, `build.zig.zon` |

Polyglot repositories work out of the box: every ecosystem selects independently while cross-language contract specs
(`.proto`, OpenAPI/Swagger, GraphQL `.graphql`/`.gql`, and SQL migrations/schemas) automatically link changed contract
symbols to generated stubs and consumer tests across languages.

## Features

| Feature | What it does |
|---|---|
| 🛡️ **Fail-closed by design** | Every uncertainty becomes a widening with a reason code (`dynamic_import`, `manifest_changed`, `lock_changed`, `schema_contract_widened`, ...) and a suggested `bgraph.toml` entry. [Architecture](docs/architecture.md) |
| 🎯 **Fine-grained static precision** | JS/TS pure re-export barrel narrowing, Go fail-closed AST diff-hunk-to-symbol narrowing, Gradle `libs.versions.toml` alias diffing, cross-language `.proto`/OpenAPI/GraphQL/SQL contract bridging, and opt-in comment/formatting no-op filtering (`--skip-noop`). [Configuration](docs/configuration.md#precision) |
| 🔒 **Lockfile-aware (L1 & L2)** | `pnpm-lock.yaml` (incl. `pnpm-workspace.yaml` catalogs), `package-lock.json`, `yarn.lock`, `bun.lock`, `Cargo.lock`, `uv.lock`, `poetry.lock`, `Gemfile.lock`, NuGet `packages.lock.json`, and `mix.lock` are compared by resolved dependency closure (with guarded import-level L2 for npm, pnpm, Bun, and pure-wheel `uv.lock`); `go.sum` additions select nothing. [Lockfiles](docs/lockfiles.md) |
| ▶️ **Ready-to-run & CI-sharded commands** | `bgraph command` emits runner commands across all 13 ecosystems (applying `[runner_args]`, `[runner_env]` and `[runner_launcher]`), with decoupled fail-fast ordering (`--order fail-fast`), narrowed coverage-gate stripping (`--strip-coverage`), and timing-aware LPT CI sharding (`--shard I/N`, `--matrix-json`). [CLI](docs/cli.md#command) |
| 🔍 **Explainable & zero-mutation simulation** | `bgraph impact` simulates pre-edit blast radius and bottleneck hubs without touching disk; `bgraph explain`, `bgraph dependents`, `bgraph unresolved`, `bgraph doctor` and zero-placeholder `bgraph init` inspect and configure any repository. [CLI](docs/cli.md) |
| ⚡ **Dynamic layer (10 ecosystems) & uRTS** | Optional per-test records narrow selections for Python, Node, JVM, .NET, Ruby, PHP, Go, Rust, Dart/Flutter and Elixir (with `--resume`, `--shard I/N`, `dynamic merge`, portable JVM/.NET fingerprints, and `uRTS` parameter-level config slicing), alongside opt-in verifying-trace result caching (`--reuse-passed`). [Dynamic layer](docs/dynamic-layer.md) |
| 🧪 **3-state shadow audit & graduation gates** | Keep running the full suite while `bgraph audit` checks JUnit XML, VSTest `.trx`, Jest/Vitest JSON, Playwright JSON and `go test -json` across all 13 ecosystems, separating `clean`, `missed_regression` and `missed_flaky` (Git-Tree-SHA invariant) with `--summary --markdown` and `--gate`. [CLI](docs/cli.md#audit) |
| 🤖 **Agent-first MCP v3 & warm daemon** | `bgraph agent install` configures Claude Code, Codex, Cursor and VS Code; `bgraph mcp` (and optional `bgraph serve` / `bgraph mcp --remote`) serves 7 tools (`impact_preview`, `test_commands`, `affected_tests`, `dependents_of`, `explain_selection`, `unresolved_imports`, `repo_status`) with `compact`, `text_only` and fair `budget_tokens` water-filling. [Coding agents](docs/agents.md) |
| 🧩 **Go library** | Embed the selector, impact simulator and agent tools in your own tooling with `bgraph.Open`, `Index.Select` and `Index.ImpactPreview`. |

## Install

Linux and macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/qxbao/bgraph/main/scripts/install.sh | sh
```

Windows (PowerShell):

```powershell
irm https://raw.githubusercontent.com/qxbao/bgraph/main/scripts/install.ps1 | iex
```

The script picks the build for your OS and CPU, checks it against the release's `checksums.txt` (SHA-256), installs it
(`~/.local/bin`, or `%LOCALAPPDATA%\Programs\bgraph` on Windows) and adds that directory to your `PATH`. Set
`BGRAPH_VERSION` for a specific release, `BGRAPH_INSTALL_DIR` for another directory, `BGRAPH_NO_MODIFY_PATH=1` to leave
`PATH` alone. The archives are also on the [releases page](https://github.com/qxbao/bgraph/releases/latest).

`bgraph update` replaces the binary with the latest release (`--check` only reports, `--version` picks one).

**From source** (Go 1.25.1 or later):

```sh
go install github.com/qxbao/bgraph/cmd/bgraph@latest
```

**In GitHub Actions:** `uses: qxbao/bgraph@v0` installs a release and computes the selection; see
[GitHub Action](#github-action).

`bgraph version` prints the installed version.

## Quick start

bgraph needs `git` on `PATH`. In any repository:

```sh
bgraph affected --base origin/main          # tests affected by your working tree
bgraph affected --base A --head B --json    # between two commits, as JSON
bgraph command  --base origin/main          # the commands to run them (--order fail-fast, --shard 1/4, --matrix-json)
bgraph impact   tsconfig.json src/core.ts   # simulate pre-edit blast radius without touching disk
bgraph explain  src/a.test.ts               # why a test was selected
bgraph doctor                               # diagnose repo, bgraph.toml, caches, ecosystems and dynamic layer
bgraph init --write                         # synthesize a validated, zero-placeholder starter bgraph.toml
```

Caches (`scan.sqlite`, `BGS1` binary commit snapshots, dynamic records, audit history) live in your user cache directory
(shared across git worktrees via `git-common-dir`, overridable with `$BGRAPH_CACHE_DIR` or `--state-dir`), never inside
the repository.

## Built for coding agents

Give your agent the same selection it would get in CI, so it runs the right tests after every edit instead of the whole
suite:

```sh
bgraph agent install --skill --hook --mcp    # guidance block, /bgraph-test skill, PostToolUse hook, and MCP config (Claude, Cursor, VS Code, Codex)
claude mcp add bgraph -- bgraph mcp --root . # or register directly with Claude Code
```

The guidance is a few lines between markers, and `bgraph agent uninstall` removes it. Other MCP clients:

```json
{
  "mcpServers": {
    "bgraph": { "command": "bgraph", "args": ["mcp", "--root", "/path/to/repo"] }
  }
}
```

The index stays warm for the whole session (including racy-safe working-tree analysis memoization), so repeated queries
return in **`8–25 ms`** on 1.5k–4k-file repos (`~98–289 ms` on 12k+ files). Compared to a bare agent without bgraph
(which either waits `30 s – 10+ min` per full-suite run or spends 2–5 `grep` turns risking silent misses), `bgraph mcp
--text-only` adds only `~3.5k` prompt-cached tokens once per session and `~35–106` tokens per `test_commands` call —
cutting typical edit-test loops by **`80%–95%+`** (e.g. `~88 s` full suite -> `0.19–0.53 s` on bgraph's own 62 packages)
and paying back its prompt cost in 1–4 edits (or use CLI-only `bgraph agent install` without `--mcp` for just `~192`
tokens total). Multi-process CLI and MCP setups can also share one background warm daemon via `bgraph serve` and
`bgraph mcp --remote`. See [Bare agent vs. bgraph MCP](docs/agents.md#bare-agent-without-bgraph-vs-bgraph-mcp).

## In CI

Adopt it in two steps:

1. **Shadow mode.** Keep the full suite; add `bgraph audit` after it. Every failure the selection would have skipped is
   reported, nothing is ever skipped. See the [GitHub Actions example](docs/ci/shadow-github-actions.yml).
2. **Selection.** Once the shadow runs are clean, run `bgraph command --base origin/${{ github.base_ref }}` and execute
   its output, or use the [GitHub Action](#github-action). A `full` scope tells you to run everything, so the job is never
   less safe than before. See the [selection example](docs/ci/select-github-actions.yml).

Check out with `fetch-depth: 0`: bgraph needs the base commit.

### GitHub Action

`qxbao/bgraph@v0` downloads a release binary for the runner (Linux, macOS or Windows; verified against the release's
`checksums.txt`), adds it to `PATH` and runs the selection:

```yaml
steps:
  - uses: actions/checkout@v7
    with:
      fetch-depth: 0 # required: without the base commit every selection is "full"

  - id: bgraph
    uses: qxbao/bgraph@v0

  - name: Affected tests
    if: steps.bgraph.outputs.full != 'true'
    env:
      SCRIPT: ${{ steps.bgraph.outputs.script }}
    run: bash "$SCRIPT"

  - name: Full suite
    if: steps.bgraph.outputs.full == 'true'
    run: npm test
```

| Input | Default | Meaning |
|---|---|---|
| `version` | `latest` | release to install, e.g. `v0.1.0` |
| `base` | see below | base ref or commit |
| `mode` | `command` | `command` (runner commands), `affected` (selection JSON), `audit` (shadow mode; pass `--results FILE` in `args`) or `record` (dynamic-layer records) |
| `root` | `.` | directory inside the repository |
| `args` | | extra flags for the bgraph command: whitespace and newlines separate them, `'...'` or `"..."` group text with spaces (no escapes inside), backslashes are literal (Windows paths pass unchanged), a line starting with `#` is a comment (e.g. `'--matrix-json --max-shards 8'` or `'--strip-coverage'`) |
| `cache` | `false` | `true` keeps bgraph's scan cache, commit-analysis snapshots and audit history across runs with `actions/cache` (needs a release with `--state-dir`; with an older one the action warns and caches nothing) |
| `records` | | records file: mode `record` writes it, the other modes import it first when it exists |
| `repository` | `qxbao/bgraph` | repository whose release is installed (checksum-verified against that release); change it only to install a fork's build |

The default base is `origin/<base branch>` on `pull_request`, the merge group's base on `merge_group`, and the commit
before the push on `push` (`HEAD~1` when that commit is unknown, e.g. for a new branch).

| Output | Meaning |
|---|---|
| `scope` | `none`, `graph`, `package`, `module` or `full` |
| `full` | `'true'` when the full suite must run |
| `commands` | the runner commands, one shell line each (mode `command`) |
| `script` | path to a bash script that runs them with `set -e` (mode `command`) |
| `json` | path to bgraph's JSON output (plan, selection, audit report or record summary) |
| `clean` | mode `audit`: `'true'` when no failed test lies outside the selection |
| `records` | mode `record`: path to the records file written |
| `matrix` | mode `command` with `--matrix-json`: compact JSON shard matrix (`{"scope":...,"full":...,"shard_count":...,"include":[...]}`) |
| `shard_count` | mode `command` with `--matrix-json`: number of non-empty test shards (`"0"` for scope `none` or `full`) |
| `path` | path to the installed `bgraph` binary (its directory is also added to `PATH`) |

A `full` selection is not an error: the step fails only when bgraph itself fails. Complete CI templates:
[GitHub Actions selection](docs/ci/select-github-actions.yml), [GitHub Actions shadow mode](docs/ci/shadow-github-actions.yml),
[GitHub Actions dynamic records](docs/ci/record-github-actions.yml), [GitLab CI](docs/ci/gitlab-ci.yml),
[Buildkite](docs/ci/buildkite.pipeline.yml) and [CircleCI](docs/ci/circleci-config.yml).

## Documentation

| Page | What it covers |
|---|---|
| [Architecture](docs/architecture.md) | the fail-closed contract, the graph, scope tiers, widening reasons |
| [Configuration](docs/configuration.md) | the `bgraph.toml` reference ([annotated example](docs/bgraph.example.toml)) |
| [CLI](docs/cli.md) | commands, flags, JSON output, exit codes, shadow audits, MCP |
| [Coding agents](docs/agents.md) | agent guidance, MCP tools, hook, Go API for agent hosts |
| [Ecosystems](docs/README.md#ecosystems) | per-language rules, units and runner commands |
| [Lockfiles](docs/lockfiles.md) | levels L0, L1 and L2 |
| [Dynamic layer](docs/dynamic-layer.md) | record-based narrowing |
| [Evaluation](docs/evaluation.md) | how soundness is tested, and the results per ecosystem |
| [Benchmarks](docs/benchmarks.md) | the comparison with general code-graph tools |
| [Roadmap](docs/roadmap.md) | ecosystems and integrations that may come next |

## License

Apache License 2.0. See [LICENSE](LICENSE) and [THIRD_PARTY_LICENSES](THIRD_PARTY_LICENSES).
