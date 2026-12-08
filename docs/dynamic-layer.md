# Dynamic layer

The static layer is sound but widens where it cannot see: name-based `importlib` and `__import__` in Python, computed
`import()` in Node, everything inside a JVM module. The **dynamic layer** narrows such selections with per-test records of
what each test actually loaded or read. It is **off by default**, enabled per ecosystem, and this page is its contract:
what it may remove, when it refuses, what a record is, and what each collector observes.

| Ecosystem | What is narrowed | Collector | Status |
|---|---|---|---|
| Python | widened test files | audit hook in a pytest plugin, one process per test file | implemented |
| Node | widened test files | `--require` preload in every process and thread of the runner, one runner invocation per test file | implemented |
| JVM | test classes inside a selected Maven module / Gradle project | Java agent, one fresh test JVM per class | implemented |
| .NET | test classes inside a selected test project (VSTest or Microsoft.Testing.Platform) | code coverage (Microsoft.CodeCoverage), one fresh test host per class | implemented ([9.11](#911-net)) |
| Ruby | selected test files (precise ones too), per changed method | Ruby's `Coverage` in methods mode, preloaded through `RUBYOPT` in every Ruby process of one test file | implemented ([10](#10-ruby-per-method-narrowing)) |
| PHP | test files inside a selected Composer / PHPUnit project, per changed file or changed function | Xdebug line coverage, a `file://` stream wrapper proxy and a function monitor, prepended through `PHP_INI_SCAN_DIR` in every PHP process of one test file | implemented ([11](#11-php-per-test-file-narrowing)) |
| Go | top-level test functions inside a selected package, per changed function | Go coverage (`-cover`, atomic counters) of the repository's packages, one fresh process per test function, process starts counted | implemented ([12](#12-go-per-test-function-narrowing)) |
| Rust | test functions inside a selected Cargo target (`lib`, `bin`, `test`), per changed function | LLVM source-based coverage (`-C instrument-coverage`, `llvm-profdata`, `llvm-cov`), one fresh process per test function | implemented ([13](#13-rust-per-test-function-narrowing)) |
| Dart / Flutter | selected test files (widened and precise), per changed file or function/method body | Dart VM coverage (`dart test --coverage`, VM JSON) and Flutter LCOV (`flutter test --coverage`), one isolated process tree per test file, static runtime-I/O audit, and `dart analyze` head compile validation | implemented ([14](#14-dart-and-flutter-per-test-file-narrowing)) |
| Elixir | selected test files (widened and precise), per changed file or `def`/`defp` body | Erlang/OTP `:cover`, `:code.all_loaded/0` and `:erlang.trace/3` port tracing, one isolated `mix run` process tree per test file, static runtime-I/O audit, and batched `Code.string_to_quoted/2` AST verification | implemented ([15](#15-elixir-per-test-file-narrowing)) |

Section numbers are stable: code comments refer to them.

## Contents

- [Goal and non-goal](#goal-and-non-goal)
- [1. Which units can be narrowed](#1-which-units-can-be-narrowed)
- [2. When narrowing is allowed](#2-when-narrowing-is-allowed)
- [3. Records](#3-records)
- [4. Python collector](#4-python-collector)
- [5. Environment fingerprint](#5-environment-fingerprint)
  - [5.1 Runner arguments](#51-runner-arguments)
- [6. Output and tooling](#6-output-and-tooling)
- [7. Evaluation](#7-evaluation)
- [8. Node](#8-node)
- [9. JVM and .NET: per-test-class narrowing](#9-jvm-and-net-per-test-class-narrowing)
  - [9.11 .NET](#911-net)
- [10. Ruby: per-method narrowing](#10-ruby-per-method-narrowing)
- [11. PHP: per-test-file narrowing](#11-php-per-test-file-narrowing)
- [12. Go: per-test-function narrowing](#12-go-per-test-function-narrowing)
- [13. Rust: per-test-function narrowing](#13-rust-per-test-function-narrowing)
- [14. Dart and Flutter: per-test-file narrowing](#14-dart-and-flutter-per-test-file-narrowing)
- [15. Elixir: per-test-file narrowing](#15-elixir-per-test-file-narrowing)

## Goal and non-goal

The dynamic layer **only removes units that the static layer selected because of a widening**. It is never a safety
net: a unit the static graph reaches through ordinary edges is never removed.

```text
Selected = S_precise ∪ { t ∈ S_widened \ S_precise : not (record(t) usable AND Dep(t) ∩ Changed = ∅) }
```

(The JVM and .NET class layers, the Ruby method layer, the PHP test-file layer, the Go and Rust test-function layers,
the Dart/Flutter test-file layer and the Elixir test-file layer are the exceptions: they narrow precise units, see
[9.1](#91-what-is-narrowed), [10.1](#101-what-is-narrowed), [11.1](#111-what-is-narrowed), [12.1](#121-what-is-narrowed),
[13.1](#131-what-is-narrowed), [14.1](#141-what-is-narrowed) and [15.1](#151-what-is-narrowed).)

Enabling it:

```toml
[dynamic_layer]
ecosystems = ["python"]          # "python", "node", "jvm", "dotnet", "ruby", "php", "go", "rust", "dart", "elixir"
```

`--dynamic` turns the layer on for every supported ecosystem for one run; `--dynamic=false` turns it off even when
`bgraph.toml` enables it. Library callers use `Change.Dynamic` (`DynamicOn` / `DynamicOff` / default) and
`Options.Python`, `Options.Node`, `Options.Ruby`, `Options.PHP`, `Options.Go`, `Options.Cargo`, `Options.Dart`, `Options.Flutter`, `Options.Elixir`, `Options.TrustNativeEnv`. See [Configuration](configuration.md#dynamic_layer).

The layer has passed mutation and replay checks (see [7](#7-evaluation) and [Evaluation](evaluation.md#dynamic-layer))
but not a release gate: enable it per ecosystem after evaluating it on your repository, for example with
[shadow audits](cli.md#audit).

## 1. Which units can be narrowed

The selector classifies every chosen unit:

- **precise**: reached by the backward walk from the changed files only (ordinary and pattern edges), or chosen by a
  `[[rule]]` target, `previously_failed`, or as a new test file (`always_run`);
- **widened**: chosen only because of (a) an unresolved-import seed (dynamic, unknown or uncertain-scan import whose
  scope contains a changed file), (b) a module or package scope widening, or (c) a whole-project unit.

A unit is precise if any of its files is reached from a changed-file seed. Selected tests carry `widened: true` in JSON.
A `full` selection is never narrowed.

## 2. When narrowing is allowed

Narrowing is skipped for the whole selection (with a `dynamic_skipped` warning giving the reason) unless **every**
changed file is:

- status `M` (exists at base and head; no addition, deletion, rename, mode-only or type change, no submodule);
- a source file of the narrowed ecosystem, by its analysis role (source or test). Python: `.py` (`conftest.py`
  included); not `.pyi`, `.pyx`, `.pxd`, `.so` / `.pyd`, data files;
- not a manifest, lockfile, build script, runner configuration or toolchain pin (any other role, any global-table file,
  any file a `[[config]]` or `[[dynamic]]` declaration names);
- not a symbolic link, not seen through one (a path under a directory link), and not the target of a link that is
  part of the change: a recorder may have logged the link path instead of the target's, so link changes are never
  narrowed (the JVM class layer applies the same guard);

and no widening of the selection comes from the global table or has tier `full`.

**Documentation files.** A changed file may also be a documentation or harmless file (`*.md`, `*.rst`, `*.adoc`,
`LICENSE`-style files...) when it has status `M` with an unchanged regular-file mode, no graph edge points to it, no
ecosystem gives it a role in either tree or claims it, it is not in the global table, and no `[[config]]`, `[[dynamic]]`
or `[[rule]]` names it. It stays a changed file for the per-unit check: a unit whose record lists it is kept. Residual
risk, accepted: a test that sees the file only through native code, a subprocess (already incomplete) or `os.stat`
alone is not observed. Documentation files that are themselves test items (`--doctest-glob`) belong to a directory unit,
which is precise and never removed.

**Declarative configuration files (`uRTS` parameter-level slicing).** A modified regular declarative configuration file
(`.json`, `.yaml` / `.yml`, `.toml`, `.ini`, `.properties`, `.env`) that is not in the global table, not claimed as a
manifest/lockfile/runner config, and not named by a `[[config]]`, `[[dynamic]]` or `[[rule]]` entry may also proceed to
per-unit narrowing when both its base and head versions parse cleanly into key/value maps with a non-empty parameter diff
`Δ_params`. A unit whose dependency record lists the file is narrowed only when its record carries `env_keys` or
`config_keys` (`"key"` or `"path:key"`), has `wildcard_env == false`, and none of its recorded keys intersects `Δ_params`.
Any parse error, structural ambiguity, `wildcard_env == true` (for example `os.Environ()` or bulk config enumeration), or
record that read the file without parameter-key tracking fails closed and keeps the unit.

Why these guards: the collector only observes reads of files that exist. Additions can shadow modules (negative
dependencies); deletions and configuration changes alter loading itself.

## 3. Records

```go
type Record struct {
    Eco, Unit  string            // unit ID (Python, Node: the test file path)
    Collector  string            // collector name and version, e.g. "python-audit-1"
    Commit     string            // HEAD when recorded (informational)
    Deps       map[string]string // repo-relative file -> git blob OID of the content the test saw
    Env        string            // environment fingerprint (section 5)
    Complete   bool              // false when the collector could not see everything (section 4)
    Incomplete string            // why not complete
    Pass       bool              // the unit's run passed; any other outcome is not usable
    Recorded   time.Time
    EnvKeys    []string          // optional environment keys read during recording (uRTS)
    ConfigKeys []string          // optional declarative config keys read during recording (uRTS)
    WildcardEnv bool             // true when environment/config was bulk-enumerated (uRTS fails closed)
}
```

A record is **usable** for unit `t` at base `B` if and only if: `Complete && Pass`; `Env` equals the current
fingerprint; the collector version is current; and for every `d` in `Deps`, the blob of `d` at `B` equals the recorded
OID (a dependency missing at `B` makes it unusable). The unit's own test file is always in `Deps`. Then `t` is removed if
and only if no changed file is in `Deps`.

**Store.** `<state dir>/dynamic/<eco>.jsonl` (the user cache directory, never inside the repository); the latest record
per (unit, environment) wins; rewritten atomically; a corrupt store is ignored with a warning, never an error.
`bgraph record --out FILE` and `bgraph dynamic import FILE` move records between machines: CI records the main branch,
developers import. Records are content-keyed, so they stay valid across commits until a dependency changes; in practice
they must be refreshed on the base branch to stay useful.

**Recording in CI.** [`ci/record-github-actions.yml`](ci/record-github-actions.yml) is a ready-to-adapt GitHub Actions
workflow: a nightly job on the default branch runs the `qxbao/bgraph` action with `mode: record` and saves the records
file in the Actions cache (one entry per run); the pull-request job restores the newest entry, runs the full suite as
usual and audits it twice (`--dynamic=false` and `--dynamic`, the action importing the records first), keeping both
shadow logs. `bgraph audit --summary --log FILE` compares them: misses (a test the records removed that failed) and the
share of the suite each selection would run. Both jobs must set up the same toolchain, since records are tied to the
environment fingerprint (section 5); keep the records file outside the working tree, where it would count as a change.

## 4. Python collector

`bgraph record` runs each Python test unit (test file) **in its own process**. Per-file isolation is what makes
`complete` possible: in one process, module caching and test order hide dependencies.

- **Command**: `python -m pytest -p bgraph_collect -p no:cacheprovider -q --rootdir R [-c CONFIG] FILE`, from the
  unit's project directory, exactly as the runner adapter pins rootdir and config, with `PYTHONDONTWRITEBYTECODE=1` (no
  cache writes into the checkout). A configuration whose `addopts` needs the cache provider makes the run fail, so its
  records are never used. Django units run their driver through a bootstrap that imports the plugin and runs the driver
  as `__main__`.
- **Plugin** (embedded in the binary, written to a temporary directory put on `PYTHONPATH`): installs
  `sys.addaudithook` as early as possible and records `open` events (any mode), `import` events,
  `os.listdir` / `os.scandir` / `glob.glob` (directory dependencies), `compile` / `exec` with a file name, and
  `sqlite3.connect`. At session end it adds every `sys.modules[*].__file__` and `__spec__.origin`, which covers modules
  imported before the hook (pytest plugins, conftests).
- **Paths**: only paths inside the repository are kept (after `realpath`); outside paths are covered by the fingerprint.
  A `__pycache__/*.pyc` stands for its `.py`. Caches and build metadata (`__pycache__`, `.pytest_cache`, `.hypothesis`,
  `.mypy_cache`, `.ruff_cache`, `.tox`, `.nox`, `.eggs`, `.git`, `*.egg-info`, `*.dist-info`) are dropped; paths that do
  not exist are dropped (additions are refused by [2](#2-when-narrowing-is-allowed)); devices are ignored; any other
  existing untracked file makes the record incomplete ("reads untracked file").
- **Listings**: listings made by the import system or by pytest's collection are not dependencies (they only decide which
  modules and test files exist, which changes only by additions, deletions and renames). Listings by any other code add
  every tracked file under the listed directory, recursively, at record time.
- **Not observed**: files read before the plugin loads, i.e. pytest's own configuration discovery. Their pytest sections
  are in the fingerprint ([5](#5-environment-fingerprint)) and changing those files is refused by
  [2](#2-when-narrowing-is-allowed).
- **Incomplete** when: a subprocess is spawned (`subprocess.Popen`, `os.system`, `os.exec*`, `os.posix_spawn`,
  `os.startfile`); ctypes is used (`ctypes.dlopen`, `ctypes.dlsym*`, `ctypes.call_function`, `ctypes.cdata*`,
  `ctypes.string_at`, `ctypes.wstring_at`, `ctypes.seh_exception`, or ctypes already imported when the plugin loads); a
  native extension module is imported from the repository; a native extension from the environment other than CPython's
  own (unless `trust_native_env`); `sys.settrace` is replaced; the hook saw an exception in itself; pytest-xdist or
  forked workers are active; the run timed out or its output is missing.
- **`trust_native_env = true`**: the native code of the system and the environment is trusted whoever calls it, as
  installed extension modules are; only `ctypes.dlopen` of a library that is a repository file still makes the record
  incomplete. CPython audits only library loads and first symbol lookups, not foreign calls themselves, so who calls a
  foreign function cannot be observed. On Windows, pytest's terminal setup loads `kernel32` through ctypes (colorama), so
  with the strict default no record is ever complete there; enable `trust_native_env` on Windows.
- **Extension modules** are seen through `importlib.machinery.ExtensionFileLoader.create_module` and the final
  `sys.modules` sweep; CPython's own are those under the base installation outside any `site-packages`.
- **Pass** = pytest exit code 0. Exit 5 (no tests) is not usable; failed or errored units get `Pass=false`.
- **Blob OIDs** come from the working tree at `HEAD` (index OIDs for unmodified files). `bgraph record` refuses a dirty
  tree unless `--allow-dirty`; then a modified file is keyed by the blob hash of its bytes on disk, without eol or filter
  conversion: if that differs from what git would store, the record is only stale, never wrong.
- **Options**: `--jobs N`, `--units GLOB`, `--timeout`. The summary reports recorded, complete, incomplete by reason and
  failed units.

## 5. Environment fingerprint

`sha256` of: the fingerprint version; the collector version; OS and architecture; Python `sys.version`,
`sys.implementation` and platform tag; the sorted list of installed distributions (`importlib.metadata`, `name==version`,
names normalized per PEP 503); and, for every pytest configuration file at the base (`pytest.ini`, `.pytest.ini`,
`pytest.toml`, `.pytest.toml`, `tox.ini`, `setup.cfg`, `pyproject.toml`, at any depth outside `node_modules` and
`site-packages`), a digest of the part that configures pytest: the `[tool.pytest]` table of `pyproject.toml` (re-encoded
canonically), `[tool:pytest]` of `setup.cfg`, `[pytest]` of `tox.ini`, the whole file for `pytest.ini` / `pytest.toml`
and whenever the part cannot be extracted.

At selection time bgraph computes the same fingerprint by running the configured interpreter once
(`[dynamic_layer] python`, default `python` on PATH). The probe runs from an empty temporary directory (no repository
module can shadow what it imports), without isolation flags (`PYTHONPATH` and the user site count, as for the tests). It
is cached by executable path and modification time, and dropped when one of the interpreter's `sys.path` directories
changes (an install into the same interpreter during a long-lived MCP session is seen). If the interpreter cannot run,
nothing is narrowed (warning).

Manifests, lockfiles, requirements files and toolchain pins are **not** in the fingerprint: the installed distributions
already describe the environment the tests ran in, and with lockfiles in it every routine lock bump invalidated every
record. A diff that changes a manifest, lockfile or configuration still blocks narrowing through
[2](#2-when-narrowing-is-allowed). `conftest.py` files are dependencies in the records, not part of the fingerprint.
`trust_native_env = true` changes the collector ID (`python-audit-1+trust-native`), so records made under one setting
are not used under the other.

### 5.1 Runner arguments

Every ecosystem's fingerprint also covers the **runner arguments and environment** of the unit
([`[runner_args]`, `[runner_env]`](configuration.md#runner_args-runner_env-and-runner_launcher), `Options.RunnerArgs` / `RunnerEnv`), resolved
per unit by its runner and project (`"<runner>@<project>"` wins over `"<runner>"`). Neutral flags (reporting, scheduling,
timeouts; a table per runner in `runnerargs.go`) are left out; every other argument and every environment entry counts, in
order. With none, the fingerprint is the plain one above, so records made before the feature stay usable.

- **Recording** groups the units of an ecosystem by their runner arguments and records each group with them: Go splits
  them into build flags (`-tags`, `-race`, `-gcflags`…, given to `go list` and `go test -c`) and test-binary flags
  (`-short`, `-benchtime`, given as `-test.<name>`); an argument that is neither, or that filters the test functions
  itself (`-run`, `-skip`), cannot be reproduced and the group is skipped with that reason. JVM and .NET append them to
  the build tool's arguments, Python, Node, Ruby and PHP to the runner's command line. bgraph keeps its own collector options in effect (they come after yours where the runner lets the last one win). A `minitest` unit is loaded by bgraph's own loader, so its arguments can only be Ruby options (`-W0`, `-r<lib>`, `-I<dir>`), not Minitest ones. The environment entries are set
  for the unit processes. The records' environment is the plain fingerprint mixed with the canonical arguments.
- **Selection** mixes each selected unit's current arguments into the fingerprint the same way: a record made with other
  arguments, or without them, is in another environment and is not used (the unit is kept, `dynamic` note "recorded in
  another environment"). `bgraph dynamic status` counts them as such, so a changed setting shows every record as stale
  until the next recording.

## 6. Output and tooling

- `dynamic_skipped` is a selection warning (`warnings`, reason `dynamic_skipped`); its detail names the ecosystem and
  the reason. Unreadable or corrupt record lines are reported the same way.
- A kept widened unit carries `dynamic` (why the layer kept it). Removed units are listed in `narrowed`
  (`unit`, `recorded`, `commit`, `reason`) and are not in `tests`. When every unit is removed the scope becomes `none`.
- `bgraph explain <unit>` shows why a unit was removed or kept (which changed file is in its dependencies, or why the
  record is unusable); `bgraph affected` prints a "narrowed by dynamic records" section; the MCP `explain_selection`
  tool includes it.
- `bgraph audit`: a failure in a narrowed unit is a miss (exit `3`) like any other unselected failure.
- `bgraph record --shard I/N` and `--resume`: split recording deterministically across `N` parallel CI jobs and skip units
  whose existing record is already usable at `HEAD`; `bgraph dynamic merge --out FILE a.jsonl b.jsonl ...` merges shard
  outputs deterministically, keeping the newest valid record per `(eco, unit, env)`.
- `bgraph dynamic status`: records per ecosystem, records usable at `HEAD`, histogram of incomplete reasons.

See [CLI](cli.md#record) for the commands.

## 7. Evaluation

The oracles never come from the collector itself:

- **Hybrid mutation (T2)**: record at a commit R, then for every mutant run the whole suite; violations = units the
  oracle saw fail that are not in the hybrid selection (must be 0). Report the median selected/total units, static
  versus hybrid.
- **Replay**: 150 recent first-parent commits per repository, with records made once at an older commit and, separately,
  fresh at each parent commit; report the widening rate and the median selection on widened commits, static versus
  hybrid. On commits without a widened unit the hybrid selection must equal the static one (asserted). Narrowed commits
  are verified by running the removed units at the commit.
- **Fault injection of the guards**: unit tests and fixtures for each forbidden change kind (addition, deletion, rename,
  `.pyi`, configuration, lockfile, conftest with changed dependencies), stale records (a dependency blob differs at the
  base), environment mismatch, incomplete and failed records: none may narrow.

Results are summarized in [Evaluation](evaluation.md#dynamic-layer).

## 8. Node

Sections 1–3 and 6 apply unchanged (ecosystem `node`, unit ID = the test file path, the unit's project = the directory
the runner adapter runs from). This section gives the Node counterparts of [2](#2-when-narrowing-is-allowed) (source
files), [4](#4-python-collector) (collector), [5](#5-environment-fingerprint) (fingerprint) and [7](#7-evaluation)
(evaluation). The experiments behind each assumption are listed in [8.7](#87-experiments-behind-this-design).

### 8.1 Per-unit isolation (one runner process tree per test file)

A record is the union of what **every process and thread of one runner invocation that runs only that test file**
loaded, read or stat'ed. The union is what makes `complete` possible; attribution inside one process is not:

- Vitest transforms sources in the **main process** (Vite reads every inlined module there and keeps the result in an
  in-memory module graph). Two test files in one invocation share that graph: the second file's imports are cache hits,
  never read again. Workers only receive transformed code.
- Jest keeps a per-invocation haste map and transform results; Mocha, `node:test` without isolation and AVA share
  `require.cache` and ESM module maps between files of one process.

So `bgraph record` starts one invocation per unit (in parallel across units, `--jobs`), from the unit's project directory
exactly as the runner adapter does, with the runner's JS entry point run by the configured `node` (no `npx` or shell in
between):

| Runner | Command (working directory = unit project) | Why these flags |
|---|---|---|
| Vitest | `node <vitest>/vitest.mjs run <file> --coverage.enabled=false --update=none --reporter=dot` (+ `--fsModuleCache=false` / `--experimental.fsModuleCache=false` when the installed version has it) | the project's pool is kept (forks, threads, vmForks, vmThreads are all observed, [8.2](#82-collector)); no coverage (it writes into the checkout and its thresholds fail single files); `--update=none` never writes snapshots; the fs module cache is keyed by file content, but a hit skips files a plugin inlined while transforming |
| Jest | `node <jest>/bin/jest.js --runTestsByPath <file> -i --ci --no-cache --no-watchman --coverage=false` | `-i`: tests in the runner process; `--ci`: no snapshot writes; `--no-cache`: no transform cache (a hit skips files a transformer inlines) and a haste map rebuilt from scratch; `--no-watchman`: no watchman child |
| Mocha | `node <mocha>/bin/mocha.js <file>` | `--parallel` from a config spawns worker children: observed |
| `node:test` | `node --test <file>` | the orchestrator and the per-file child are both observed |
| AVA | `node <ava>/entrypoints/cli.mjs <file>` | worker threads or child processes: observed |
| Playwright, Karma, Vitest browser mode | not recorded (unit skipped, or the browser spawn makes the record incomplete) | tests run in a browser |

Vitest's positional argument is a substring filter: `a.test.ts` also runs `aa.test.ts`. The record is then a superset
(the union of both files), which is sound. Whole-project units are skipped. `Pass` = exit code 0; "no test files found"
exits non-zero and is not usable.

The record command adds only flags that do not change what a test does; it does not turn off Vitest `typecheck`, setup
files or projects. A Vitest typecheck runs `tsc`, which reads every file of the program and is spawned through a shell or
shim (incomplete, [8.3](#83-what-makes-a-record-incomplete)): such units are never narrowed, the sound outcome for type
tests.

### 8.2 Collector

A CommonJS preload (`bgraph_collect.cjs`, embedded, written per record session with a `config.json` next to it giving the
repository root and the unit's log directory) is put on `NODE_OPTIONS=--require=<file>` (appended to the user's
`NODE_OPTIONS`, quoted when the path has spaces). `--require` and not `--import`: Node 22's `node --test` orchestrator
skips `--import` preloads but runs `--require` ones, and a `--require` preload also runs in eval workers. The
configuration is read from the file next to the preload, not from the environment, so threads started with another
`env` still find it.

**Where it runs.** Every Node process inheriting `NODE_OPTIONS` (the runner's main process; Vitest forks, Jest / Mocha /
AVA workers, `node --test` children, children the tests spawn) and every worker thread of those processes (Vitest
`threads` / `vmThreads` workers, test-created workers, also with explicit `execArgv`), plus the ESM loader's hooks thread.
Each process or thread writes its own `<pid>-<threadId>.jsonl` in the unit's log directory, appending synchronously per
event (killed workers lose nothing written so far); the hooks thread writes `<pid>-<threadId>-hooks.jsonl`. The first
line of each file is a start event (pid, parent pid, thread id, argv, parent spawn token).

**What it hooks.** Paths are made absolute, `realpath`ed (pnpm and workspace links resolve to repository files) and kept
only when inside the repository and outside `node_modules`; per path the first event of each kind and caller class is
kept.

- loads: `Module.prototype.load` (every CommonJS module, also `require` of `.json` / `.node`), and an ESM `load` hook
  registered with `module.register` (`file:` URLs of every `import` / `import()`, JSON modules, the entry point). Not
  `module.registerHooks`: in Node 22.17 a synchronous `load` hook routes CommonJS through the ESM translators, whose
  `require` lacks `require.resolve.paths`, and Jest fails to start.
- reads and opens, any mode: `readFile(Sync)`, `open(Sync)`, `createReadStream`, `copyFile(Sync)` / `cp(Sync)`
  (source), `openAsBlob`, `fs/promises` `readFile` / `open` / `copyFile` / `cp`, and writes that open a path
  (`writeFile(Sync)`, `appendFile(Sync)`, `createWriteStream`; an existing untracked file makes the record incomplete,
  an absent one is dropped). Patching the `fs` module object reaches graceful-fs, and `module.syncBuiltinESMExports()`
  reaches `import { readFileSync } from 'node:fs'`.
- directory listings: `readdir(Sync)`, `opendir(Sync)`, `fs/promises` `readdir` / `opendir`, `glob(Sync)`.
- metadata: `stat(Sync)`, `lstat(Sync)`, `fs/promises` `stat` / `lstat` of repository paths.
- native code: `process.dlopen` (every `.node` addon), `node:wasi` instances (their preopened directories).
- processes: `ChildProcess.prototype.spawn` (all asynchronous APIs: `spawn`, `fork`, `exec`, `execFile`, `cluster`)
  and the synchronous `spawnSync` / `execSync` / `execFileSync`. Each spawn gets a token in the child's environment
  (`BGRAPH_COLLECT_PARENT`) and is logged with its executable, arguments and caller frames. Spawned processes get the
  preload added to their `NODE_OPTIONS` when the caller passed an `env` without it. A spawn whose asynchronous `spawn`
  failed (no pid) ran nothing and is ignored.
- threads: `worker_threads.Worker` (subclassed and re-exported); a plain-object `env` option gets the preload added to
  its `NODE_OPTIONS`; each construction is logged with the new thread id.

**Caller classification.** Reads, listings and stats carry the caller's stack frames (file paths only, at most 40). The
first frame that is neither a `node:` internal nor a traversal helper (`graceful-fs`, `fdir`, `tinyglobby`, `fast-glob`,
`glob`, `globby`, `readdirp`, `picomatch`, `micromatch`) decides:

- loads and reads are dependencies, except reads whose frames include `jest-haste-map`: its crawl reads every file of the
  project on a cold cache to extract imports; that index decides which files exist, not what a test runs. A config naming
  `haste.hasteImplModulePath` (content-derived haste names) makes the record incomplete.
- a listing is a dependency (every tracked file under the directory, recursively) only when that frame is a repository
  file outside `node_modules` (test code, sources, helpers). The result of a listing changes only through additions,
  deletions and renames, which [2](#2-when-narrowing-is-allowed) refuses, and reads of the listed files are observed
  separately. So listings by the runner, the resolver, config lookups or any package are not dependencies, nor are
  listings whose frames are all helpers (Vitest's test discovery, `import.meta.glob`). `fs.glob` called by repository
  code adds every file under its `cwd`. (Python differs: listings by any non-import, non-pytest code count, because Python
  has no stat hook.)
- a stat is a dependency (the stat'ed file) only when that frame is a repository file; resolvers and config lookups stat
  candidates for existence.

**Not hooked, and why that is acceptable.** Node's own module loader reads through internal bindings: CommonJS and ESM
loads are seen through the two load hooks instead; `package.json` files read by the loader are manifests (refused by
[2](#2-when-narrowing-is-allowed), fingerprinted by [8.4](#84-source-files-and-environment-fingerprint)).
`process.binding('fs')` used by test code is not observed (not a public API; documented residual).

**Merging** (per unit): every log file of the unit's directory; the root process (the runner) must have a start event
(else the collector did not load: incomplete). Spawn tokens are matched to child start events, worker constructions to
`<pid>-<threadId>` start events. Paths map to repository paths as in [4](#4-python-collector): tracked → dependency with
its blob OID; derived and cache paths dropped (`node_modules/**`, `.git/**`, Vite's `*.timestamp-*.mjs` bundled
configs, Vite and Vitest cache directories); absent → dropped; existing untracked → incomplete.

### 8.3 What makes a record incomplete

A record is incomplete (never used) when:

1. **a spawned process is not observed**: a spawn whose token has no child start event with the spawned pid (a non-Node
   executable, a shell, a `.cmd` / shell shim, a Node child started without the inherited `NODE_OPTIONS`), except the
   runner-internal spawns below. A Node child reached through a shell is not enough (the shell may run anything else).
2. **a worker thread is not observed**: a `Worker` construction without a start event for its thread id (an explicit
   `env` without `NODE_OPTIONS` that the wrapper could not extend, `env: SHARE_ENV` with a stripped variable...).
3. **native code**: a `.node` addon that is a repository file, always; an addon from the environment (`node_modules`,
   global installs) unless `trust_native_env = true` or it is on the toolchain list below; a `node:wasi` instance with
   a preopened directory inside the repository.
4. **the runner configuration has imports bgraph cannot resolve**: Vite ≥ 8 bundles `vite.config.*` /
   `vitest.config.*` (and project configs) natively with rolldown, Vite ≤ 7 with esbuild: their reads are not observed.
   Their static imports are graph edges config → file, and every test of the project has an edge to its config, so a
   change to such a file is reached by precise edges and never narrowed. That argument fails when the config has an
   unresolved import (an alias or computed specifier the scanner cannot resolve but the bundler can): records of that
   project are incomplete. Imports the bundler leaves dynamic run after bundling and are observed by the load hooks.
5. **cached or bundled dependency output is read**: files under Vite's optimized-deps directories
   (`node_modules/.vite/**/deps*`, bundled natively and cached across runs); the optimizer is off by default in Vitest.
6. reads of an existing untracked repository file (build outputs such as `packages/x/dist/**`, new snapshot files).
7. the run timed out or crashed, the collector output is missing or from another collector version, the root process
   logged no start event, `module.register` is missing (Node < 20.6: ESM loads unobservable), or Yarn Plug'n'Play is
   used (modules load from zip archives through a patched `fs`; not supported).

Runner-internal spawns that do not make a record incomplete (matched by the first non-helper frame's package, the
executable and its arguments; each only receives contents or lists files):

| Spawned by | Executable / arguments | Why it is harmless |
|---|---|---|
| `esbuild` | `esbuild --service=<v> --ping` | Vite's transform service: code is passed over stdin; its config bundling is covered by rule 4 |
| `vite` (Windows) | `cmd /d /s /c "net use"` | maps network drives for `realpath` |
| `jest-haste-map` | `watchman ...`, `find ...` (also as an `execSync` command line when it is one plain command: Jest 22 runs `execSync('watchman --version')` even with `--no-watchman`) | file crawl (existence) |

Not incomplete by themselves: `vm` contexts (Jest's sandbox gets its code from observed reads, and the `fs` it sees is
the patched module), observed worker threads and child Node processes, transform caches disabled by the flags of
[8.1](#81-per-unit-isolation-one-runner-process-tree-per-test-file), Node's own `process.report` probe.

**Native toolchain list.** Every Vitest run loads a native addon from `node_modules` (Vite 8: the rolldown binding;
Vite 7: `@rollup/rollup-<platform>`) and Jest 30 loads `@unrs/resolver-binding-<platform>`: with the Python rule as
written no such record would ever be complete. The addons of these packages are accepted without `trust_native_env`:

| Packages | Assumption |
|---|---|
| `@rollup/rollup-*` | rollup's parser: parses the code JS hands it |
| `@rolldown/binding-*`, `rolldown` | Vite 8's bundler: bundles the runner configuration (rule 4) and the dependency optimizer (rule 5); Vite's transforms hand it the code |
| `@oxc-parser/*`, `@oxc-transform/*`, `oxc-parser`, `oxc-transform` | parse or transform the code handed to them |
| `@oxc-resolver/*`, `oxc-resolver`, `@unrs/resolver-binding-*`, `unrs-resolver` | module resolution: existence checks and reads of `package.json` / `tsconfig.json`, which are manifest or config changes that [2](#2-when-narrowing-is-allowed) refuses and [8.4](#84-source-files-and-environment-fingerprint) fingerprints |
| `@swc/core`, `@swc/core-*` | transform the code handed to them; the `.swcrc` lookup reads a configuration file (refused, fingerprinted) |
| `lightningcss`, `lightningcss-*` | transform the CSS handed to them |
| `fsevents`, `@parcel/watcher`, `@parcel/watcher-*` | file watchers, unused by the recording commands |

Conditions: the addon is matched by the package it lives in (the last `node_modules/<name>` of its realpath), that
directory's `package.json` names that package, and the addon is not a repository file. The loaded allowlisted addons are
recorded (`name@version`) and summed up by `bgraph record`. Any other native addon makes the record incomplete unless
`trust_native_env = true`; under `trust_native_env` the record carries the trusting collector ID. (`@esbuild/*` is a
binary, not an addon: its service is the spawn row above.)

### 8.4 Source files and environment fingerprint

**Source files the guard accepts for `node`**: `.js`, `.mjs`, `.cjs`, `.jsx`, `.ts`, `.tsx`, `.mts`, `.cts`, with role
source or test in the Node analysis. Not `.d.ts` / `.d.mts` / `.d.cts` (never loaded at run time), not `.vue` /
`.svelte` / `.astro` / `.mdx` (their compilers may read `src=` / `@import` targets through native preprocessors), not
JSON or other data, not runner configs (they have the config role), not snapshots. The documentation-file rule of
[2](#2-when-narrowing-is-allowed) applies unchanged.

**Fingerprint** (`sha256`, fingerprint version, collector ID, as in [5](#5-environment-fingerprint)):

- OS, architecture; `process.version`, `process.versions.modules` and `napi` of the configured `node`
  (`[dynamic_layer] node`, default `node` on PATH, also `--node`; probed once per index and cached by executable path
  and modification time).
- **Installed packages** (what is installed, not lockfiles): for the repository root and every project directory that
  has a `node_modules`, the digest of the package manager's record of the installed tree (npm
  `node_modules/.package-lock.json`, pnpm `node_modules/.pnpm/lock.yaml`, Yarn `node_modules/.yarn-state.yml` or
  `node_modules/.yarn-integrity`); without one, the sorted `name@version` of `node_modules/*/package.json` and
  `node_modules/@*/*/package.json`. Not pnpm's `.modules.yaml` (it holds timestamps). Computed at every selection; Yarn
  Plug'n'Play (`.pnp.cjs`) is an error (no fingerprint, no narrowing).
- **Runner configuration at the base** (read unobserved by Node's loader and the native bundlers): the content digest
  of every file with the config role in the Node analysis (Vitest / Vite / Jest / Babel / Mocha / AVA / SWC configs,
  `tsconfig*.json` / `jsconfig*.json`, `.babelrc*`, `.mocharc*`, `.swcrc`, `.browserslistrc`...), and of every
  `package.json` outside `node_modules` with the keys that only concern installation or publication removed
  (`dependencies`, `devDependencies`, `peerDependencies*`, `optionalDependencies`, `bundle(d)Dependencies`,
  `overrides`, `resolutions`, `pnpm`, `scripts`, `engines`, `packageManager`, `files`, and harmless keys such as
  `version` and `description`). `type`, `main`, `exports`, `imports`, `jest`, `mocha`, `ava`, `babel`, `workspaces` and
  `name` stay: they change how modules resolve and how runners are configured.

Lockfiles are not in the fingerprint (installed state instead); a diff changing a lockfile, manifest or config is
refused by [2](#2-when-narrowing-is-allowed).

### 8.5 Configuration and CLI

`[dynamic_layer] ecosystems = ["python", "node"]`; `node = "..."` (executable); `trust_native_env` applies to both
ecosystems (collector ID `node-hook-1` / `node-hook-1+trust-native`). `--node` and `Options.Node` override the
executable. `bgraph record` records the ecosystems of `[dynamic_layer] ecosystems`, else every ecosystem with test units
(`--eco` to pick one; Node default `--jobs` is a quarter of the CPUs). Records of each ecosystem go to their own store
(`dynamic/node.jsonl`). An ecosystem picked only for its test units whose toolchain cannot record (Rust without cargo,
rustc or `llvm-tools`, or with rustflags bgraph cannot reproduce; Dart/Flutter without `dart` or `flutter`; Elixir
without `elixir` or `mix`) is skipped with a warning; requested (`--eco` or
`ecosystems`), it fails the recording after the records of the ecosystems before it are stored. Any other failure also
stores those records first.

The runner's JS entry point is the `bin` of `vitest` / `jest` / `mocha` / `ava` found in `node_modules` from the unit's
project up to the repository root; `node --test` needs none. Vitest ≥ 4.1 gets `--update=none` and the fs module cache
off (`--experimental.fsModuleCache=false` in 4.1, `--fsModuleCache=false` from 5); older versions get neither (a new
snapshot file then makes the record incomplete as an untracked file).

### 8.6 Evaluation

As [7](#7-evaluation), one repository at a time:

- **Records**: complete / incomplete reasons / record time per repository, in the strict default (with the toolchain
  list) and with `trust_native_env`.
- **Hybrid mutation**: the oracle is the whole suite through the runner's JSON reporter (Vitest, Jest, Mocha), never the
  collector. Violations = units the oracle saw fail that are not in the hybrid selection (must be 0).
- **Replay**: 150 first-parent commits per repository, in full clones with one install per repository; records made once
  at an old commit and fresh at each parent of a guard-passing widened commit; equality assertion on non-widened commits;
  narrowed commits verified by running the removed units.
- **Fault injection**: unit tests for every [8.3](#83-what-makes-a-record-incomplete) reason from synthetic logs, the
  frame classification, each forbidden change kind (`.d.ts`, `.vue`, `package.json`, lockfile, `tsconfig.json`, Vitest
  config, addition / deletion / rename), stale records and environment mismatches (Node version, installed state, config
  digest). An integration test records and narrows a small `node:test` project end to end (needs only `node`; skipped
  without it).

Results: [Evaluation](evaluation.md#dynamic-layer).

### 8.7 Experiments behind this design

Node 22.17, Windows 11.

| Claim | Observation |
|---|---|
| Vite reads sources in the Vitest main process | Vitest 4.1 / Vite 8 and Vitest 5.0 / Vite 8: sources, the test file and a dynamically imported plugin file are `fs` reads of the main process; the fork or thread worker reads no source file. `import.meta.glob` is a listing (fdir, no caller frame) and only the imported plugin is read |
| `NODE_OPTIONS` preload reaches workers | forks pool children, threads and vmThreads workers (explicit `execArgv`), test-created `Worker`s, child `node` processes of tests: all logged with their reads |
| preload gaps | a `Worker` with `env: {}` or `env: { NODE_OPTIONS: '' }` runs no preload (hence rule 2 and the `env` wrapper); with `--import`, eval workers and the `node --test` orchestrator run no preload, with `--require` both do |
| `registerHooks` breaks Jest | a synchronous `load` hook in Node 22.17 makes Jest 30 fail (`require.resolve.paths is not a function`); `module.register` + `Module.prototype.load` works for Jest 22/30, Vitest, Mocha, `node:test` |
| config bundling is native | Vite 8 reads neither `vitest.config.ts` nor its imported helper through `fs` (rolldown); Vite 7 reads configs through `fs` |
| Jest cold versus warm cache | cold haste map: every project file is read from `jest-haste-map` worker frames; warm: only the test's real dependencies; `--no-cache` rebuilds the haste map and re-transforms |
| natives and spawns in ordinary runs | rolldown binding (Vite 8), `@rollup/rollup-win32-x64-msvc` (Vite 7), `@unrs/resolver-binding` (Jest 30); spawns: `esbuild --service --ping` and `cmd /c "net use"` (Vite), `watchman --version` (jest-haste-map), `node -p process.report` (rollup); a Vitest typecheck spawns `tsc` through `cmd.exe` |
| stat callers | Vite (`package.json`, `.env*` lookups), Vitest (project directories), jest-haste-map, jest-resolve, jest-runtime, `@babel/core`, browserslist, locate-path: no repository-code stat in the observed suites |
| overhead | median of 5 runs, collector versus none: one Vitest file 1.80 s → 2.09 s; one Jest file (`--no-cache`) 5.1 s → 7.2 s |

## 9. JVM and .NET: per-test-class narrowing

The JVM class layer is implemented (`ecosystems = ["jvm"]`, off by default). Sections 9.1–9.8 are the design; 9.9
records the decisions and the implementation where it differs or adds detail; 9.10 the evaluation. The .NET class layer
(`ecosystems = ["dotnet"]`, off by default) follows the same model with another collector and stricter guards:
[9.11](#911-net). Sections [3](#3-records) and
[6](#6-output-and-tooling) apply with the changes below; this section replaces [1](#1-which-units-can-be-narrowed),
[2](#2-when-narrowing-is-allowed), [4](#4-python-collector) and [5](#5-environment-fingerprint) for the JVM.

### 9.1 What is narrowed

The static JVM unit is the Maven module or Gradle project ([JVM](ecosystems/jvm.md)); a change to a module's own
sources reaches it through **precise** edges. Unlike [1](#1-which-units-can-be-narrowed), the class layer therefore
narrows *precise* units, inside the unit: a selected unit U may run only the test classes K(U) instead of all of them.

```text
K(U) = { C ∈ Classes(U) : no usable record(C)  OR  Dep(C) ∩ Changed ≠ ∅ }  ∪  Declared(Changed ∩ TestRoots(U))
```

- Sub-unit ID `<unit ID>#<class>`: the JVM binary name of a top-level class (`maven:gson#com.google.gson.GsonTest`).
  Nested classes run with their outer class.
- `Classes(U)` comes from a **class-list record** of U (the classes the runner reported in the recording session) whose
  dependencies are every file under U's test source roots. It is usable only if all of them are unchanged at the base;
  otherwise U is not narrowed (a class added since the recording would never run).
- `Declared`: a changed test-root file may declare a new class. Its top-level types at the head are extracted lexically
  and always kept; extraction failure means U is not narrowed.
- **Compilation is never narrowed**: every unit the static layer selected is still built, even when K(U) is empty.
  Compile-only effects (signature changes) are caught by the build.
- Units without class-level support (Groovy or Scala sources, whole-project units) stay whole.

### 9.2 Guards

Per selection, as [2](#2-when-narrowing-is-allowed): every changed file has status `M` and an unchanged regular mode;
global or `full` widenings refuse. Then each changed file must be one of:

1. **A code file in a compiled source root** of a unit, at base and head: `.java` / `.kt` under the default or literal
   declared main and test roots (`src/{main,test}/{java,kotlin}`, Kotlin multiplatform `src/*{Main,Test}/kotlin`, POM
   `<sourceDirectory>` / `<testSourceDirectory>`). Not: templates (`src/main/java-templates`, filtered),
   `module-info.java`, generated-source directories, build scripts (`*.gradle.kts`), `buildSrc/`, `build-logic/` or
   included-build sources.
2. **A documentation file**, under the JVM variant of the documentation rule ([9.9](#99-decisions-and-implementation),
   decision 3).

Anything else (resources, test data, `.proto`, `META-INF/services`, build files, configuration) **refuses class
narrowing for the whole selection**: a resource of module A reaches the tests of every downstream module through the
class path, as a jar read the collector cannot attribute to an entry. Modules using Lombok are never narrowed: Lombok
rewrites declarations (it can create constants) where the lexical guard below cannot see them.

**Declaration guard.** Compile-time inlining copies information into other class files without a run-time reference: a
test using `A.CONST` never loads `A`. Per changed code file, the constant-capable declarations must be untouched (exact
rule in [9.9](#99-decisions-and-implementation), decision 2). Method bodies, signatures, imports, annotations and enum
constants are free: whatever uses them loads the declaring class. Kotlin `inline` function bodies are covered by the
collector (SMAP, [9.5](#95-collectors)).

Rejected alternative: adding every `CONSTANT_Class` entry of every loaded class to the record. javac ≥ 9 leaves the owner
class of each inlined constant in the constant pool, so it is sound for javac, but it costs selectivity on every
narrowing (mean share of classes kept per changed main file 0.51 → 0.65 on one repository) while the constant guard cost
4 of 143 code-only commits there.

### 9.3 Records and fingerprint

A record per sub-unit as in [3](#3-records) (collector ID `jvm-agent-2`), plus the class-list record of
[9.1](#91-what-is-narrowed). `Pass` = every test of the class passed in its isolated run; classes that fail alone
(order-dependent classes that pass in a shared JVM) are never narrowed. A record that loaded a class compiled from a
generated source is kept on every change; a loaded repository class that maps to no tracked source makes the record
incomplete.

Fingerprint: see [9.9](#99-decisions-and-implementation). SNAPSHOT and version-range dependencies, which can change
without a file change, are handled by checking the external artifacts each record used.

### 9.4 Isolation and recording commands

One fresh JVM per test class; the record is everything that process loaded or read:

| Build | Recording | Notes |
|---|---|---|
| Maven | `mvn test -DforkCount=N -DreuseForks=false` (the whole reactor or the selected modules), agent through `JAVA_TOOL_OPTIONS=-javaagent:...` | `-DargLine` cannot inject the agent: a plugin `<argLine>` wins. POM-level `<forkCount>` / `<reuseForks>` also win over `-D`; detected by the per-fork check below |
| Gradle | `gradlew test -I <init script>`; the init script sets `forkEvery = 1`, `maxParallelForks = N` and the agent in `jvmArgs` on every `Test` task | no environment variable; the daemon is not instrumented |

Fork attribution: the test class of a fork is the first class defined from a test output directory
(`target/test-classes`, `build/classes/*/test`); the runner loads it by name before anything else of the test tree.
Cross-check per module: every class the runner reported has exactly one fork per execution and every fork exactly one
class, else the module's records are incomplete. (The check caught a real loss during prototyping: Windows reused a PID
among short-lived forks and a log was overwritten; log names now carry a nonce.)

### 9.5 Collectors

**JVM agent** (Java, embedded; one log per JVM; the build tool's own JVMs are skipped by main class):

- *Class loading*: a `ClassFileTransformer` that never transforms sees every class defined from bytes with its code
  source; `SourceFile` and the SMAP `*F` section (Kotlin inlining: file name and class) are read from those bytes. At exit,
  `Instrumentation.getAllLoadedClasses()` cross-checks: a non-hidden application class the hook never saw makes the
  record incomplete. Reflection, `Class.forName`, `ServiceLoader` and enum switch maps all end in class loading.
- *Class → source*: (package of the class, `SourceFile`) is looked up in an index of tracked `.java` / `.kt` files keyed
  by their `package` declaration and file name. This covers nested, anonymous and lambda-host classes, Kotlin file
  facades (`FooKt` → `Foo.kt`) and several top-level classes per file. Several candidates → all of them. SMAP entries map
  the same way (inline bodies from files whose classes were never loaded).
- *Files*: JFR `jdk.FileRead` / `jdk.FileWrite` with threshold 0 and stack traces. Observed: `FileInputStream`,
  `RandomAccessFile`, `Files.readAllBytes` / `lines` / `newInputStream` / `newBufferedReader`, `transferTo`,
  empty-file reads, class files read from directories. **Not observed**: an open without a read, `Files.size` /
  `exists`, listings (the accepted residuals of [2](#2-when-narrowing-is-allowed) and [8](#8-node)). Memory-mapped reads
  (`FileChannel.map`) are not JFR events, so the agent instruments `sun.nio.ch.FileChannelImpl.map` and any mapping
  makes the record incomplete ([9.9](#99-decisions-and-implementation)).
- *Incomplete*: a child process (`jdk.ProcessStart`), a native library outside the JDK and OS directories (unless
  `trust_native_env`; a repository library always), unmapped repository classes, missing logs, fork attribution
  failures, timeouts.

**.NET**: code coverage instead of runtime events; see [9.11](#911-net) (the EventPipe design first drafted here was
replaced).

### 9.6 Running a narrowed selection

| Build | Command | Length limits |
|---|---|---|
| Maven | narrowed modules run in their own invocation with the class filter `-Dtest=<C>,<C>$*,... -Dsurefire.failIfNoSpecifiedTests=false`; modules kept whole need a separate invocation (`-Dtest` applies to every module and overrides `includes` / `excludes`) | `mvn.cmd` runs through `cmd.exe` (8,191 characters): the list is passed in `MAVEN_ARGS` (Maven ≥ 3.9), in the environment |
| Gradle | an init script adds `filter.includeTestsMatching` per selected project, with `failOnNoMatchingTests = false` | no command-line growth |

Executions whose POM configuration fixes `<test>` ignore `-Dtest` and still run (a harmless superset). A narrowed run
changes the set and order of classes in a shared JVM, so order-dependent classes may fail spuriously (false alarms, not
misses); classes that fail in isolation are never narrowed.

### 9.7 Prototype evidence

Windows 11, JDK 17/21, .NET SDK 10 running net8.0; repositories gson (Maven), moshi (Gradle, Kotlin), Polly and RestSharp
(.NET).

| Claim | Observation |
|---|---|
| constant inlining, Java | an added test asserting `JsonReader.DEFAULT_NESTING_LIMIT == 255` loads no `JsonReader`; changing the constant to 256 fails it; the constant guard refuses. Natural case: a test using `GsonBuildConfig.VERSION` from a filtered template in `src/main/java-templates` (refused as a non-code root) |
| constant inlining, C# | a test of a const-only class records only its own file; the class (no method, no PDB document) is never loaded; changing the constant fails the test |
| javac constant-pool owners | javac 17 adds a `CONSTANT_Class` for the owner of every inlined constant (qualified name, static import, case label, annotation value, string concatenation) |
| gson mapping | 120 classes, 120 forks, 0 unmapped classes; nested and anonymous classes map to their file; median 59 files per class |
| moshi mapping (Gradle, Kotlin) | 25 classes, 0 unmapped; SMAP added a file not otherwise loaded 21 times (inline extension functions) |
| guard cost (500 first-parent commits) | gson: 143 code-only commits; constant guard passes 139, a body-only guard 42. Polly: 37 code-only; constant guard 37, body-only 14 |
| selectivity (mean share of a module's classes kept per changed file; static: 1.0) | gson main file 0.51 (median 0.68), test file 0.01; Polly source file 0.09 (median 0.03), test file 0.01 |
| recording cost | gson 15 s (suite) → 37 s (fresh fork per class, 4 forks) → 74 s with the agent; moshi 5 s → 18 s with the agent; Polly 8.5 s → 51 s isolated → 361 s traced and parsed; RestSharp 41 s → 45 s isolated → 51 s traced |

### 9.8 Evaluation method

- **Hybrid mutation** on the JVM mutation sets (gson, moshi): records at R; the oracle is the whole suite per class,
  read from surefire / Gradle XML reports (class verdicts, never the collector). Violations = failing classes not in
  K(U) (must be 0); report selected classes / module classes, static versus hybrid, and mutants refused per guard.
- **Replay**: first-parent commits with records fresh at each parent; verification by running the removed classes at
  the commit.
- **Fault injection**: one fixture or unit test per guard (resource, build file, template root, constant change, Kotlin
  `const val`, Lombok module, a test class added inside a modified file), per incomplete reason (child process, native
  library, unmapped class, mmap, missing fork log, attribution mismatch) and per stale case (class-list drift,
  environment mismatch).
- **Cost**: record time per repository.

### 9.9 Decisions and implementation

Decisions:

1. **JVM first.** .NET was implemented later with another collector and stricter guards ([9.11](#911-net)).
2. **Constant guard, lexical and fail-closed**: a line diff splits the change into hunks; narrowing is refused when a
   hunk's base lines touch a guarded declaration of the base parse or its head lines one of the head parse. Guarded (any
   visibility, private constants included): Java `final` fields (static or instance) with an initializer whose type is
   primitive, boxed, `String` or cannot be extracted (multi-declarator fields count as unknown); every field of an
   interface; every member of an annotation type (element defaults); Kotlin `const val` (span extended to the next
   declaration line) and `annotation class` headers and bodies. Kotlin `inline` functions are free (the collector maps
   the SMAP of the classes they were inlined into). Unicode escapes are translated first; a file that does not lex or
   place (unbalanced brackets, unterminated literal or comment, an escape producing a line break, unexpected structure)
   refuses. Whitespace inside a guarded span counts as a change.
3. **Any changed non-code file refuses class narrowing for the whole selection**, except documentation files
   (status `M`, no other ecosystem's role, JVM role data or none, not global, not claimed, declared or named by a
   `[[rule]]`; graph edges to it do not matter because the collector observes reads). Tests read resources from build
   output and module jars, not from the source path, so the exception is denied for any file under a `src/` directory of
   any module, and for every file of the repository when a build file declares a non-conventional resource root (Maven
   `<resources>` / `<testResources>` `<directory>` outside `src/`, any Gradle `resources ... srcDir(s)`). Reads of a
   resource's build-output copy are mapped back to the tracked file only when byte-identical; a filtered copy makes the
   record incomplete.
4. **Lombok**: no narrowing when any build-definition file of the base or head tree mentions `lombok` or a
   `lombok.config` exists (repository-wide).
5. **Collector**: as [9.5](#95-collectors), with the mmap hook required; a native library outside the JDK of the fork
   and the OS directories makes the record incomplete, a repository one always; any child process makes it incomplete;
   log names are `<pid>-<nanotime>-<random>`; a class needs exactly one log (several executions or forks of one class:
   incomplete); a class that fails in its isolated run is recorded with `Pass=false`.
6. The class list is trusted only while the module's test roots are unchanged at the base.
7. Runner: Maven `-Dtest` through `MAVEN_ARGS`, Gradle filter init script ([9.6](#96-running-a-narrowed-selection)).

Implementation:

- **Agent**: embedded Java sources, compiled at record time with the build's JDK (`javac --release 11` + `jar`) and
  cached in the state directory per source hash and JDK release. Build-tool JVMs (Maven's launcher, Gradle daemon,
  wrapper and launcher, Kotlin daemon) write nothing. Log lines: `start`, `jfr ok|fail`, `hook ok|fail`, `class`
  (internal name, code source, SourceFile, SMAP entries), `unseen` (shutdown cross-check), `mmap`, `end`. JFR
  (`jdk.FileRead` / `FileWrite` with stacks, `jdk.ProcessStart`, `jdk.NativeLibrary`) is dumped on exit and read
  afterwards, together with the SourceFile / SMAP of every `.class` file a fork read.
- **mmap hook**: `sun.nio.ch.FileChannelImpl.map` is retransformed by a minimal class-file rewriter (a short prologue
  calling the hook, with the exception table, line and local tables and the first StackMapTable frame shifted); the
  agent jar is appended to the boot class path. JFR is started first (its own instrumentation redefines
  `FileChannelImpl`), then the hook is installed, self-tested by mapping 16 bytes of the agent jar, and re-inserted on any
  later redefinition. Any failure: every record of that JVM is incomplete. (Side effect: the JVM prints a CDS warning
  because the boot class path was appended.)
- **Recording** (`bgraph record --eco jvm [--units GLOB] [--jobs N] [--build-args ARGS] [--keep-logs]`), one invocation
  per build. Maven: `mvn -B -ntp -DforkCount=N -DreuseForks=false -Dmaven.test.failure.ignore=true -DfailIfNoTests=false
  -Dsurefire.failIfNoSpecifiedTests=false [-pl <units> -am] test` with the agent in `JAVA_TOOL_OPTIONS` (paths must not
  contain spaces). Gradle: `gradlew --console=plain --continue -I <init> test` (or explicit `:p:test` for a subset); the
  init script sets `forkEvery = 1`, `maxParallelForks = N`, the agent in `jvmArgs`, `ignoreFailures = true` and disables
  up-to-date checks and the build cache for test tasks. Default N = min(4, CPUs/2). `--timeout` applies per build. Class
  verdicts come from the JUnit XML reports of the run; the class is the **suite name**, cut at `$`.
- **Mapping a fork**: the fork's test class is the first class defined from a test output directory, which also gives the
  module. Every loaded class is looked up by (package, SourceFile); SMAP entries by (package of the owning class, file
  name). A class with a repository code source that maps to no file makes the record incomplete (generated sources,
  renamed classes), except Kotlin's regenerated inline classes, which map to the file of their host class. Reads: a
  tracked file is a dependency; a `.class` maps through its SourceFile; a byte-identical copy of a tracked resource in a
  build output maps to that resource; an archive built by a module (`<m>/build/libs/*.jar`, `<m>/target/*.jar`) depends
  on every tracked file of that module's non-test source sets; any other archive, build output or untracked file makes
  the record incomplete; reads outside the repository belong to the environment.
- **Records**: `<unit>#<class>` per top-level class and the class-list record `<unit>`. The class list is incomplete
  when the build failed, when a fork ran a class the runner did not report, or when the module has test sources but no
  reported class: such a module is never narrowed.
- **Fingerprint** (`jvm-agent-2`, `+trust-native` with `trust_native_env`): OS, architecture, a digest of the JDK's
  `release` file (`JAVA_HOME`, else `java` on PATH), the installed Maven or Gradle when the repository has no wrapper,
  and the content of every build-definition file (POMs, `.mvn/**`, Gradle scripts, settings, `gradle.properties`,
  version catalogs, wrapper properties, `buildSrc/**`, `build-logic/**`).
- **External artifacts**: each class record lists every archive outside the repository and the fork's JDK that its JVM
  loaded classes from or read, mapped to `size:sha1`. Archives under the local Maven (`MAVEN_REPO_LOCAL` or
  `~/.m2/repository`), Gradle (`GRADLE_USER_HOME` or `~/.gradle`), or Ivy (`IVY_HOME` or `~/.ivy2`) cache roots are stored
  under portable logical keys (`m2:<rel>`, `gradle:<rel>`, `ivy:<rel>`) so CI-recorded class records remain usable across
  developer machines; paths outside known cache roots fall back to cleaned absolute paths. At selection time every listed
  archive is resolved against the local cache roots and re-hashed (cached by path, size and modification time): a missing
  or changed archive, an unresolvable cache root, or a record without artifacts is not usable. A re-resolved SNAPSHOT or
  version range, or a rewritten local repository, therefore invalidates exactly the records that used it.
- **Selection**: the guards of [9.2](#92-guards) as decided above, plus: any JVM build-definition widening refuses. A
  selected unit gets `class_filter` and `classes` (the kept classes, possibly none) and a `dynamic` note; removed classes
  are `narrowed` entries `<unit>#<class>`; `index_stats.narrowed_classes` counts them. The scope never becomes `none`
  (the modules are still built).
- **Runner** (`bgraph command`): Maven narrowed modules run in their own step-2 invocation
  `mvn -pl <mods> -Dsurefire.failIfNoSpecifiedTests=false verify` with `MAVEN_ARGS=-Dtest=<C>,<C>$*,...` in the
  command's environment; modules with no kept class are only built by step 1 (`install -DskipTests` compiles their
  tests). Gradle: an init script written to `--list-dir` adds `filter.includeTestsMatching` for each kept class and its
  nested classes with `failOnNoMatchingTests = false`; modules with no kept class run `:p:testClasses`; without
  `--list-dir` the narrowed projects run whole (with a note).

### 9.10 Evaluation

- Hybrid mutation on the JVM oracle (gson, moshi; 40 killed mutants): **0 violations** (339 failing classes, all kept);
  33 mutants narrowed, 4 refused by the constant guard (annotation defaults, Kotlin annotation classes); hybrid classes /
  module classes median 0.70 (gson) and 0.80 (moshi), static 1.0.
- Records (4 forks): gson 130 classes in 149 s (122 complete and passed), moshi 39 classes in 105 s (32), against a
  suite of 104–194 s.
- Constant guard over 500 first-parent commits: gson 137 of 146 code-only commits pass, moshi 53 of 59.
- Replay (gson, 10 code-only commits, fresh records at each parent): 9 narrowed, 1 refused by the constant guard,
  0 misses (383 removed classes run at their commit, all green); median classes run / module classes 0.70.

### 9.11 .NET

The .NET class layer (`ecosystems = ["dotnet"]`, off by default) narrows a selected **test project** to the test classes
whose records reach a changed file, as [9.1](#91-what-is-narrowed) does for JVM modules. Sub-unit ID:
`dotnet:<project file>#<class>`, the namespace-qualified name of a top-level test class (nested classes run with their
outer class). The project is always built. VSTest and Microsoft.Testing.Platform (MTP) projects are handled.

**Collector: code coverage, not runtime events.** A record is the set of tracked source files with at least one executed
line in the Cobertura report of [Microsoft.CodeCoverage](https://github.com/microsoft/codecoverage) (shipped with
`Microsoft.NET.Test.Sdk`, so test projects need no extra package) for one fresh test host running one class. Lines, not
methods: coverage probes are inserted in IL before the JIT, so inlining cannot hide a callee, and a partial type's files
are only dependencies when one of their lines ran. An EventPipe design (JIT and type-load events mapped through PDBs) was
prototyped and dropped: type loads are polluted by test discovery (every class of the assembly), method events need
inlining and ReadyToRun disabled, and recording one project took 361 s against 81 s with coverage, at the same selectivity.

**Recording** (`bgraph record --eco dotnet [--units GLOB] [--jobs N] [--build-args ARGS]`), per project whose
`IsTestProject` is true: `dotnet restore`, evaluation of `TargetFrameworks` (`dotnet msbuild -getProperty`), one
`dotnet build`, then per target framework the whole suite once with a TRX logger (the class list, union over the
frameworks), then every class on every framework in its own `dotnet test --no-build -f <tfm> --filter
"FullyQualifiedName~<C>.|FullyQualifiedName~<C>+" --collect "Code Coverage"` with bgraph's run settings (Cobertura, test
assembly included, auto-properties kept, default exclusion lists not merged, dynamic instrumentation only: static
instrumentation rewrites assemblies on disk that parallel hosts share; xUnit theories not pre-enumerated, since discovery
would otherwise run the member data of every class in each host), N at a time (default min(4, CPUs/2)).
**Microsoft.Testing.Platform projects** (`global.json` selects the platform, or the project sets
`UseMicrosoftTestingPlatformRunner` / `IsTestingPlatformApplication`): the recording runs the test application of each
framework directly (its `RunCommand` and `RunArguments`), with the same VSTest-syntax `--filter`, the application's TRX
report (`--report-xunit-trx` for xUnit v3, else `--report-trx` from Microsoft.Testing.Extensions.TrxReport) and, for xUnit
v3, `--pre-enumerate-theories off`. Coverage comes from the platform's extension (`--coverage`, from
Microsoft.Testing.Extensions.CodeCoverage, which `MSTest.Sdk` includes) when the application has it; it reads
`IncludeTestAssembly` at the top level of its settings only and otherwise leaves the test application out, which every
record's canary would reject. Without the extension, coverage comes from the
[`dotnet-coverage`](https://learn.microsoft.com/dotnet/core/additional-tools/dotnet-coverage) tool (on `PATH` or in
`~/.dotnet/tools`) wrapping the application, both with the same Microsoft.CodeCoverage settings. An application without
`--filter`, without a TRX option, or with no coverage collector available is not recorded (its project runs whole).

`-p:CollectCoverage=false` is passed to every VSTest run (coverlet.msbuild rewrites assemblies on disk, which would race
between parallel hosts and stack a second instrumentation). `--build-args` go to restore, evaluation, build and test; they
are part of the fingerprint, and selection only uses records made without them (the narrowed commands run without them).
A project that sets `RunSettingsFilePath` is not recorded (the recording's `--settings` would replace its run settings).
On Windows, a failed `Debug.Assert` in a .NET Framework test host of an interactive session opens a dialog that blocks
the host until the per-host timeout: record in a non-interactive session (CI); a host that
times out makes its record incomplete (or, for a whole-suite run, the project's class list).

**Mapping.** Report file names are absolute paths, or `/_/...` under deterministic builds. A `/_/` name is a repository file
only when the tree has it or it lies under `bin/` or `obj/` of a directory with a project file: NuGet packages built
deterministically elsewhere use the same path map. A tracked file is a dependency; a generated source (under a `bin/` or `obj/` directory) makes the record depend on
every tracked file of the project that owns it (the directory before `bin/`/`obj/` when it has a project file, or the
project named by the next segment in the artifacts layout, `artifacts/obj/<project>/...`; the generator's inputs are among
them), and one of no known project makes the record incomplete; an untracked repository file makes the record incomplete; files outside the repository belong to the environment. Dependencies are the union over the
target frameworks on which the class exists (a class under `#if` may exist on some of them only: its full-suite runs say
where).

**Incomplete or failed records** (never used): no complete TRX report for a run (a crashed or aborted host still writes one:
its result summary, counters and run messages are checked), no or more than one Cobertura report, the class missing from
its own run, no executed line of the class itself in a tracked repository file (the canary that coverage worked and that its
file names map to the repository), a framework of the
project that could not run (the class list may miss a class that exists only there: the whole project stays whole), a
test project referencing `Microsoft.CodeAnalysis*`, `Mono.Cecil`, `System.Reflection.MetadataLoadContext` or
`ICSharpCode.Decompiler` (they read sources or assemblies as data), or Microsoft Fakes, JustMock or Typemock (they need
the CLR profiler slot the coverage uses). A class that fails alone is recorded with `Pass=false`.

**Class list and line maps.** The class-list record `dotnet:<project file>` lists the classes and depends on every file
under the project directory (a file added or removed there since the recording makes it unusable). It also carries
`lines`: for every tracked source file the reports named, `<blob OID>|<line ranges>` of the instrumented lines.

**Guards** (per selection; any refusal keeps every project whole):

1. The selection is not `full`, no widening is global, full or a .NET build-definition change, and no build file of the
   base or head declares a floating or ranged NuGet version (`*`, `[...]`, `(...)`), which can change packages without a
   file change.
2. Every changed file is one of:
   - a modified `.cs` file whose role is source or test at base and head, in no project that runs at build time (a project
     with `IsRoslynComponent`, a reference to `Microsoft.CodeAnalysis*` or an MSBuild task package, or one referenced with
     `OutputItemType="Analyzer"`: what a generator or analyzer produces in other projects is not attributed to its files),
     passing the **body guard**;
   - a `PublicAPI.Shipped.txt` / `PublicAPI.Unshipped.txt` baseline (read by an analyzer at build time only);
   - a documentation file outside every project directory, with no role, no graph edge, not named by `bgraph.toml`, and
     whose file name no C# file of the head mentions (tests that read a file usually name it).

   Anything else refuses: **file reads are not observed** (no event source exists without administrator rights or a
   native profiler), so data files, resources, project files and additions, deletions and renames of C# files are
   refused, not narrowed.
3. **Body guard** (lexical, fail-closed): each changed hunk must lie inside code that only runs when a test executes it:
   a method, constructor, finalizer, operator, accessor or local-function body, an expression body, or the initializer of
   a non-`const` field or property. Comment and whitespace changes are free. Everything the compiler copies into other
   files or exposes as metadata refuses: signatures and default parameter values, `const` fields, enum members,
   attributes, member and type declarations, `partial`, and every `using` directive (an import or alias decides which type
   a name in a signature, constant or attribute binds to). A hunk
   inside an `#if` region refuses (another configuration or framework may compile code no record saw); a file the lexer
   cannot place refuses.
4. **Instrumented**, per narrowed project: every member a hunk touches must have at least one instrumented line in that
   project's own line maps, for the file's base content; otherwise the project runs whole. Code that coverage does not see
   (`[ExcludeFromCodeCoverage]`, which Microsoft.CodeCoverage drops even when its default exclusions are not merged,
   `[DebuggerHidden]`, assemblies without symbols, a file compiled into another, uninstrumented assembly of that project's
   hosts) cannot be judged by its records.

**Narrowing** as [9.1](#91-what-is-narrowed): K(U) = classes without a usable record, classes whose record contains a
changed file, and the top-level types declared by changed C# files of the project (in the class list or not). A project runs
whole when one of its classes has no record or its own recording run did not report it: nothing proves that the class
filter selects its tests. **Runner**: `dotnet test <project> --filter "FullyQualifiedName~<C1>|FullyQualifiedName~<C2>|..."`
(`dotnet test --project <project> --filter ...` when `global.json` selects Microsoft.Testing.Platform; a contains match, so it
can only run more); a project with no kept class is only built (`dotnet build`); a filter longer than the argument limit
runs the whole project.

**Fingerprint** (`dotnet-cov-1`): OS, architecture, `dotnet --version` and `dotnet --list-runtimes` (run in the repository
root so `global.json` applies, with host-specific bracketed install paths stripped so CI and developer fingerprints match
across machines with identical SDK/runtime versions), and the content of every build-definition file (project, props and
targets files, `global.json`, `nuget.config`, lock files, `.runsettings`, `.rsp`, `dotnet-tools.json`).

**Accepted residuals**: reads of files are not observed (refused as above, except documentation files no C# file names);
a non-.NET child process is not observed (its inputs are files, refused as above; .NET child processes are collected);
classes that share static state with others in the shared narrowed run (false alarms, as for the JVM); the closed-source
Microsoft.CodeCoverage collector.

**Evaluation** (Windows, .NET SDK 10; Polly and RestSharp at the commits of the .NET mutation set):

| | Polly | RestSharp |
|---|---|---|
| Recording (all test projects, every framework, 4 hosts) | 230 classes, 229 complete, 18 min (5 projects × 3 frameworks) | 56 classes, 55 complete, 15 min (5 projects × up to 4 frameworks) |
| Killed mutants / narrowed / refused by a guard | 20 / 17 / 3 (`#if`, constructor declaration, `const`) | 20 / 18 / 1 (constructor declaration) |
| Failing classes (class verdicts from TRX) / **violations** | 71 / **0** | 52 / **0** |
| Median classes run / project classes (static: 1.0) | 0.127 | 0.875 |
| Body guard over 500 first-parent commits (commits changing only `.cs` files) | 17 of 38 | 32 of 95 (`src/`, `test/`) |

Replay on Polly (fresh records at the parent, every removed class run at the commit): a commit changing 57 source files
inside method bodies narrowed 4 projects and removed 113 classes, all green at the commit (0 misses); another kept its
project whole because a whole-suite run timed out at the parent (see the assertion dialog above).

Microsoft.Testing.Platform (TimeZoneConverter, xUnit v3, `dotnet-coverage` without the coverage extension): 3 projects
on up to 4 frameworks (net48 included) recorded in 2 min 40 s, 15 of 16 class records complete; 8 killed one-token mutants
of `src/`, 0 violations (every class of the main project reaches the shared time-zone data, so none was narrowed); a
change inside a test method body narrowed the project to its 1 class of 11, and the generated
`dotnet test --project ... --filter` command ran it on every framework. MSTest on the platform with its own coverage extension
(component-detection, `MSTest.Sdk`, 2 projects): 33 of 34 class records complete in 35 s; 8 killed mutants of
`Microsoft.ComponentDetection.Common`, 0 violations, each narrowed to 2–3 of 23 classes.

The guard refused the `const` mutant of Polly, the compile-time inlining case. RestSharp narrows little because the
repository has its own source generator: generated code maps to every file of the generator's consumer project, so every
class depends on about 105 files. Recording one project on one framework (Polly.Core.Tests, 124 classes) took 1.8× its
isolated per-class run without coverage.

## 10. Ruby: per-method narrowing

The Ruby layer (`ecosystems = ["ruby"]`, off by default) narrows **precise** units, like the class layers of
[9](#9-jvm-and-net-per-test-class-narrowing), but at the granularity of methods. File-level records would be useless for
Ruby: a `spec_helper` usually requires the library's entry file, which requires every other file, so every test file
loads every library file at boot and the static graph already reaches every test precisely. What differs between test
files is which **methods** they run. Sections [3](#3-records) and [6](#6-output-and-tooling) apply with the changes
below; this section replaces [1](#1-which-units-can-be-narrowed), [2](#2-when-narrowing-is-allowed),
[4](#4-python-collector) and [5](#5-environment-fingerprint) for Ruby. The implementation is `internal/dynamic/rbdyn`.

### 10.1 What is narrowed

The unit is the test file ([Ruby](ecosystems/ruby.md)). A selected Ruby unit `t` (precise or widened) is removed if and
only if:

- `t` is not a whole-project unit (`<rb-all-tests:…>`), not itself a changed file, and not in `always_run`
  (previously failed or new);
- `t` has a **usable** record ([3](#3-records): complete, passed, current environment and collector, every dependency's
  blob unchanged at the base);
- `t` ran none of the changed methods (call count 0 in its record), read none of the changed files as data, and loaded
  or read none of the changed test files, refused test-support files and documentation files (below).

Everything else is kept, with a `dynamic` note saying why (`executed the changed method Shop::Cart#total
(lib/shop/cart.rb:8)`, `loaded the changed file …`, `record not usable: …`). Removed units are listed in `narrowed`. A
`full` selection is never narrowed.

### 10.2 Guards

Per selection; any refusal keeps the static selection with a `dynamic_skipped` warning naming the file and the reason.

1. The selection is not `full`, and no widening is global or `full`.
2. Every changed file has status `M` with an unchanged regular-file mode, is not a symbolic link nor read through one, is
   not in the global table, not claimed by an ecosystem (Gemfile, gemspec, lockfiles, `.rspec`, Rakefiles, `*.rake`
   task files, native extension sources), and not named by a `[[config]]`, `[[dynamic]]` or `[[rule]]` of `bgraph.toml`
   (a rule's targets are never narrowed, so a ruled file refuses the selection).
3. Each changed file is then one of:
   - **library code**: a `.rb` file whose Ruby role is source at base and head, outside every `spec`, `test` and
     `tests` directory, passing the **body guard** (below); otherwise the selection is refused;
   - **a test file** (role test at base and head): no body guard; the unit itself is kept (it changed), and so is every
     unit whose record loaded or read it;
   - **test support**: a `.rb` source below a test directory (`spec_helper.rb`, `support/`, shared examples): passing the
     body guard, it is treated as library code; otherwise as a test file (every unit that loaded it is kept);
   - **documentation**: an unreferenced documentation file with no role, as in [2](#2-when-narrowing-is-allowed); a unit
     whose record read it is kept.

   Anything else refuses: YAML, ERB and other data or templates, `.rake`, `.ru`, extensionless executables, native code,
   additions, deletions and renames.
4. **Body guard** (lexical, fail-closed; internal/scan/ruby's lexer at base and head; a file the lexer marks uncertain
   refuses). Every line is keyed by its tokens (kind, text and whether white space precedes it; comments and layout are
   dropped; a multi-line literal and a heredoc with its body belong to their first line). The guard follows the block
   structure (`class`, `module`, `class << x`, `def`, `do`, braces and keyword blocks, modifier `if`/`unless`/`while`/
   `until` told apart from statements by the preceding token, labels such as `if:` and method calls such as `x.class`
   excluded), and a structure it cannot follow refuses. The **skeleton** of a file is every keyed line that is not
   strictly inside the body of a `def … end`, i.e. after the last line of its signature (multi-line parameter lists and
   default values included) and before the line of its `end`. The skeleton must be identical at base and head; the
   outermost methods are then paired in order, and each pair whose body differs is a changed **member**, identified by its
   base `def` line and `end` line (how `Coverage` names it). Consequently:
   - accepted: changes inside the body of an instance method, `def self.x` / `def obj.x`, a method inside
     `class << self`, a method defined in a block (`Class.new do … end`), its `rescue` / `else` / `ensure` clauses,
     heredocs and `eval` strings inside the body; changes to comments and blank lines anywhere (same-line edits are
     free; line-shifting edits still apply rule 7 below);
   - refused: any change to class- or module-level code (constants, `attr_*`, `include`, `private`, `alias`,
     `alias_method`, `define_method` and other DSL blocks, `require`), to a signature, a default value, a `def` or `end`
     line, a one-line method (`def x; 1; end`), an endless method (`def x = …`), `BEGIN` / `END` blocks, a heredoc whose
     opening line is outside a method body, the `__END__` data, a magic comment (`frozen_string_literal`, `encoding`,
     `warn_indent`, `shareable_constant_value`…) or the shebang; and a changed method that contains a `def` (the inner
     method is defined when the outer one runs).
5. **Parse check**: every file the body guard accepted is compiled at base and head by the configured Ruby
   (`RubyVM::InstructionSequence.compile`, warnings on). A head that does not compile (`unless … elsif` is lexically a
   body change but a syntax error), or whose parse-time warnings differ from the base's (a test suite may turn warnings
   into failures at load time), refuses. The `def` and `end` lines of the methods Ruby compiles (method instruction
   sequences, at any depth) must also be exactly those the body guard found, at base and head: the guard's lexical block
   structure is checked against Ruby's own parser, so a misread modifier or keyword cannot widen a method body over
   class-level code. A Ruby that cannot run refuses too.
6. **Instrumented check**, per unit: `Coverage` lists every method defined by `def` in each file a recorded process loaded
   while it was running, with its call count (0 included). When a unit's record loaded a changed file but has no method
   table for it (the file was loaded before the collector started, for example by `bundler/setup` evaluating a gemspec),
   or the table has no entry for a changed member's `def` and `end` lines (a method defined by `eval`, a coverage gap),
   the change cannot be judged and the unit is kept.
7. **Line shift**, per unit: if some hunk of the line diff of a changed file (comment and blank-line hunks included) has
   a different number of base and head lines — or the diff is approximate (edit distance over 1,000) — every unit that
   executed a method of that file ending at or after the first such hunk (`m.End >= first && m.Count > 0`) is kept
   (`__LINE__`, `caller` / backtrace line numbers and `Method#source_location` of executed methods would differ).
   When the base file has code that runs at load time at or after the first such hunk (class- or module-level
   statements, constants, `attr_*`, macros and the blocks given to them; lines that only close a block, open a class
   or module, or hold a bare `private` / `protected` / `public` / `module_function` do not count), every unit that
   loaded the file is kept: that code ran for each of them and its line numbers moved. A shift below every method and
   every such line needs no method table (a trailing comment narrows a unit whose record has none for the file).

### 10.3 Records

Collector ID `ruby-cov-2`; unit = the test file path. `Deps` are every repository file a process of the unit loaded
(coverage and `$LOADED_FEATURES`) or read, with blob OIDs of the working tree at `HEAD` (as [4](#4-python-collector)), so
line numbers in the method tables are exact for the recorded content. Two optional fields extend the record (older store
lines decode unchanged; other ecosystems never set them):

- `methods`: per loaded file with a method table, `"<def line>-<end line>:<calls>"` entries joined by commas (an empty
  string for a file without methods); a loaded file without an entry has no table;
- `reads`: the dependencies read as data (or found by listing a directory) rather than loaded as code; any change to one
  keeps the unit.

Store, import, export and `bgraph dynamic status` are as for the other layers (`<state dir>/dynamic/ruby.jsonl`).

### 10.4 Collector

`bgraph record --eco ruby [--units GLOB] [--jobs N] [--timeout D] [--ruby EXE]` runs each test file in a process tree of
its own, from the unit's project directory, exactly as the [runner adapter](ecosystems/ruby.md#running-the-selection)
runs it: `bundle exec rspec FILE`, `bundle exec ruby -I<dirs> -e 'ARGV.each { |f| require File.expand_path(f) }' FILE`, or
`bin/rails test FILE` (without `bundle exec` when the project has no Gemfile). The process is Ruby itself
(`ruby <bindir>/bundle exec …`, else `ruby -S bundle exec …`), the configured Ruby's directory is first on `PATH`, and the
collector (embedded in the binary, written to a temporary directory put first on `RUBYLIB`) is required first through
`RUBYOPT=-rbgraph_rb_collect` (prepended to the user's `RUBYOPT`), so it loads in every Ruby process of the tree, child
processes included. A unit that times out has its whole process tree killed. `--jobs` defaults to half the CPUs.

In each process the collector:

- calls `Coverage.setup(methods: true, lines: true)` and `Coverage.resume` before anything else loads (`eval: true` is not
  used: evaluated code would replace the coverage entry of the file it names); at exit (its `at_exit` handler is
  registered first, so it runs after the test framework's) it writes the method tables of the repository files
  (`Coverage.peek_result`), the repository entries of `$LOADED_FEATURES`, and everything below to
  `$BGRAPH_RB_OUT/<pid>-….json`. Counts survive a file being loaded again (Ruby keeps called method entries alive).
- observes **file reads**: `IO.read`, `IO.binread`, `IO.readlines`, `IO.foreach`, `IO.copy_stream` (and therefore the
  `File`, `Pathname`, `YAML.load_file` and `JSON.load_file` forms that call them), and every `File.new` / `File.open` /
  `Kernel#open` of a path in a reading mode (`File#initialize`). Paths under the repository root are data dependencies.
- observes **directory listings**: `Dir.glob`, `Dir[]` (the directory before the first wildcard), `Dir.children`,
  `Dir.entries`, `Dir.each_child`, `Dir.foreach`, `Dir.new` / `Dir.open`. A listing adds every tracked file under the
  listed directory, recursively, as data dependencies, unless the caller (looking through the standard library's own
  frames) is the loading machinery or a test framework: RubyGems, Bundler, Zeitwerk, rspec-core, Minitest, test-unit,
  Rake, Bootsnap, or a gemspec. Those listings only decide which files exist, which only additions, deletions and renames
  change, and those are refused.
- observes **processes**: `Kernel#system`, `` ` ``, `spawn`, `exec`, `Kernel#open("|…")`, `IO.popen` (and `Open3`,
  which calls `spawn`), `Process.spawn`, `Process.exec`, and forks (`Process._fork`, Ruby 3.1+). A child whose program
  is Ruby (`RbConfig.ruby`, `ruby`, `bundle`, `rake`, `rspec`, `gem`… or a script with a Ruby shebang) loads the collector
  through the inherited `RUBYOPT`; bgraph then checks that a process with the child's pid, or whose parent is the child
  (a Windows `.bat` wrapper), wrote an output, otherwise the record is incomplete. `exec` writes the process's output
  first. Any other program, or a shell command line, makes the record incomplete (`starts a non-Ruby process`). Processes
  started by the loading machinery or a gemspec (`git ls-files`) are exempt.
- marks the record **incomplete** when: `Coverage` was already running or the tests called `Coverage.setup`, `start`,
  `resume`, `suspend` or `result` (SimpleCov, for example); the collector raised; a process wrote no output (`exit!`, a
  crash); a Ruby child wrote none; a compiled extension under the repository root was loaded; an untracked repository
  file was loaded or read (lockfiles and `.bundle`, `vendor/bundle`, `.git`, `node_modules` excepted); the unit timed out;
  the unit's own file is not among the loaded files (canary); the runner's output has no summary line (`N examples`,
  `N runs`, `N tests`) or it reports zero tests.
- **Pass** = exit code 0 and at least one test ran.

### 10.5 Environment fingerprint

`sha256` of: the collector ID; OS and architecture; `RUBY_DESCRIPTION` of the configured Ruby (`[dynamic_layer] ruby`,
`--ruby`, `Options.Ruby`, default `ruby` on PATH; probed once from an empty directory without `RUBYOPT`, cached by
executable path and modification time); the variables `RUBYOPT`, `RUBYLIB`, `BUNDLE_GEMFILE` (relative when inside the
repository), `BUNDLE_WITHOUT`, `BUNDLE_WITH`, `BUNDLE_ONLY`, `BUNDLE_FROZEN`, `BUNDLE_DEPLOYMENT`; and, for every
directory of the tree with a `Gemfile` or `gems.rb` outside test data, the digest of its `Gemfile.lock` / `gems.locked`
**on disk** (gems often do not commit it: the tests ran with the one on disk), of `.ruby-version` and of
`.bundle/config` when present, plus the lockfile of `BUNDLE_GEMFILE`. A project without a lockfile on disk, or a
repository without a Gemfile, has no fingerprint (the gem set is not pinned): nothing is narrowed and the warning says
why. A lockfile change in the diff is refused by [10.2](#102-guards) anyway.

### 10.6 Residual risks (accepted)

- `Method#source_location` of uncalled methods below a line shift (the line-shift rule looks at executed methods and
  load-time code only), and `Module#const_source_location` of a class or module whose opening line moved,
  and reading a method's source through `RubyVM::AbstractSyntaxTree` without a hooked file read.
- Global state shared by test files that run in the same process (as for the static layer).
- Code reached through `TracePoint`, `ObjectSpace`, `method_missing` or `send` is covered as long as it runs a method
  defined by `def` (`Coverage` counts it); methods defined by `define_method` or `class_eval` strings are refused by the
  guard (class-level code) or kept by the instrumented check.
- A file loaded with `load` and later `require`d again (or the reverse) is compiled twice; counts of methods called
  before survive, but a method entry that was never called may disappear, which only keeps units.
- Native code, `PTY.spawn` and other process starts the hooks do not see; reads made by native extensions; file
  existence checks (`File.exist?`), which only additions and deletions change.
- Finalizers that run after the collector's `at_exit` handler.

### 10.7 Evaluation

Windows 11, Ruby 3.4 (RubyInstaller UCRT), each repository's own bundle; `bgraph-eval rbdyn t2|guard|replay`.

**Hybrid mutation** on the Ruby mutation set (rack, dry-types, rake at their T2 commits; the oracle ran every test file
alone on each mutant): records made once at R, then every killed mutant selected statically and with the layer on.

| | rack (Minitest) | dry-types (RSpec, Zeitwerk) | rake (test-unit) |
|---|---|---|---|
| Recording (every test file, 6 at a time) | 40 files in 8 s; 33 complete and passed (6 files already fail at R here, 1 runs no test) | 35 files in 13 s; 35 | 46 files in 41–49 s; 44 (2 start a non-Ruby process) |
| Killed mutants / narrowed / refused by a guard / every unit kept | 70 / 63 / 7 / 0 | 60 / 42 / 9 / 9 | 58 / 47 / 7 / 4 |
| Refusals | 6 class-level code, 1 head that does not compile (compile check) | 9 class-level code | 7 class-level code |
| Red test files (summed over the mutants) / **violations** | 268 / **0** | 511 / **0** | 326 / **0** |
| Median selected / test files, static → hybrid | 0.975 → 0.175 | 1.000 → 0.186 | 1.000 → 0.120 |
| Mean files removed per narrowed mutant | 29.1 | 28.6 | 40.0 |

**Guards over 500 first-parent commits** (no records: the selection guard, then the compile check), counting the commits
whose changed files are all `.rb`:

| | rack | dry-types | rake | rubocop | jekyll | asciidoctor |
|---|---|---|---|---|---|---|
| `.rb`-only commits | 190 | 98 | 137 | 15 | 33 | 142 |
| Accepted (of which changing library code) | 102 (73) | 32 (14) | 81 (51) | 11 (7) | 24 (17) | 123 (66) |
| Share accepted | 0.54 | 0.33 | 0.59 | 0.73 | 0.73 | 0.87 |

Almost every refusal is class- or module-level code (constants, DSL calls, `attr_*`, signatures): 82 of 88 on rack, 64
of 66 on dry-types, 54 of 56 on rake. The others: additions and deletions, mode changes, magic comments, and two rack
heads whose parse-time warnings differ from the base; on asciidoctor, 18 of 19 are class-level code and 1 a removal
outside method bodies. A first run refused 35 more asciidoctor commits on constructs the guard did not yet follow (a
setter defined without parentheses, `def title= title`, and a lexer line-count error after the character literal `?\t`,
which the compile check caught): both were refusals, never a wrong body, and both are fixed.

**Replay** (rack and dry-types, the 20 most recent guard-accepted commits before R; fresh records at each parent, the
selection parent→commit, and every removed test file run alone at the commit with the runner adapter's command; a bundle
install at each checkout, so older commits get the gems they declare):

| | rack | dry-types |
|---|---|---|
| Commits replayed / narrowed | 20 / 9 | 17 / 4 (3 more could not install their bundle) |
| Removed test files run at their commit / **misses** | 266 / **0** | 129 / **0** |
| Median selected / test files, static → hybrid | 0.975 → 0.150 | 1.000 → 0.200 |

The commits that were not narrowed changed only test files (the selection is already those files), test support every
file loads (`test/helper.rb`, `spec/support/*.rb`, `spec_helper.rb`), or a method every file runs; on two dry-types
commits no record was usable (the suite does not start at those commits in this environment), so nothing was removed.

## 11. PHP: per-test-file narrowing

The PHP layer (`ecosystems = ["php"]`, off by default) narrows **precise** units, like the class layers of
[9](#9-jvm-and-net-per-test-class-narrowing): the static PHP unit is the whole Composer / PHPUnit project
([PHP](ecosystems/php.md)), selected whole on every change, and the layer runs only some of its test files. Composer
loads classes lazily, so a test file run alone includes a small part of the project, and PHP copies nothing from one file
into another at compile time: a file modified in place that a test file's processes never included, read, stat'ed or
listed cannot change that test file's run. File-level records are therefore sound on their own; a function-level
refinement removes more when every change lies inside function bodies. Sections [3](#3-records) and
[6](#6-output-and-tooling) apply with the changes below; this section replaces [1](#1-which-units-can-be-narrowed),
[2](#2-when-narrowing-is-allowed), [4](#4-python-collector) and [5](#5-environment-fingerprint) for PHP. The
implementation is `internal/dynamic/phpdyn`.

### 11.1 What is narrowed

A selected PHP unit U (runner PHPUnit or Pest, not a Composer-script suite, with a PHPUnit XML configuration) runs only
the test files K(U):

```text
K(U) = { f ∈ Files(U) : f changed  OR  no usable record(f)  OR  record(f) keeps f for a changed file (11.2) }
```

- Sub-unit ID `<unit ID>#<repo-relative test file>`, for example `.::php#tests/Monolog/LoggerTest.php`. PHPUnit and Pest
  both run a test file given as a positional operand, and a file is what is recorded in isolation.
- `Files(U)` comes from the **file-list record** of U ([11.3](#113-records)). It is usable only when it is complete, made
  in the current environment, every dependency is unchanged at the base, its runner accepts several test operands
  (PHPUnit 10 or later, Pest 2 or later), and the base has exactly the tracked files of the configuration's test
  locations that it recorded: a test file added or removed since the recording would otherwise be missed.
- A unit in `always_run` (previously failed) is not narrowed; a test file named there by its sub-unit ID (`--failed
  '.::php#tests/LoggerTest.php'`, the form `narrowed` lists) always runs.
- The unit stays selected with `class_filter` and `classes` (the kept test files, sorted); removed test files are
  `narrowed` entries `<unit>#<file>` and `index_stats.narrowed_test_files` counts them. A unit with no kept test file stays
  selected with an empty `classes` list, and the run plan has no command for it. A `full` selection is never narrowed.
- Kept units get a `dynamic` note (`PHP layer: 7 of 98 test files run`, or why the whole unit runs).

### 11.2 Guards

Per selection; any refusal keeps the static selection with a `dynamic_skipped` warning naming the file and the reason, and
the reason in the `dynamic` note of every PHP unit the layer would have considered.

1. The selection is not `full`, no widening is global or `full`, and no widening comes from the PHP ecosystem (a Composer
   manifest, lockfile, installed dependency or test configuration change).
2. Every changed file has status `M` with an unchanged regular-file mode, is not a symbolic link nor read through one, is
   not in the global table, not claimed by an ecosystem (`composer.json`, `composer.lock`, PHPUnit XML, `Pest.php`, files
   of a vendor directory), and not named by a `[[config]]`, `[[dynamic]]` or `[[rule]]`.
3. Each changed file is then one of:
   - **PHP code**: an extension the PHP scanner reads (`.php`, `.phpt`, `.inc`, `.phtml`...) with the role source or test
     at base and head. It is judged at **file level**: a test file is kept when its record lists it among the files its
     processes included, read, stat'ed or listed (any test file that included a changed test file is kept too, and the
     changed test file itself always runs);
   - **documentation**: a documentation or license-style file, as in [2](#2-when-narrowing-is-allowed), except that the
     PHP analysis may own it (the data role and an ownership edge, which every file of a project has) and graph edges do
     not matter: the collector observes every read, include, stat and listing, as in the JVM variant
     ([9.9](#99-decisions-and-implementation), decision 3). No other ecosystem may give it a role. A test file whose
     record read it is kept.

   Anything else refuses: data and fixture files, templates without a PHP role, JSON and YAML, CI files, additions,
   deletions and renames.
4. **Function-level refinement** (never a refusal: a file it cannot judge stays at file level). It applies to a changed
   `.php` file without the test role. Base and head are read with `internal/scan/php`'s full tokenizer (strings,
   interpolation, heredoc and nowdoc, comments, `#[` attributes, `?>` and inline HTML, `__halt_compiler`); a file it cannot
   read with certainty (a short open tag, an unterminated literal) stays at file level. A **body** is the lines strictly
   inside an outermost named function or method of a class, interface, trait or enum declared at file or namespace level,
   unconditionally: after the line of its opening brace and before the line of its closing brace. Every token that does
   not start on a body line (plain comments dropped; doc comments, attributes and inline HTML kept) must be identical at
   base and head; the bodies are paired in order, and each pair whose tokens differ is a changed function, identified by
   its base span (the line of `function` to the line of the closing brace). Consequently:
   - accepted: changes inside a method or function body, including closures, arrow functions and anonymous classes inside
     it; changes to plain comments, blank lines and white space anywhere;
   - file level: any change to a signature, a return type, an attribute, a doc comment outside a body (read by reflection:
     PHPUnit metadata, annotations), class constants, properties and property hooks, trait uses, enum cases, `namespace`,
     `use`, `declare` and other file-level statements; a function declared conditionally (inside an `if` block, or any
     file with alternative control syntax outside function bodies), a closure or anonymous class outside a named body, a
     one-line function, and a changed function that declares a named function or class inside its body.
5. **Tokenizer cross-check**: with the configured PHP (`[dynamic_layer] php`, `--php`, `Options.PHP`, default `php` on
   PATH), base and head of every file the refinement accepted must pass `php -l` with every diagnostic on
   (`error_reporting=-1`) and emit the same compile-time diagnostics (messages compared without line numbers: PHP emits
   a deprecation or warning of any function body when it compiles the file, whether or not the function runs, and a
   suite may turn it into a failure), and PHP's own tokenizer
   (`PhpToken::tokenize` with `TOKEN_PARSE`) must find, at base and head, exactly the named functions with a body (start
   and end lines, at any depth) that the guard found. Any difference or failure puts the file back at file level.
6. **Per test file**, for a changed file c the refinement accepted, a test file f whose record lists c is kept when any
   of these holds:
   1. f read, stat'ed or listed c as data;
   2. f included c but its record has no line table for c (included before the collector started);
   3. a changed function's base span contains a line Xdebug saw executed in f's line table for c;
   4. a changed function's span contains no instrumentable line in f's table (a function defined by `eval`, excluded from
      coverage, a coverage gap: the change cannot be judged);
   5. **line shift**: some hunk of the line diff of c (comment and blank-line hunks included) has a different number of
      base and head lines, and f executed a line of c at or after the start of the first such hunk (`__LINE__`, exception
      lines and backtraces would differ; a later hunk may move the lines back, but every line after the first unbalanced
      hunk counts as moved).

   Otherwise f is removed (only comments or white space changed, or none of the changed functions ran).

### 11.3 Records

Collector ID `php-xdebug-1`; store `<state dir>/dynamic/php.jsonl`; import, export and `bgraph dynamic status` as for the
other layers. Two optional record fields serve the layer (older store lines decode unchanged):

- **File-list record**, one per project unit (unit ID `<dir>::php`): `classes` are the test files the configured test
  suites map to, listed with the project's own PHPUnit: its XML configuration loader and file iterator, exactly as
  PHPUnit's test-suite mapper does (default test suite, directories with prefix, suffix and `phpVersion`, files,
  excludes), without loading the test files (`--list-test-files` runs data providers, which may need extensions or
  services the listing does not). Pest uses the same configuration. `runner` is `phpunit@<version>` or `pest@<version>`
  of the installed package. `deps` are the configuration files (the XML and `Pest.php` files), the listed files and every
  tracked file under the configuration's test locations (each `<directory>` and `<file>` of every test suite; the whole
  project when one cannot be resolved statically: wildcards, placeholders, paths outside the repository). A listing
  failure, a listed file that is not tracked or lies outside those locations, or a listed test file that cannot be run
  alone makes the list incomplete: the unit is not narrowed.
- **File record**, one per listed test file (unit ID `<dir>::php#<file>`): `deps` are every tracked repository file the
  test file's processes included (`get_included_files()`), opened, stat'ed, or found by listing a directory (every tracked
  file below it), with the blob OIDs of the working tree at `HEAD`. The test file itself must be among the included files
  (canary). `reads` are the dependencies read, written, stat'ed or listed rather than only included. `line_cov` maps each
  included file to `"<executed lines>|<instrumentable lines not executed>"` as Xdebug reports them (`1` and `-1`; dead
  code is not instrumentable), merged over the processes of the test file; a file included in a process without a line
  table for it has none.
- **Pass** = exit code 0 and at least one test ran (from the runner's summary). A test file that fails alone is recorded
  with `pass: false` and never removed.

### 11.4 Collector

`bgraph record --eco php [--units GLOB] [--jobs N] [--timeout D] [--php EXE]` first lists each project's test files, then
runs each test file in a process tree of its own, from the project directory, as the runner adapter runs a narrowed unit
with one operand: `php <bin-dir>/phpunit --configuration <xml> --no-coverage --do-not-cache-result --cache-directory <tmp>
--no-logging --colors=never <file>` (Pest the same, with `--test-directory` when the adapter passes one). `--units` matches
project unit IDs or test-file sub-unit IDs. `--jobs` defaults to half the CPUs; a test file that times out has its whole
process tree killed.

The PHP that records must load Xdebug 3 and have no `auto_prepend_file` (the collector would replace it). The collector,
embedded in the binary, is written to a temporary directory with an ini file (`auto_prepend_file=<collector>`,
`xdebug.mode=coverage,develop`); `PHP_INI_SCAN_DIR` is set to that directory followed by the user's value (or PHP's
compiled scan directory), and `XDEBUG_MODE=coverage,develop`, `COLUMNS=120` and `LINES=50` are set (symfony/console
otherwise starts `stty`). Each test file also gets an empty temporary directory of its own (`TMPDIR`, `TEMP`, `TMP`,
`sys_temp_dir` through a second ini file, `XDG_CACHE_HOME`), removed afterwards, so that a cache one test file generates
there (a compiled container, a kernel cache, a configuration cache) cannot stand in, for another test file, for the
repository files it was generated from. Child PHP processes inherit all of it, so the collector runs first in every PHP
process of the tree. In each process it:

- restricts Xdebug's coverage filter to the repository without its Composer vendor directories and starts line coverage
  (unused and dead code included) before anything else, and opens an output buffer of its own; PHP ends output buffering
  after the shutdown functions and after every object destructor, and the buffer's final call writes the line tables of
  repository files and `get_included_files()` to `$BGRAPH_PHP_OUT/<pid>-<random>.json`, so code that destructors run at
  shutdown is observed (when the tests end that buffer earlier, the record is incomplete);
- replaces the `file://` stream wrapper by a proxy that logs every repository path opened (include, read, write), stat'ed
  or listed, then performs the operation with the built-in wrapper. Stats and listings made by the runner's own package
  (`vendor/phpunit/phpunit/`, `vendor/pestphp/pest/`) or by Composer's `ClassLoader.php` are not dependencies: they only
  decide which files exist, which additions, deletions and renames change, and those are refused. Reads of the runner's
  configuration files are dependencies. At shutdown a probe checks that the proxy is still the `file://` wrapper;
- monitors, with Xdebug's function monitor, `proc_open`, `exec`, `shell_exec`, `system`, `passthru`, `popen`, `mail`,
  `pcntl_fork`, `pcntl_exec`, `dl`, `FFI::cdef`, `FFI::load`, `FFI::scope`; `xdebug_start_code_coverage`,
  `xdebug_stop_code_coverage`, `xdebug_set_filter`, `xdebug_start_function_monitor`, `xdebug_stop_function_monitor` and
  the `pcov` functions (another coverage user); and `php_strip_whitespace`, `highlight_file` and `show_source`, which read
  a file without the `file://` wrapper (allowed only from the runner's own package).

Attribution: paths are resolved to their real location (a package a Composer path repository installed as a symbolic
link from the vendor directory is read from repository files, which are dependencies), then made repository-relative
(outside the repository and inside a vendor directory, `.git` or `node_modules`: the environment's); a tracked file is a
dependency; a path that does not exist is dropped (additions are refused); an untracked repository file is ignored when
the run created it (its first event in the process is a write), otherwise the record is incomplete. Outside the
repository, the collector reports the files a process wrote (content, not directories) and the files it read or
included, outside its own temporary directory.

The record is **incomplete** when: a process is started by anything other than the runner's own package (test code,
libraries, `shell_exec` included); a process the runner started (PHPUnit's process isolation) wrote no output, or was
not a direct child (a shell or wrapper in between), or the number of outputs differs from the launches; more than one
process wrote output as the test process; the process forks, replaces itself, loads an extension with `dl` or calls FFI;
another coverage user is active (`pcov.enabled`, coverage started before the collector, a monitored coverage, filter or
monitor call by the tests); a file is read by `php_strip_whitespace`, `highlight_file` or `show_source`; the `file://`
proxy was replaced or removed; the collector could not install itself; a process wrote no output (a crash, `exit` in a
destructor); an untracked repository file that existed before the run was included, read or stat'ed; the process wrote a
file outside the repository (or into a vendor directory) and its own temporary directory; it read or included a file
outside the repository that another test file wrote during the same recording, or the recording was interrupted (a test
file that did not run may write it; a record kept by `--resume` while a test file of the recording wrote such a file and
not run again is stored with the same reason, and `--resume` runs it again); it read or included a file of a vendor
directory modified after that directory's `composer/installed.json` (a cache written there, outside Composer's own
`composer/` metadata); the test file was not included (canary); the runner's summary is missing or reports no test; the
run timed out.

### 11.5 Environment fingerprint

Per project unit: `sha256` of the collector ID; OS and architecture; the configured PHP's `PHP_VERSION`, `PHP_OS`,
machine, loaded extensions and Zend extensions with their versions, Xdebug's version, and the ini values
`zend.assertions`, `error_reporting`, `memory_limit`, `precision`, `serialize_precision`, `date.timezone`,
`default_charset`, `opcache.enable_cli`, `auto_prepend_file`, `auto_append_file`, `include_path`, `short_open_tag`,
`pcov.enabled` (probed once from an empty directory with Xdebug off, cached by executable path and modification time);
the variables `PHPRC`, `PHP_INI_SCAN_DIR`, `APP_ENV`, `APP_DEBUG`, `COMPOSER_RUNTIME_ENV`, `COMPOSER_VENDOR_DIR` and
every `SYMFONY_*` variable; and the installed dependency state of the unit's vendor directory **on disk**:
`composer/installed.json` (required) and `installed.php` and Composer's autoload files. A package installed from a
Composer path repository as a copy rather than a symbolic link (`"symlink": false`) has no fingerprint: its copy changes
only when Composer mirrors it again. A unit whose runner is not installed in a vendor directory has no fingerprint and
is not narrowed. The PHP that selects is also needed for the cross-check of [11.2](#112-guards); without one nothing is
narrowed.

### 11.6 Running a narrowed selection

`bgraph command` runs a narrowed unit with the same command as the whole unit plus its kept test files as positional
operands (relative to the project directory, `./`-prefixed when one starts with `-`):

```console
$ bgraph command --base HEAD --dynamic
# scope: graph
vendor/bin/phpunit --configuration phpunit.xml.dist tests/Monolog/Formatter/LineFormatterTest.php tests/Monolog/SignalHandlerTest.php
```

A unit with no kept test file gets no command (a note says so). When the operands would make the command longer than the
command-line limit, the unit runs whole with a note. Test files that share state through static properties or the order
they run in may behave differently in a narrowed run than in the whole suite (false alarms, not misses: test files that
fail alone are never removed).

### 11.7 Residual risks (accepted)

- A cache outside the repository, its vendor directories and the per-test-file temporary directory (under `HOME` but not
  `XDG_CACHE_HOME`, for example) that an earlier run wrote and the recorded test file only reads: the record lists the
  cache, not the repository files it came from. Writes there during the recording make records incomplete.
- Files PHP touches without the `file://` wrapper: `glob()`, `realpath()` and existence through the include path resolver
  only tell whether a path exists (changed only by additions and deletions, which are refused); native extensions reading
  files themselves; a destructor or late shutdown function that ends the collector's output buffer (later code is not
  observed).
- Code that runs only through a test file's interaction with others in one process (global state, static caches) is
  not observed in the isolated recording, as for the static layer.
- Xdebug's develop mode changes `var_dump` and error output: a test that depends on them may fail while recorded and is
  then never removed.
- Listings by packages the runner depends on (phpunit/php-file-iterator under Pest, for example) are dependencies: changes
  to any file of the listed test directories keep every test file whose process made the listing.

### 11.8 Evaluation

Docker (Linux), PHP 8.3, Xdebug 3.5, each repository's own Composer install; `bgraph-eval phpdyn t2|guard|replay`. The
oracle is the JUnit report of the whole suite per test file, never the collector.

**Hybrid mutation**: records made once at R, then every killed mutant selected statically and with the layer on. A
violation is a test file red on the mutant (and not at R) that the hybrid selection does not run.

| | php-option | collection | pest-plugin-arch (Pest) | monolog |
|---|---|---|---|---|
| Test files / complete records | 5 / 5 | 12 / 11 | 49 / 20 | 98 / 93 |
| Recording / whole suite | 0.2 s / 0.2 s | 6.3 s / 2.4 s | 3.3 s / 1.3 s | 11.0 s / 18.6 s |
| Killed mutants / narrowed / refused / every file kept | 9 / 8 / 0 / 1 | 12 / 12 / 0 / 0 | 12 / 12 / 0 / 0 | 80 / 80 / 0 / 0 |
| **Violations** | **0** | **0** | **0** | **0** |
| Median test files run, static → hybrid | 1.000 → 0.200 | 1.000 → 0.167 | 1.000 → 0.918 | 1.000 → 0.071 |
| Same, function-level refinement off | 1.000 | 0.333 | 0.969 | 0.082 |

On pest-plugin-arch, 29 of the listed files under `tests/` are fixtures that contain no test (their records are
incomplete), and Pest's file iterator makes the test directory a dependency of every record.

**Guard over 500 first-parent commits** (no records):

| | monolog | dbal | Carbon | PHP-Parser | composer |
|---|---|---|---|---|---|
| Full selection / refused / accepted | 77 / 81 / 339 | 89 / 188 / 213 | 90 / 68 / 341 | 37 / 217 / 246 | 74 / 128 / 298 |
| Share accepted | 0.68 | 0.43 | 0.68 | 0.49 | 0.60 |
| Accepted with every changed source file at function level / mixed / file level / tests and docs only | 105 / 19 / 113 / 102 | 34 / 60 / 93 / 26 | 67 / 29 / 107 / 138 | 53 / 14 / 95 / 84 | 108 / 36 / 87 / 67 |

Refusals: CI files (a full selection), file additions, manifest and lockfile changes, and non-PHP files with no
documentation role (`.dist`, `.neon`, PHP-Parser's `.test` fixtures and `.y` grammar). Source files stay at file level
almost only for changes outside function bodies.

**Replay** of 150 first-parent commits, with fresh records at each parent for the commits the guard accepts, and every
removed test file run at the commit:

| | monolog | dbal |
|---|---|---|
| Full / refused / accepted | 37 / 20 / 93 | 37 / 38 / 72 |
| Narrowed (at function level) | 93 (46) | 72 (13) |
| Removed test files run at the commit / **misses** | 7,610 / **0** | 12,255 / **0** |
| Hybrid differing from static where nothing is narrowed | 0 | 0 |
| Median test files run, static → hybrid | 1.000 → 0.076 | 1.000 → 0.103 |
| Complete records | 94.6 % | 99.2 % |

Incomplete records are test files that start processes (Git and Mercurial processors, `exec`) or write outside the
repository. Recording costs about 1.1× (monolog) to 2.5× (dbal) running the test files alone without the collector.

## 12. Go: per-test-function narrowing

The static Go unit is the package ([Go](ecosystems/go.md)), and its import graph is exact, so the static layer never
selects a package that does not compile a changed file. Precision is lost in two other places: a package that imports a
changed package but never runs the changed function (every package of hcl imports `hclsyntax`), and the test functions
of a selected package that never run it. The Go layer removes both with one record kind, Go coverage per top-level test
function. Go's `-cover` rewrites the source before compiling, so cross-package inlining cannot hide a callee; methods
called through interfaces, generic instantiations, closures and `init` functions are counted.

**Compilation is never narrowed.** A narrowed package still runs `go test`: with a `-run` filter of the kept functions,
or `-run '^$'` (build, the vet checks `go test` runs, `TestMain` and `init`, no test) when none is kept. A head that does
not type-check fails wherever it would have, so the guards need no type checker.

### 12.1 What is narrowed

A sub-unit is a top-level test function as `-test.list '.*'` prints it: `Test*`, `Example*` and `Fuzz*` (its seed corpus;
benchmarks do not run under `go test`). ID `go:<dir>#<Name>`, for example `go:hclsyntax#TestParseConfig`. Subtests are
not split.

A selected Go unit (not a whole-suite unit) with a usable package list record (12.3) runs only its kept functions. A
test function is removed if and only if:

- its package is not previously failed or `always_run`, not a `[[rule]]` target, has no changed test file, and was not
  reached by a static edge the records cannot judge (below);
- it has a usable function record (complete, passed, current environment and collector, every dependency's blob
  unchanged at the base, the same package file sets at the base);
- for every changed file, its record does not keep it (12.2, rule 4).

The package stays in `tests` with `class_filter` and the kept names in `classes`; removed functions are listed in
`narrowed` as `go:<dir>#<Name>`. A `full` selection is never narrowed.

A package is kept whole (no filter) when:

- one of its `_test.go` files changed: coverage does not instrument test files, so a changed helper cannot be judged;
- the static selection reached it through an edge other than an import, the structural edges of the Go analysis
  (package file, the test binary compiling its package, module and module-level files), a package a test may build or a
  program it may run (a real build or run starts a process, which makes the record incomplete): fixture data,
  `//go:embed`, directory patterns, cgo, edges of other ecosystems. These are the cases where a test reads a changed
  file as data;
- one of its test files, at base or head, may read the package's own Go sources: it imports `go/parser`, `go/ast`,
  `go/doc`, `go/build`, `go/format`, `go/types`, `golang.org/x/tools/go/packages` or `golang.org/x/tools/go/analysis…`,
  or `go/token` with `go/printer`, or has a string literal `.`, `./`, a `*.go` glob without a slash, or the name of a `.go`
  file of its own directory; or it does not parse.

### 12.2 Guards

Per selection; a refusal keeps the static selection, with a `dynamic_skipped` warning and the reason in the `dynamic`
note of every Go unit the layer would have considered.

1. The selection is not `full` and has no widening at all (a manifest, lockfile, `go.work`, vendor or global change
   widens, and a widened selection is never narrowed).
2. Every changed file has status `M` with an unchanged regular-file mode, is not a symbolic link nor read through one,
   is not in the global table, not claimed by an ecosystem, and not named by a `[[config]]`, `[[dynamic]]` or `[[rule]]`.
3. Each changed file is then one of:
   - **Go source**: a `.go` file with the source role at base and head, not under `testdata/`, `vendor/` or a directory
     starting with `.` or `_`, passing the body guard (4);
   - **Go test file**: a `_test.go` file with the test role at base and head; its package is kept whole;
   - **documentation**: as in [2](#2-when-narrowing-is-allowed); a function whose record depends on it (an embedded
     file) is kept.

   Anything else refuses: assembly, C and header files, `.syso`, data and testdata files, Go files under `testdata`
   (programs a test builds), additions, deletions and renames.
4. **Body guard** (`go/parser` at base and head; a parse error refuses). It refuses a cgo file (`import "C"`), a
   generated file (`// Code generated … DO NOT EDIT.`), a `//line` directive anywhere in the file, and a change to the
   text before the package clause other than plain comments: its directive lines (`//go:build`, `//go:generate`…) must be
   identical, and a header with a `+build` line or a block comment must be identical byte for byte (the blank line that
   ends `+build` constraints matters). The **skeleton** of a file is its token sequence with every function body replaced
   by a placeholder and plain comments dropped, directive comments (`//go:`, `//line`, `//export`, `// +build`,
   `//extern`, `//sys`) kept; skeletons must be identical. Bodies are paired in order (same receiver type and name); each
   pair whose tokens differ is a **changed function**, identified by its base span (the line of `func` to the line of its
   closing brace). Consequently:
   - accepted: changes inside a function or method body (closures, local types and constants included), `init` bodies,
     and comments anywhere;
   - refused: signatures, receivers, type parameters, constants, variables and their initializers (closures in
     package-level variables included), types and struct tags, imports, and every directive (`//go:embed`,
     `//go:linkname`, `//go:noinline`…).

   Per test function, for a changed Go source file `c`, the function is kept when:
   1. its record compiled `c` but has no coverage table for it (a build constraint excluded it, or a `//line` name);
   2. a changed function's base span contains a line it executed;
   3. a changed function's span contains no instrumentable line in its table (the change cannot be judged);
   4. **line shift**: some hunk of `c` (comment and blank-line hunks included) has a different number of base and head
      lines, and it executed a line of `c` at or after the first such hunk (`runtime.Caller`, panics and log lines with
      file positions would differ). An approximate diff (edit distance over 1,000) counts as a shift from its first line.

   A changed file the record lists only as data (not compiled into its binary) never keeps a function through coverage.

### 12.3 Records

Collector ID `go-cover-2`. Two record kinds, in `<state dir>/dynamic/go.jsonl`:

- **Package list** (`go:<dir>`): `classes` = the names `-test.list '.*'` prints; deps = every tracked file under the
  package directory, recursively. Usable when its deps are unchanged at the base and the base has exactly the same set of
  `_test.go` files in that directory (an added test file can add a function). An empty list (only `TestMain`, nothing
  runnable on this platform) is never narrowed.
- **Function** (`go:<dir>#<Name>`): deps = every tracked file compiled into the test binary (the in-repository packages of
  `go list -deps -test`), every tracked file under the package directory, the targets of the unit's non-import static
  edges, and the module's `go.mod`, `go.sum`, the `go.work` in effect and `vendor/modules.txt`, with their blob OIDs;
  files that are not compiled into the binary are also listed in `reads`. `dirs` lists the repository package
  directories of the build closure: a non-test `.go` file at the base in one of them that the record does not list makes
  the record unusable (a new file can add an `init`, a method satisfying an interface, a package variable). `line_cov`
  (as PHP, [11.3](#113-records)): per compiled `.go` file with coverage blocks, the executed and the instrumentable but
  not executed line ranges.

Store, import, export and `bgraph dynamic status` are as for the other layers.

### 12.4 Collector

`bgraph record --eco go [--units GLOB] [--jobs N] [--timeout D] [--go EXE]` builds, per package unit, one test binary
from the module directory:

```text
go test -c -cover -covermode=atomic -coverpkg=<the repository's packages of the module and of its go.work>,os,syscall -o <tmp> <package>
```

then runs each listed function in a process of its own, from the package directory as `go test` does:
`<binary> -test.run '^<Name>$' -test.count=1 -test.v -test.gocoverdir=<dir> -test.timeout=<timeout>`, with `GOCOVERDIR`
set and `GOROOT/bin` first on `PATH`, and converts the counters with `go tool covdata textfmt`. The process tree is
killed on timeout. `--jobs` defaults to half the CPUs. `GOFLAGS` applies to the build (set build tags there); `-cover`,
`-covermode` or `-coverpkg` in `GOFLAGS` or `--build-args` refuse the recording. Records made with `--build-args` are
not used at selection time, which does not know them.

**Processes.** Every instrumented process (the test binary re-executed as a helper process, a common Go pattern) writes
its own counter file into `GOCOVERDIR`. `os` and `syscall` are instrumented so that the atomic counter of the first block
of `syscall.StartProcess` (Windows) or `syscall.forkExec` (Unix) counts every process the test started, through
`os/exec`, `os.StartProcess` or `syscall.ForkExec`. More processes started than instrumented counter files (beyond the
test's own) makes the record incomplete: the test ran a program coverage does not see (`go build`, `go run`, a shell, a
tool).

A record is **incomplete** when: a process was not observed; the test was skipped (`t.Skip` during recording proves
nothing about the run that matters); the test did not run, timed out or crashed without a counter file; the counters
cannot be converted; a covered file maps to no tracked repository file, or is not among the compiled files (except names
given by `//line` directives in a binary that contains them); a dependency cannot be hashed; the build depends on a
module or `go.work` outside the repository and the module cache; the package's own test files are not among the
dependencies (canary). A function that fails alone gets `pass = false` and is never removed. A package whose test binary
does not build gets no record (a warning).

### 12.5 Environment fingerprint

`sha256` of: the collector ID; `go env` of the configured Go (`[dynamic_layer] go`, `--go`, `Options.Go`, default `go`
on PATH; cached by executable path and modification time): `GOVERSION`, `GOOS`, `GOARCH` and its level variables
(`GOAMD64`, `GOARM64`…), `CGO_ENABLED`, `GOEXPERIMENT`, `GOFLAGS`, `GOFIPS140`, `GOROOT`, and with cgo `CC`, `CXX`,
`CGO_*FLAGS` and `PKG_CONFIG`; and the variables `GOFLAGS`, `GOEXPERIMENT`, `GODEBUG`, `CGO_ENABLED`, `GOOS`, `GOARCH`,
`GOWORK`, `GO111MODULE`, `GOTOOLCHAIN`, `GOFIPS140`. At record time the recording's own environment is used, the same one
the build and the tests get. Module dependencies are in each record's deps (`go.mod`, `go.sum`), and changes to them are
refused anyway.

### 12.6 Running a narrowed selection

`bgraph command` runs each narrowed package in a `go test` command of its own, from its module directory:
`go test -run '^(TestA|TestB)$' ./<dir>`, or `-run '^$'` when no function is kept. Unfiltered packages keep the batched
command. A filter that would exceed the command-line limit runs the package whole. `bgraph audit` does not count a
package-level failure (`(package failed)`: build, vet, `TestMain`, `init`) of a narrowed package as a removed test.

### 12.7 Residual risks (accepted)

- Process starts that bypass `syscall` (cgo `system()`, `golang.org/x/sys/windows.CreateProcess`, a raw clone), and
  programs that run without a process start: a test talking to a daemon over a socket (testcontainers, the Docker
  daemon) runs code coverage never sees.
- Data reads through computed paths (`os.ReadFile(filepath.Join(root, …))`, walking the repository) that neither the
  graph nor the own-sources check sees.
- `runtime.FuncForPC(…).FileLine` and other source positions of functions the test never calls: the line-shift rule
  looks at executed lines only.
- The recording runs with `-test.v`, so `testing.Verbose()` is true while recording and false in a plain `go test`.
- Records are per function in a fresh process: a removed function whose outcome depends on global state that a kept
  function leaves behind in a whole-package run is not seen (as in every layer).

### 12.8 Evaluation

Windows 11, the Go each repository requires (1.25.1, 1.26.0, 1.26.8) with `GOTOOLCHAIN=local` at record and select time;
`bgraph-eval godyn t2|guard|replay`. The oracle is `go test -json` of the whole package, never the collector.

**Hybrid mutation**: records made once at R, every killed mutant selected statically and with the layer on. A violation
is a red package missing, or a red top-level test of a kept package not kept.

| | hcl | prometheus/common | connect-go |
|---|---|---|---|
| Packages / test functions | 18 / 169 | 10 / 211 | 10 / 239 |
| Complete records / recorded | 186 / 187 | 220 / 221 | 241 / 249 |
| Recording / whole suite (warm build cache) | 17 s / 3.9 s | 14 s / 5.9 s | 84 s / 51 s |
| Killed mutants / narrowed / refused / every function kept | 20 / 16 / 1 / 3 | 20 / 17 / 0 / 3 | 20 / 15 / 0 / 5 |
| **Violations** | **0** | **0** | **0** |
| Test functions run, static → hybrid (sum) | 1,073 → 629 (−42 %) | 1,508 → 284 (−82 %) | 2,304 → 2,205 (−5 %) |

connect-go's tests are a few large functions with subtests that almost all run the changed code, and the tests of
`cmd/connect-go-v2-migrate` read their own sources (kept whole).

**Guard over 500 first-parent commits** (no records; afero has 345):

| | hcl | prometheus/common | connect-go | chi | afero |
|---|---|---|---|---|---|
| Full selection / nothing selected / refused / accepted | 165 / 151 / 106 / 78 | 95 / 25 / 323 / 57 | 74 / 74 / 257 / 95 | 246 / 86 / 94 / 74 | 196 / 42 / 67 / 39 |
| Accepted / commits that change a `.go` file | 27 % | 23 % | 26 % | 20 % | 18 % |

Full selections (a CI file or `.go-version` changed with the code) are a third to a half of all commits. Most refusals
are declarations outside function bodies and, on prometheus/common, `go.mod` / `go.sum` updates. This run predates the
relaxation of the header check to directive lines, which refused 2–9 more commits per repository (copyright and package
documentation edits).

**Replay** of the 150 most recent first-parent commits plus every other accepted commit of the last 500, with fresh
records at the parent of each accepted commit and every removed function run at the commit:

| | hcl | prometheus/common |
|---|---|---|
| Accepted and replayed with records | 78 | 55 |
| Removed functions run at the commit / **misses** | 2,588 / **0** | 397 / **0** |
| Hybrid differing from static where nothing is narrowed | 0 | 0 |
| Complete records | 99.5 % | 99.0 % |
| Test functions run, accepted commits | −41.5 % | −20.8 % |
| Test functions run, the 150-commit window | −13.4 % | −0.5 % |

On hcl, 45 removed functions of one commit had no verdict: that commit does not compile, which the compile-only run of
the narrowed packages reports. Two prometheus/common parents could not be checked out on a case-insensitive file system.
The layer narrows strongly where the guard accepts, but the guard accepts too few commits for the default-on gate
(≥ 15 % fewer tests over all replayed commits); it stays off by default.

## 13. Rust: per-test-function narrowing

The static Rust unit is the Cargo target ([Rust](ecosystems/rust.md)). Inside a crate or workspace, changing one concrete
function body selects the whole target and every downstream target that links it. The Rust dynamic layer (**off by default**,
enabled via `[dynamic_layer] ecosystems = ["rust"]` or `--dynamic`) narrows selected `lib`, `bin` and integration `test`
targets to the individual test functions whose LLVM source-based coverage (`-C instrument-coverage`) executed a changed
function.

**Compilation is never narrowed.** A narrowed target still runs `cargo test`: with `-- --exact <name>...` for the kept
functions, or `--no-run` when none is kept, so type, borrow-checker and trait errors still fail wherever they would have.

### 13.1 What is narrowed

A sub-unit is a test function as `<test-binary> --list --format=terse` prints it (`<name>: test`), with ID
`<unit ID>#<name>` (for example `crates/core::lib#math::tests::adds`, `crates/app::test:api#roundtrip`). Only Cargo
targets of kind `lib`, `bin` and `test` are narrowed; `doc`, `bench` and `example` targets stay whole (doc-tests compile
ephemeral crates from comments and benchmarks commonly use custom harnesses).

A selected narrowable target with a usable test-list record (13.3) runs only its kept functions. A test function is removed
if and only if:

- its target is not previously failed or `always_run`, not a `[[rule]]` target, has no changed test-only `.rs` file in its
  package, and was not reached through an edge the records cannot judge (below);
- its package's Rust files do not appear to read the package's own `.rs` sources as data;
- it has a usable function record (complete, passed, current environment and collector, every dependency's blob unchanged at
  the base, the same `.rs` file sets in every compiled directory);
- for every changed file, its record does not keep it (13.2, rule 4).

The target stays in `tests` with `class_filter` and the kept names in `classes`; removed functions are listed in `narrowed`
as `<unit ID>#<name>`. A `full` selection is never narrowed.

A target is kept whole when:

- a test-only `.rs` file (`RoleTest`, such as `tests/*.rs`) in its package changed;
- the static selection reached it through any edge other than `"cargo target"`, `"links the library"` or `"dependency ..."`:
  `include!`/`include_str!`/`include_bytes!`, `build.rs`, `"cargo builds the binaries for it"` (`CARGO_BIN_EXE_*`),
  `automod::dir!`, unknown module trees, unowned package/test files, directory patterns or edges of other ecosystems;
- any `.rs` file in its package references `syn`, `proc_macro` or `proc_macro2`, carries a `*.rs` glob or string literal
  naming a `.rs` file of the package (excluding `#[path = "..."]`), combines filesystem APIs with `"."`, `"./"`, `"src"` or
  `"src/"`, or fails to lex.

### 13.2 Guards

Per selection; any refusal keeps the static selection unchanged with a `dynamic_skipped` warning and a note on every
narrowable Rust unit.

1. The selection is not `full` and has no widening (`Cargo.toml`, `Cargo.lock`, `.cargo/config(.toml)`, `rust-toolchain(.toml)`,
   unresolved `include!` outside the repository and global inputs all widen and refuse).
2. Every changed file has status `M` with an unchanged regular-file mode, is not a symbolic link nor read through one, is
   not a global input, not claimed by an ecosystem, and not named by `[[config]]`, `[[dynamic]]` or `[[rule]]`.
3. Each changed file is one of:
   - **Rust source**: a `.rs` file with `RoleSource` at base and head, not `build.rs` and not under `target/`, `vendor/` or
     a hidden directory, passing the body guard (4);
   - **Rust test file**: a `.rs` file with `RoleTest` at base and head; its package's targets stay whole;
   - **documentation**: an unreferenced documentation or harmless file; a test whose record depends on it is kept.

   Anything else refuses: fixtures, data files, C/assembly sources, manifests, lockfiles, additions, deletions and renames.
4. **Body guard** (lexical Rust skeleton comparison at base and head; any lex or delimiter-balance error refuses). Refuses
   `#![feature(...)]` and proc-macro definitions (`#[proc_macro*]`) anywhere in the file. Doc comments (`///`, `//!`, `/**`,
   `/*!`, which desugar to `#[doc = "..."]` read by proc-macros) and all attributes remain in the skeleton so editing any of
   them refuses. Only bodies of concrete, non-`const`, non-`extern`, non-generic `fn` items (no type/const generic parameters,
   no `impl Trait` parameters or return types, no `where` clauses) at top level, inside plain `mod { ... }` blocks or inside
   concrete `impl` blocks — carrying only safe built-in attributes (`allow`, `warn`, `deny`, `forbid`, `expect`, `must_use`,
   `deprecated`, `cold`, `inline`, `doc`) and free of nested `const`, `static`, `impl`, `trait`, `mod`, `extern`,
   `macro_rules!`, `include*!`, `env!`, `option_env!`, `compile_error!` or inner/outer attributes — may change. Edits inside
   `#[cfg(test)]` modules, `trait` default methods, `const fn`, generics, macros, signatures or declarations change the
   skeleton and refuse.

   Per test function, for a changed Rust source file `c`, the function is kept when:
   1. its binary compiled `c` without coverage data in `line_cov`;
   2. a changed function's base span contains a line it executed;
   3. a changed function's span contains no instrumentable line in its table;
   4. **line shift**: some diff hunk alters the file's line count (or the diff is approximate) and the function executed a
      line at or below the first moved line (`line!()`, `#[track_caller]`, panic locations).

### 13.3 Records

Collector ID `rust-llvm-cov-2`. Two record kinds, in `<state dir>/dynamic/rust.jsonl`:

- **Target list** (`<pkgdir>::<kind>[:<name>]`): `classes` = the test names from `--list --format=terse`; `deps` = compiled
  repository files, every tracked `.rs` file under the package directory, ancestor manifests/lockfiles/Cargo configs and
  non-plain static edge targets. Usable only when every dependency is unchanged and no new `.rs` file was added under the
  package directory at the base.
- **Function** (`<unit>#<name>`): `deps` = compiled repository files (from Cargo JSON artifacts and `.d` dep-info files),
  sibling `.rs` files in compiled directories (`dirs`), package data files and manifests/lockfiles/Cargo configs (files not
  compiled into this target binary are also listed in `reads`); `line_cov` = executed and instrumentable-not-executed line
  ranges per compiled `.rs` file.

### 13.4 Collector

`bgraph record --eco rust [--units GLOB] [--jobs N] [--timeout D] [--cargo EXE] [--resume]` builds one coverage-instrumented
test binary per narrowable target into a temporary `--target-dir` (leaving the repository's `target/` untouched) with
the project's own rustflags plus `-C instrument-coverage` in `CARGO_ENCODED_RUSTFLAGS`. The project's rustflags are the
ones Cargo would use for the same `cargo test`: `CARGO_ENCODED_RUSTFLAGS`, else `RUSTFLAGS`, else every matching
`target.<triple>.rustflags` (joined), else `build.rustflags`, from the `.cargo/config.toml` files of the package directory
and its ancestors and of `CARGO_HOME`, the `CARGO_BUILD_RUSTFLAGS` and `CARGO_TARGET_<TRIPLE>_RUSTFLAGS` variables and
`--config KEY=VALUE` build arguments (arrays joined in Cargo's precedence order). The recording refuses, with the reason,
when they cannot be determined exactly: a `target.'cfg(...)'.rustflags` entry (whether it matches needs the target's
cfg values), a string value merged with other sources, a `--config FILE`, a `build.target` list, or an unreadable
configuration file. Without it, a `--cfg` from `.cargo/config.toml` would be missing from the recording build, and a test
would be recorded taking a different branch than in the project's own runs:

```text
cargo test --no-run --message-format=json-render-diagnostics --target-dir <tmp>/target -p <pkg> <target-flag>
```

lists tests with `cargo test <same selection> -- --list --format=terse` (refusing custom harnesses and benchmark items),
then runs each kept test function alone in an isolated process tree with
`LLVM_PROFILE_FILE=<tmp>/bgraph-%p-%m.profraw cargo test <same selection> -- --exact --test-threads=1 <name>`, with the
build's environment so that Cargo finds the binary fresh and runs it as is. Running through Cargo gives the test process
what `cargo test` gives it — the variables Cargo sets for crates (`CARGO`, `CARGO_MANIFEST_DIR`, `CARGO_PKG_*`...) and
build scripts' `rustc-env`, the dynamic library search path (`target/*/deps`, build-script `rustc-link-search` directories,
the sysroot) and `target.<triple>.runner` — which bgraph would otherwise have to reproduce. A run in which Cargo reports a rebuilt
artifact (`"fresh": false`) is not used: the binary that ran would not be the one whose coverage mapping is exported.
Profiles are merged with `llvm-profdata merge -sparse` and
exported with `llvm-cov export --format=text --summary-only=false`. Recording requires `llvm-profdata` and `llvm-cov`
(`rustup component add llvm-tools-preview`); selection time with imported records needs only `cargo` and `rustc`.

**Process spawns.** Because Rust's precompiled `libstd` is not instrumented with coverage counters, `RecordOf` inspects every
executed line of every covered repository `.rs` file for process-spawning calls (`Command::new`, `Command::cargo_bin`,
`CARGO_BIN_EXE_`, `duct::cmd`, `libc::exec*`/`fork`/`posix_spawn`/`system`). A test function that executes such a line gets
an incomplete record and is always kept, while sibling test functions that do not execute it stay complete.

A record is also **incomplete** when: the test timed out, was ignored (`#[ignore]`), did not run, exited without writing a
`.profraw` file, failed `llvm-profdata` or `llvm-cov`, depended on an out-of-repo `path` crate, compiled an untracked file
(other than an untracked `Cargo.lock`, which the fingerprint pins, [13.5](#135-environment-fingerprint)), covered an unmapped/uncompiled file, or failed the canary (target root missing from deps or zero executed lines recorded).

### 13.5 Environment fingerprint

`sha256` of: the collector ID (`rust-llvm-cov-2`); `cargo --version` and `rustc --version --verbose` (`host`, `release`,
`commit-hash`, `LLVM version`; sysroot path is excluded so CI and developer checkouts share fingerprints) of the configured
`cargo` (`[dynamic_layer] cargo`, `--cargo`, `Options.Cargo`, default `cargo` on PATH); build-affecting environment variables
(`RUSTFLAGS`, `CARGO_ENCODED_RUSTFLAGS`, `CARGO_BUILD_*`, `CARGO_PROFILE_*`, `CARGO_CFG_*`, `CARGO_UNSTABLE_*`,
`CARGO_TARGET_*_{RUSTFLAGS,LINKER,RUNNER}`, `RUSTUP_TOOLCHAIN`, `RUSTC`, `RUSTC_*WRAPPER`, `CARGO_INCREMENTAL`, `CC`, `CXX`,
`CFLAGS`, `CXXFLAGS`, `LDFLAGS`, `PKG_CONFIG*`, `TARGET`); extra recording build arguments; and the content digest of every
**untracked** `Cargo.lock` on disk that governs a package of the tree (the nearest one in the package directory or an
ancestor). Libraries often do not commit `Cargo.lock`: their tests run with the versions resolved on disk, and a `cargo update`
changes them without any diff, so it makes the records unusable instead of stale. A tracked `Cargo.lock` is a record
dependency instead, and its changes are refused by the guard. A package governed by no lockfile at all has no fingerprint
(selection skips the layer); `bgraph record` first runs `cargo generate-lockfile` for it, as its first build would. `[runner_args]` /
`[runner_env]` for `cargo` are mixed in via [5.1](#51-runner-arguments).

### 13.6 Running a narrowed selection

`bgraph command` emits one dedicated `cargo test` command per narrowed target:
`cargo test -p <pkg> <target-flag> -- --exact <name1> <name2> ...`, or `cargo test -p <pkg> <target-flag> --no-run` when no
test function is kept (compilation still runs). If the exact filter exceeds the command-line limit, the target runs whole with
a note.

### 13.7 Residual risks (accepted)

- Process starts invoked exclusively inside third-party dependencies (without a visible process-spawn call on an executed
  repository line) or tests talking to external daemons over sockets.
- Runtime data reads through computed paths outside the package directory that neither the static graph nor `ReadsOwnSources`
  sees.
- Source positions obtained without executing a line below the shift (the line-shift rule checks executed lines).
- Isolated per-function recording does not observe cross-test global state shared within a multi-test process run (as in
  every dynamic layer).

## 14. Dart and Flutter: per-test-file narrowing

Dart and Flutter test files compile and run independently, and the static layer already tracks static `import`/`export`/`part`
edges precisely. Over-selection occurs both when a test file is selected by a widening (`unreferenced_file`, `dynamic_import`,
`unknown_import`) and when many test files import a shared library file (such as a barrel or core module) where only one
function or method body changed. The Dart dynamic layer narrows selected Dart and Flutter test files using per-test-file VM
coverage records, guarded by a runtime-I/O audit, a fail-closed function/method body guard, a line-shift guard, and real
`dart analyze` compile validation. It is **off by default**.

### 14.1 What is narrowed

Every selected Dart (`dart test`) and Flutter (`flutter test`) test file unit, both widened and precise, except:

- whole-package units (`<dart-all-tests:DIR>`, when `dart_test.yaml` is not literal);
- Flutter `integration_test/` units (which require a device or emulator and depend on native host-app inputs);
- `always_run` units (previously failed or new test files);
- any test file that changed itself.

A narrowed test file is removed only when its complete, passing, current record proves that none of the changed files was
loaded (for widened units and modified test files) or executed in a changed function/method span (for body-only library
changes). Any refusal keeps the static selection with a `dynamic_skipped` warning.

### 14.2 Guards

Per selection; any refusal keeps the static selection with a `dynamic_skipped` warning:

1. The selection is not `full`, and no widening is `full`, `global_input`, or a Dart `manifest_changed`, `lock_changed`,
   `test_config_changed` or `user_rule` widening.
2. Every changed file has status `M` with an unchanged regular-file mode (`100644` or `100755`), is not a symbolic link or
   read through one, is not in the global table, not claimed (`pubspec.yaml`, `pubspec_overrides.yaml`, `pubspec.lock`,
   `dart_test.yaml`, `build.yaml`, `build.*.yaml`, `l10n.yaml`, `melos.yaml`), and not named by a `[[config]]`, `[[dynamic]]`
   or `[[rule]]` entry of `bgraph.toml`.
3. Each changed file is one of:
   - **Dart library code** (`.dart`, role source at base and head, excluding generated names `*.g.dart`, `*.freezed.dart`,
     `*.mocks.dart`, `*.gr.dart`, `*.config.dart`, `*.pb*.dart`…, `hook/build.dart`, `hook/link.dart` and
     `flutter_test_config.dart`): must pass the **body guard** (below); otherwise the selection is refused. A `.dart` file
     under a `test/` directory that no file imports refuses (analyzer and code-generator tests read such fixtures as text);
   - **a Dart test file** (`.dart`, role test at base and head): judged at file level (`KindFile`) — the changed test file
     itself and any unit that loaded it are kept, while unaffected widened units may be narrowed;
   - **documentation**: an unreferenced documentation or harmless file with no role (`KindDoc`).

   Non-`.dart` files (Flutter assets, goldens, JSON/YAML fixtures, native Android/iOS/desktop sources), additions, deletions
   and renames always refuse.
4. **Body guard** (lexical, fail-closed, using `internal/scan/dart`'s lexer at base and head):
   - Always refuses a change that adds, removes or edits a `// @dart=` language-version comment or a `coverage:ignore-*`
     marker (the lexer drops comments, but these change the language rules or the coverage report).
   - Always refuses generated Dart files, `part` / `part of` / `import augment` / `augment` directives, unbalanced brackets
     or braces, and any file the lexer marks uncertain.
   - Accepts edits strictly inside multi-line `{ ... }` bodies (lines strictly between the opening `{` line and closing `}`
     line) of outermost named top-level functions and class/mixin/extension/enum methods (including getters, setters,
     operators, and non-`const` constructors).
   - Keeps everything else in the **skeleton** (which must be token-identical, with exact byte-level comparison of raw string
     literals including `$ident` interpolations and `\u`/`\x` escapes): directives, annotations, `const` / `static const` /
     `final` / `var` / `late` declarations and fields, `typedef`, type headers, function/method signatures and default
     parameter values, constructor initializer lists, expression-bodied (`=>`) members, one-line `{ ... }` bodies, `@pragma`
     annotated functions, and the opening `{` and closing `}` lines themselves.
5. **Compile check** (`dart analyze --format=machine --no-fatal-warnings`): every changed library file
   accepted by the body guard is verified byte-for-byte against the working tree and checked with the configured `dart`
   executable — or, for a file of a Flutter package (its nearest `pubspec.yaml` depends on the Flutter SDK), with the Dart
   SDK bundled with the configured `flutter` (`bin/cache/dart-sdk/bin/dart`, else `bin/dart`), the SDK its tests run on and
   the only one that knows `dart:ui`; a file without a readable enclosing `pubspec.yaml`, or a Flutter file without that
   SDK, refuses. Dart compiles and type-checks an entire library before executing any importing test, so any `ERROR|`
   diagnostic (syntax error, undefined identifier, type error — even in an unexecuted function body), disk/head mismatch, or
   analyzer failure refuses narrowing.
6. **Instrumented check**, per unit: when a unit's record lists a changed library file in `Deps` without a `line_cov` table
   (for example, a test helper under `test/` omitted by Flutter LCOV, or a conditional/deferred static import not loaded on
   the VM), or when `line_cov` has zero instrumentable lines inside a changed function's base span `[From, To]`, the unit is
   kept.
7. **Line shift**, per unit: if any hunk of the Myers line diff of a changed library file (comment and blank-line hunks
   included) changes line count — or the diff is approximate (edit distance over 1,000) — every unit that executed any line
   at or below the first moved base line (`line >= first`) in that file is kept.

### 14.3 Records

Collector ID `dart-vm-cov-2`; unit = the repo-relative test file path. Records use the shared `line_cov` field
(`"<executed ranges>|<unexecuted instrumentable ranges>"`) and require no new schema fields:

- `deps`: every tracked repository file mapped from coverage (`file://`, `package:<name>/...` via
  `.dart_tool/package_config.json`, or LCOV `SF:`) plus the unit's own test file and any statically imported repo `.dart`
  files omitted by coverage (added without a `line_cov` entry so changes to them stay fail-closed), keyed by git blob OID;
- `line_cov`: per covered tracked `.dart` file, the executed and unexecuted-but-instrumentable line ranges from VM coverage.

Store, import, export and `bgraph dynamic status --eco dart` use `<state dir>/dynamic/dart.jsonl`.

### 14.4 Collector

`bgraph record --eco dart [--units GLOB] [--jobs N] [--timeout D] [--resume] [--dart EXE] [--flutter EXE]` runs each
narrowable test file in its own isolated process tree (`Setpgid` + negative-PID kill on Unix, `taskkill /T /F` on Windows,
`WaitDelay = 10s`) from its package directory:

- **Dart packages**: `<dart> test --coverage=<tmp> --reporter json [runner_args...] <file>`, parsing VM coverage JSON
  (`*.json`) and the JSONL test reporter.
- **Flutter packages**: `<flutter> test --coverage --coverage-path=<tmp>/lcov.info --coverage-package=.* --reporter json [runner_args...] <file>`,
  parsing LCOV and the JSONL test reporter.

Before the parallel phase, each Dart package is resolved and its test runner precompiled once (`<dart> run test --version`,
what the first `dart test` does implicitly), so parallel runs do not race on `.dart_tool`; when that fails, every unit of the
package gets the error and an incomplete record. The `flutter test` runs of one package run one at a time (they share its
`build/` and `.dart_tool` directories); different packages still run in parallel.

Because Dart VM coverage observes executed Dart source lines and does not intercept filesystem, process, native, isolate, or
Flutter asset I/O, **every recorded dependency is audited statically** and the record is marked **incomplete** whenever any
recorded `.dart` file in `deps`:

- imports `dart:io`, `dart:cli`, or filesystem/process/golden wrapper packages (`package:file/`, `package:io/`,
  `package:process/`, `package:test_process/`, `package:cli_util/`, `package:universal_io/`, `package:cross_file/`,
  `package:flutter_goldens/`), uses an escaped import URI, or calls `Process.run` / `runSync` / `start` / `TestProcess.start`;
- imports a package that reads sources, generated outputs or golden images from disk (`package:analyzer/`,
  `package:analyzer_plugin/`, `package:analyzer_testing/`, `package:build/`, `package:build_runner/`,
  `package:build_runner_core/`, `package:build_test/`, `package:source_gen/`, `package:source_gen_test/`,
  `package:golden_toolkit/`, `package:alchemist/`);
- contains a `coverage:ignore` marker (`package:coverage` drops those lines from the report);
- imports `dart:ffi`, `dart:nativewrappers`, or `package:ffi/`;
- imports `dart:isolate` or invokes `Isolate.spawnUri`, `loadUri`, `spawnHybridUri`, or `spawnHybridCode`;
- imports `dart:mirrors`;
- references Flutter asset or golden APIs (`rootBundle`, `AssetBundle`, `PlatformAssetBundle`, `NetworkAssetBundle`,
  `DefaultAssetBundle`, `matchesGoldenFile`, `goldenFileComparator`, `LocalFileComparator`);
- imports an external `package:` URI outside the minimal test-harness allowlist (`package:test/test.dart`, `test/expect.dart`,
  `test/scaffolding.dart`, `flutter_test/flutter_test.dart`, `matcher/matcher.dart`, `checks/checks.dart`) and outside the
  Flutter SDK's framework packages, the SDK-pinned leak tracker and mockito's platform dummies (below) that either cannot
  be resolved and audited transitively via `.dart_tool/package_config.json` or transitively reaches any of the unobserved
  constructs above;
- produces an uncertain lexical scan.

At selection time, `WalkTainted` also keeps any Dart test unit reached from a changed file through a non-import static edge
(`fixture_data`, `pattern`, Flutter assets/host inputs, native assets hooks, runner deps).

A record is also **incomplete** on timeout, crash/runner error, non-VM test platform (`chrome`, `firefox`, `node`…), zero
executed tests, missing JSON reporter completion, executed untracked repository file (outside `.dart_tool/`), or missing
canary (unit's own test file not executed in VM JSON, or suite not matched in Flutter LCOV). A failing run gets `pass = false`
and never narrows.

### 14.5 Environment fingerprint

Per package directory and runner, `sha256` of: the collector ID (`dart-vm-cov-2`), OS and architecture, `dart --version`
(and the framework version and revision, engine revision, channel and Dart SDK version from `flutter --version --machine` for Flutter packages, cached by executable path, modification time and size),
`DART_VM_OPTIONS` when set, every installed package from `.dart_tool/package_config.json` (walking up to workspace roots;
a repository package by its path, a pub cache or Flutter SDK package by its versioned directory, and any other package —
a path dependency outside the repository — by a digest of its files, skipping `.dart_tool`, `.git` and `build`: one that
cannot be read, contains a symbolic link or exceeds 20,000 files or 256 MiB has no fingerprint),
and the content keys of `dart_test.yaml`, `l10n.yaml`, `melos.yaml`, `pubspec_overrides.yaml`, `build.yaml` and
`build.<name>.yaml` in the tree. Packages without `.dart_tool/package_config.json` on disk have no fingerprint and are not
narrowed.

### 14.6 Residual risks (accepted)

- **Conventional test-harness allowlist**: the minimal test-runner entry points (`package:test/test.dart`, `test/expect.dart`,
  `test/scaffolding.dart`, `flutter_test/flutter_test.dart`, `matcher/matcher.dart`, `checks/checks.dart`) are exempted from
  transitive `.pub-cache` auditing because the test runner itself uses `dart:io`/`dart:isolate` internally; their known
  unobserved APIs (`spawnHybrid*`, `matchesGoldenFile`, `rootBundle`, `LocalFileComparator`) are blocked directly in repo code.
- **Flutter framework packages**: `flutter`, `flutter_test`, `flutter_localizations`, `flutter_web_plugins` and `sky_engine`,
  when `package_config.json` resolves them into the Flutter SDK (`packages/<name>` or `bin/cache/pkg/<name>`), are not
  audited transitively: the framework itself defines `rootBundle`/`AssetBundle` and uses `dart:io`, so auditing it would mark
  every widget test incomplete. What it reads for a test is the app's declared assets, fonts and goldens: a changed asset or
  any other non-Dart file refuses narrowing (§14.2), a declared asset is a Flutter-assets edge that `WalkTainted` keeps, and
  repository code naming the asset or golden APIs is caught directly. `flutter_driver`, `integration_test` and
  `flutter_goldens` stay audited.
- **SDK-pinned leak tracker**: `leak_tracker`, `leak_tracker_flutter_testing` and `leak_tracker_testing` are not audited
  transitively when `package_config.json` resolves them to the pub.dev cache entry (`hosted/pub.dev/<name>-<version>`) of
  exactly the version the Flutter SDK resolves (the SDK's workspace `pubspec.lock`, or the exact pins of
  `packages/flutter_test/pubspec.yaml` on SDKs before the pub workspace). Flutter's recommended
  `test/flutter_test_config.dart` imports `leak_tracker_flutter_testing`, so auditing it would mark every record of such a
  repository incomplete; the leak tracker uses `dart:io` for the process RSS and `dart:isolate` for VM-service heap queries
  and reads no repository file. Another version, another host or a path dependency is audited like any package.
- **mockito's platform dummies**: in a `mockito` resolved to the pub.dev cache, `lib/src/platform_dummies_vm.dart` is not
  audited. `mockito.dart` reaches it through a conditional import, and it imports `dart:io` and `dart:isolate` only to build
  default stub results (a `ProcessResult`, an `Isolate` around a fake `SendPort`), so auditing it would mark every test using
  mockito incomplete. Every other file of the package is audited; a future version moving I/O into that file is the risk.
- **Line shifts for unexecuted code**: the line-shift rule checks executed lines only (`StackTrace` of code that ran), not
  source positions queried reflectively on uncalled code.
- **Shared state across tests**: isolated per-file recording does not capture order-dependent state left behind when suites
  share a process or external filesystem directory.
- **Historical non-worktree selections**: `CompileCheck` verifies head files on disk match `headTree` byte-for-byte; when
  evaluating a historical commit (`--head <commit>`) whose files differ from the working tree, `CompileCheck` refuses
  narrowing fail-closed.

## 15. Elixir: per-test-file narrowing

Elixir ExUnit test files run in Mix projects where shared modules, behaviours, or `test/support` helpers are frequently
aliased or imported across many test files even when only one `def`/`defp` function body changed, and where `apply/3` or
unresolved aliases widen the static selection. The Elixir dynamic layer (`ecosystems = ["elixir"]`, off by default) narrows
selected ExUnit test file units using per-test-file Erlang/OTP `:cover` line coverage, `:code.all_loaded/0` module source
tracking, and `:erlang.trace/3` port/process tracing, guarded by a fail-closed runtime-I/O audit, a `def`/`defp` body
guard, a line-shift guard, and batched `Code.string_to_quoted/2` AST verification. The implementation lives in
`internal/dynamic/elixirdyn`.

### 15.1 What is narrowed

Every selected Elixir (`mix test`) test file unit, both widened and precise, except:

- whole-project units (`<elixir-all-tests:DIR>`);
- `always_run` units (previously failed or new test files);
- any test file that changed itself;
- any unit reached from a changed file through a non-code static edge (`WalkTainted`: `priv/` resources, templates,
  `[[rule]]` targets, or polyglot `contract` edges) that BEAM `:cover` cannot observe.

A narrowed test file is removed only when its complete, passing, current record proves that none of the changed files was
loaded (for widened units and modified test files) or executed inside a changed `def`/`defp` span (for body-only Elixir
source changes). Any refusal keeps the static selection with a `dynamic_skipped` warning.

### 15.2 Guards

Per selection; any refusal keeps the static selection with a `dynamic_skipped` warning:

1. The selection is not `full`, and no widening is `full`, `global_input`, or an Elixir `manifest_changed`, `lock_changed`,
   `test_config_changed`, `config_is_code` or `user_rule` widening.
2. Every changed file has status `M` with an unchanged regular-file mode (`100644` or `100755`), is not a symbolic link or
   read through one, is not in the global table, not claimed (`mix.exs`, `mix.lock`, `config/*.exs`, templates, `priv/`
   assets, Erlang/NIF build inputs), and not named by a `[[config]]`, `[[dynamic]]` or `[[rule]]` entry of `bgraph.toml`.
3. Each changed file is one of:
   - **Elixir source code** (`.ex` or `.exs`, role source at base and head): must pass the **body guard** and **AST parse
     check** (below); otherwise the selection is refused;
   - **an ExUnit test file** (`.exs`, role test at base and head): judged at file level (`KindFile`) — the changed test
     file itself and any unit whose record loaded it are kept, while unaffected widened units may be narrowed;
   - **documentation**: an unreferenced documentation or harmless file with no role (`KindDoc`).

   Non-Elixir files (`priv/` assets, `.eex`/`.heex` templates, `.erl`/`.hrl`, fixtures), additions, deletions and renames
   always refuse.
4. **Body guard** (lexical skeleton comparison via `internal/scan/elixir` at base and head):
   - Refuses uncertain scans, unbalanced `do`/`end` blocks, compile hooks or external resource attributes
     (`@before_compile`, `@after_compile`, `@on_definition`, `@compile`, `@external_resource`, `@on_load`), macros and AST
     quoting (`defmacro`, `defmacrop`, `defguard`, `defguardp`, `quote`, `unquote`, `unquote_splicing`), protocols and
     delegation (`defprotocol`, `defimpl`, `defoverridable`, `defdelegate`), compile-time remote calls outside runtime
     `def`/`defp` bodies, and any unobserved I/O construct (below).
   - Accepts edits strictly inside `def` and `defp` function bodies (`do ... end` or inline `, do: expr`), keeping module
     headers, `@` attributes, `defstruct`/`defexception`, typespecs, function signatures, `when` guards, and clause ordering
     in the skeleton (which must be token-identical between base and head).
5. **Elixir AST parse check** (`Code.string_to_quoted/2`): every changed source file accepted by the body guard is validated
   in one batched `elixir -e` invocation at base and head using Elixir's own `Code.string_to_quoted/2` parser with
   `token_metadata: true`, rejecting syntax errors, forbidden macro/protocol AST nodes, and any file whose AST `def`/`defp`
   line spans disagree with the body guard's structural spans.
6. **Instrumented check**, per unit: when a unit's record lists a changed source file in `Deps` without a `line_cov` table
   (for example, a statically linked helper omitted by `:cover`), or when `line_cov` records no covered lines overlapping a
   changed `def`/`defp` clause's base span `[From, To]` appropriately, the unit is kept fail-closed.
7. **Line shift**, per unit: if any Myers diff hunk of a changed source file changes line count — or the diff is
   approximate — every unit that executed any line at or below the first moved base line (`line >= first`) in that file is
   kept (`__ENV__.line`, stacktraces).

### 15.3 Records

Collector ID `elixir-cover-1`; unit = the repo-relative test file path (for example `test/math_test.exs`). Stored in
`<state dir>/dynamic/elixir.jsonl`:

- `deps`: every tracked repository `.ex`/`.exs` file reported by `:cover` or `:code.all_loaded/0` (ignoring `_build/`,
  `deps/`, `.elixir_ls/`, `.mix/`, `.hex/`), plus the unit's own test file and every statically linked repository
  `.ex`/`.exs` dependency (added without `line_cov` when `:cover` did not instrument it, so edits to uninstrumented files
  stay fail-closed), keyed by git blob OID;
- `line_cov`: per covered tracked repository file, the executed and unexecuted-but-instrumentable line ranges from `:cover`.

### 15.4 Collector

`bgraph record --eco elixir [--units GLOB] [--jobs N] [--timeout D] [--resume] [--shard I/N] [--elixir EXE]` pre-compiles
each distinct Mix project sequentially under `MIX_ENV=test` (avoiding `_build/test` lock contention) and then runs each
ExUnit test file in its own isolated OS process tree (`mix run --no-compile --no-start <collector.exs> -- <test_file> [runner_args...]`,
default `--jobs` = half the CPUs).

Inside each isolated BEAM node, `bgraph_ex_collect.exs`:

- verifies `:cover` is not already started by another coverage tool, cover-compiles the project's BEAM modules, enables
  `:erlang.trace(:all, true, [:ports, :procs])` to detect any external port or OS command opened during the run, loads
  `test/test_helper.exs` and the target test file, executes ExUnit, collects per-line hit counts from `:cover.analyse/3`
  and loaded module compile-source paths from `:code.all_loaded/0`, and writes a nonce-tagged JSON report.
- validates `[runner_args]` for `mix` fail-closed: ExUnit tag and formatting flags (`--include`, `--exclude`, `--only`,
  `--trace`, `--seed`, `--max-failures`, `--max-cases`, `--slowest`, `--formatter`, `--timeout`, `--color`/`--no-color`,
  `--warnings-as-errors`) are forwarded and fingerprinted; conflicting or unsupported flags refuse recording so a record
  never claims an environment it did not apply.

Because BEAM `:cover` observes executed Elixir expressions and module loads rather than direct filesystem or NIF calls,
**every recorded `.ex`/`.exs` dependency in `deps` is statically audited** (`auditElixirSource`), and a record is marked
**incomplete** whenever:

- any recorded dependency references filesystem, OS process, port, NIF, or dynamic code-loading APIs (`File`, `System`,
  `Port`, `:os`, `:file`, `:filelib`, `:erlang.open_port`, `:erlang.load_nif`, `Code.eval_*`, `Code.require_file`,
  `Code.compile_*`, `:code.load_*`, `:code.priv_dir`, `Path.wildcard`, `Application.app_dir`, aliases/imports of those
  modules, or dynamic `apply`), or invokes a compile-time remote call outside runtime `def`/`defp`/`test`/`setup` bodies;
- `:erlang.trace` observed an external port or OS subprocess opened at run time (`ports_opened`);
- another coverage tool had already started `:cover`;
- zero tests ran, any test was skipped, a loaded repository BEAM module could not be mapped to a tracked source file, an
  untracked repository file was loaded or covered, the run timed out or failed, the collector nonce mismatched, or the
  unit's own test file was missing from the coverage/load canary.

### 15.5 Environment fingerprint

Portable across CI and developer machines (zero host paths): `sha256` of the collector ID (`elixir-cover-1`), `os`, `arch`,
the normalized Elixir version and Erlang/OTP + ERTS version from `elixir --version` (`[dynamic_layer] elixir`, `--elixir`,
`Options.Elixir`, cached by executable path, modification time and size), and the content digests of `mix.exs`, `mix.lock`
and `config/**/*.exs` in the unit's project and any ancestor umbrella root, mixed with `[runner_args]` and `[runner_env]`
for `mix` ([5.1](#51-runner-arguments)).

### 15.6 Residual risks (accepted)

- **Line shifts on unexecuted code**: the line-shift rule checks executed lines only, not compile-time source positions on
  functions that never ran.
- **Cross-test external state**: isolated per-file `mix run` recording does not capture cross-file order dependencies on
  shared external databases or ETS/application state mutated outside ExUnit's per-file lifecycle.
- **Unobserved side effects inside third-party Hex dependencies**: repository sources are audited statically and runtime
  ports/subprocesses are traced via `:erlang.trace`, whereas pure in-memory NIF calls inside precompiled Hex dependencies
  that open no BEAM port are outside `:cover`'s view.
