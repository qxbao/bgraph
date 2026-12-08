# Configuration: `bgraph.toml`

`bgraph.toml` is optional. Put it at the repository root and commit it, or keep it local (ignored or untracked: see the
general rules). It declares what bgraph cannot infer from the code: dependencies no import expresses, generated files,
runner-config keys computed by code, targets of dynamic imports, and conventional Ruby files reached through lazy constant
lookup. It also holds a few settings.

A complete annotated example is [`bgraph.example.toml`](bgraph.example.toml). Start from what bgraph reports:
`bgraph unresolved` prints a ready-to-edit snippet next to every import or config key it could not read, and every
widening in `bgraph affected` output may carry a `suggest` snippet.

## General rules

- **Strict parsing.** Unknown keys and invalid values are errors. A `bgraph.toml` that does not parse or validate makes
  every selection `full` (`user_rule`), and the error says where.
- **Read from the head tree.** The file of the tree being tested is used (the working tree by default). When that tree has
  no `bgraph.toml` (the file is git-ignored, untracked, or absent from the commit `--head` names), the file on disk at the
  repository root is used: a local configuration that the repository does not share still applies.
- **Changing the file** is a change like any other once git tracks it: unless a `[[rule]]` matches it, `bgraph.toml` is an
  unclaimed file and widens to the project at the repository root (`unknown_file`), or to `full` when no project sits at the
  root. An untracked or ignored `bgraph.toml` is local configuration, not a change: it is left out of the change set and does
  not make `bgraph record` see a dirty working tree.
- **Paths** are repo-relative with forward slashes. The single-path keys of `[[config]]` and `[[dynamic]]` (`file`,
  alias targets, `sources`, `ignore_paths`) must stay inside the repository; a path that leaves it is an error.
- **Globs**: `*` (within one path segment), `**` (any depth), `?`, `[abc]`, `[!a]`, `{a,b}`; case-sensitive. A pattern
  without `/` matches only at the repository root (`*.proto` is not `**/*.proto`).

### Widening versus narrowing entries

| Kind | Effect | A wrong entry... |
|---|---|---|
| **Widening** (safe) | adds dependencies, so more tests run | only costs CI time |
| **Narrowing** (trusted) | tells bgraph that something it would widen on is fine | can make bgraph **skip a test the change breaks** |

`[[config]]`, `[[dynamic]]`, `[[ruby_autoload]]` and `[index]` entries require a `reason`; give one to `affects = "none"` rules too (it is optional
there). Review narrowing entries like code, and re-check them when what they describe changes.

## Tables at a glance

| Table | Kind | Read by | Purpose |
|---|---|---|---|
| [`[[rule]]`](#rule) | widening (`"none"`: narrowing) | all ecosystems | a dependency no import expresses |
| [`[[generated]]`](#generated) | narrowing | Node, Dart | git-ignored build outputs that code imports |
| [`[[config]]`](#config) | narrowing | Node | runner-config keys computed in code |
| [`[[dynamic]]`](#dynamic) | narrowing | Python, Ruby | what dynamic imports of a file can load |
| [`[[ruby_autoload]]`](#ruby_autoload) | narrowing | Ruby | which lazy autoload targets can follow constant references |
| [`[dynamic_layer]`](#dynamic_layer) | narrowing | Python, Node, JVM, .NET, Ruby, PHP, Go, Rust, Dart, Elixir | enable the record-based dynamic layer |
| [`[lockfile]`](#lockfile) | narrowing at `L2` | Node, Rust, Python, Ruby, .NET, Elixir | lockfile comparison level (`L0`, `L1`, `L2`) |
| [`[precision]`](#precision) | narrowing | all ecosystems (barrels: Node) | opt-in static semantic no-op filter and JS/TS barrel narrowing |
| [`[index]`](#index) | narrowing | all ecosystems | files bgraph must not analyze (vendored third-party trees) |
| [`[runner_args]`, `[runner_env]`, `[runner_launcher]`](#runner_args-runner_env-and-runner_launcher) | – | `bgraph command`, MCP `test_commands`, dynamic layer | arguments, environment variables and Python launcher (`uv` / `poetry`) per runner or project |
| [`[options]`](#options) | – (`nested_global_inputs = "subtree"`: narrowing) | selector, runner | thresholds, ordering, coverage stripping, Rust runner, Python launcher, nested global scope |

## `[[rule]]`

A dependency that no import expresses. Rules are checked **before** the global widening table and the ecosystems, so a
rule can also override them (see [Architecture](architecture.md#rules-come-first)).

| Key | Required | Value |
|---|---|---|
| `paths` | yes | non-empty list of globs: the files the rule is about |
| `affects` | yes | `"all"`, `"none"`, or a non-empty list of directories, unit IDs or globs |
| `reason` | no (recommended) | free text, shown in explanations |

`affects`:

| Value | Effect | Kind |
|---|---|---|
| `"all"` | run the full suite (`user_rule`) | widening |
| `["dir", "glob"]` | also select every test unit under these directories, named by these unit IDs, or with a file matching these globs | widening |
| `"none"` | the change affects no test | narrowing |

`"none"` is accepted only for files that are not part of the import graph. If a matching file is a graph node, the rule
is ignored for it and reported as `rule_rejected`.

Directory targets select units whose project or files lie under the directory; for Go, a unit's package directory counts
too, so a module directory selects every package of the module and a package directory selects that package and the
packages below it. A target may also be a unit ID as bgraph prints it (`go:internal/store`), which selects exactly that
unit. Globs match the units' files; a glob over `.go` files selects no Go unit (Go units are packages, see
[Go](ecosystems/go.md#addressing-units-in-bgraphtoml)).

For PHP, use a project directory or an exact ID such as `services/api::php` (`.::php` at the repository root).
See [PHP](ecosystems/php.md#addressing-units-in-bgraphtoml).

For Swift, use a package or test target directory, or an exact ID such as `swift:packages/kit::test:KitTests`. An opaque package has
an ID such as `swift:packages/kit::all`. See [Swift](ecosystems/swift.md#addressing-units-in-bgraphtoml).

For C and C++, use a build project directory or an exact ID such as `cpp:cmake:library::test:parse`.
See [C and C++](ecosystems/cpp.md#addressing-units-in-bgraphtoml).

For Dart, use a test file, a glob over test files, a package directory, or a whole-package ID such as
`<dart-all-tests:packages/core>`. See [Dart](ecosystems/dart.md#addressing-units-in-bgraphtoml).

For Elixir, use a test file, a glob over test files, a Mix project directory, or a whole-project ID such as
`<elixir-all-tests:apps/core>`. See [Elixir](ecosystems/elixir.md#addressing-units-in-bgraphtoml).
For Zig, use a project directory, a test root's directory, or an exact ID such as `zig:packages/core::test:src/math_test.zig`
(`zig:packages/core::all` for an opaque project). See [Zig](ecosystems/zig.md#addressing-units-in-bgraphtoml).

A target that matches no test unit of the current tree (a mistyped or stale directory, a package without tests, a glob
that matches no unit's file) is a configuration error: when the rule matches a changed file, the selection is `full`
(`user_rule`) and the detail names the target.

```toml
[[rule]]
# Code is generated from the .proto files at build time; nothing imports them.
paths = ["proto/**/*.proto"]
affects = ["services/api", "web/src/gen/**/*.test.ts"]
reason = "services/api and the web client are generated from the protos"

[[rule]]
paths = [".vscode/**"]
affects = "none"
reason = "not read by any build or test"
```

## `[[generated]]`

Build outputs that git ignores but code imports (for example tests importing `"../dist/index.js"`, a workspace
package whose `exports` point to `dist/`, or a Dart `part 'user.g.dart'` written by build_runner). Without an entry, such an import is an unresolved import scoped to the package
that builds it (`unknown_import`, detail `generated_output`): any change in that package selects the importer. An entry
names the files the output is built from, so only changes to those select the importing tests.

| Key | Required | Value |
|---|---|---|
| `outputs` | yes | non-empty list of globs of the generated files |
| `sources` | no | globs of the files they are built from; empty keeps the default (any file of the package) |
| `owner` | yes | the project directory that builds them |

If the build also reads files outside `sources` (its own configuration, for example), list them too.

```toml
[[generated]]
outputs = ["packages/ui/dist/**"]
sources = ["packages/ui/src/**", "packages/ui/tsup.config.ts"]
owner = "packages/ui"
```

## `[[config]]`

Describes runner-configuration keys whose value is computed by code (a function call, a variable, a spread, a helper
module). bgraph reads Vitest, Vite, Jest and Playwright configs as literals; when a key that controls module resolution
or the test set is computed, it reports `config_is_code` and selects every test of the project for any change in it. A
`[[config]]` entry states what the code computes, so that widening stops for the listed keys of that one file.

Every other check stays: the config file is still a dependency of all its tests, an unlisted key still widens, and an
entry whose `file` does not exist does nothing.

| Key | Required | Value |
|---|---|---|
| `file` | yes | the runner config, e.g. `"vitest.config.ts"` |
| `replaces` | yes | the computed keys described: `alias`, `moduleNameMapper`, `include`, `testMatch`, `testRegex`, `projects`, `workspace` |
| `reason` | yes | why the description is right |
| `alias` | no | `{ "<spec>" = "<path>" }`, Vite semantics: an import equal to `<spec>` or starting with `<spec>/` resolves to `<path>` plus the rest. Needs an alias key in `replaces`. |
| `alias_regex` | no | `{ "<regex>" = "<path>" }`, Jest `moduleNameMapper` semantics: the regex must match the whole import; `$1`..`$9` are replaced by groups. Use single-quoted TOML strings. Needs an alias key in `replaces`. |
| `tests` | no | globs of the test files, for test-pattern keys. Omitted: bgraph's default test detection must find every test. Needs a test-pattern key in `replaces`. |
| `sources` | no | helper files the config imports to compute the keys; their computed lookups are covered by this entry (their static imports stay, and editing them still selects every test of the config) |
| `ignore_paths` | no | path literals in the config that belong to the computation, not inputs of every test |

Notes:

- Both `alias` and `alias_regex` may be omitted when the computed alias only points imports at what normal package
  resolution already finds (a workspace package's own `exports` / `main`).
- For `projects` / `workspace` there is no extra key: the entry states that the sub-projects only split the same tests
  (sharding, per-environment runs) and add no aliases or test files beyond what the entry describes.

```toml
[[config]]
file = "vitest.config.ts"
replaces = ["alias"]
alias = { "vue" = "packages/vue/src/index.ts" }
alias_regex = { '^@vue/([a-z-]+)$' = "packages/$1/src/index.ts" }
sources = ["scripts/aliases.js"]
reason = "scripts/aliases.js maps vue and @vue/<dir> to the package sources"
```

## `[[dynamic]]`

Describes what the dynamic imports of one Python or Ruby file can load: in Python `importlib.import_module(name)`,
`__import__(name)`, `pkgutil.iter_modules(...)`, a `sys.path` edit built at run time; in Ruby a `require`, `load`,
`autoload`, `push_dir` or `Dir` loop whose path is computed. By default such a site is unresolved at repository scope: when a
loadable file (Python: `.py`, `.pyi`, `.pyc`, `.so`, `.so.*`, `.pyd`; Ruby: `.rb`, `.rake`, `.ru`, `.gemspec`, `bin/*`,
`exe/*`, `libexec/*`) is added, changed or deleted anywhere in the repository, the file with the site and everything that
depends on it is selected.

An entry replaces that rule, for the sites it names, with glob edges to what you say they can load: a change to a matching
file (including files added later) reaches the file and its dependents, and nothing else does.

| Key | Required | Value |
|---|---|---|
| `file` | yes | repo-relative file containing the dynamic sites |
| `reason` | yes | why the description is right |
| `lines` | no | only the sites on these lines (1-based); default: every dynamic site of the file |
| `loads` | one of the three | globs of the files the sites can load |
| `none` | one of the three | `true`: the sites load nothing from the repository (only installed packages) |
| `sys_path_only` | one of the three | Python only: `true` describes only the file's `sys.path` edits (bgraph already matches unresolved imports anywhere in the repository); cannot be combined with `lines`. A Ruby declaration with it is inert (`$LOAD_PATH` edits need no declaration) |

`none = true` and `loads` are mutually exclusive. An entry whose file does not exist, is neither Python nor Ruby, or matches
no dynamic site (a wrong `lines`) is inert; `bgraph unresolved` lists it as a stale declaration. A file the lexer cannot read
with certainty (`uncertain_scan`) cannot be described away.

```toml
[[dynamic]]
file = "app/plugins.py"
none = true
reason = "load_plugins() imports entry points of installed packages only"

[[dynamic]]
file = "pkg/runtests.py"
loads = ["pkg/**/tests/test_*.py", "pkg/**/tests/__init__.py"]
reason = "the runner only imports the test modules it collects"

[[dynamic]]
file = "lib/mytool/plugin_loader.rb"
loads = ["lib/mytool/plugins/*.rb"]
reason = "require \"mytool/plugins/#{name}\" only loads the bundled plugins"
```

## `[[ruby_autoload]]`

Declares conventional Zeitwerk or Rails `.rb` files whose lazy loads are covered by constant lookups in scanned Ruby
sources and explicit dependencies. The declaration replaces blanket loader edges for those files. Keep its globs scoped
to files that can be analyzed this way. Review the runtime assumptions when loader configuration or framework conventions
change. See [Ruby constant-level autoloading](ecosystems/ruby.md#constant-level-autoloading).

| Key | Required | Value |
|---|---|---|
| `paths` | yes | non-empty list of repository-relative globs matching lazy autoload targets |
| `reason` | yes | why the files' implicit dependencies are covered by the constant graph |

```toml
[[ruby_autoload]]
paths = ["lib/shop/services/**/*.rb"]
reason = "The service classes load lazily and all callers name them as ordinary Ruby constants"
```

## `[dynamic_layer]`

Enables the [dynamic layer](dynamic-layer.md): recorded test dependencies narrow widened selections (and, for JVM, .NET,
Ruby, PHP, Go, Rust, Dart/Flutter and Elixir, precise ones: see [9](dynamic-layer.md#9-jvm-and-net-per-test-class-narrowing),
[10](dynamic-layer.md#10-ruby-per-method-narrowing), [11](dynamic-layer.md#11-php-per-test-file-narrowing),
[12](dynamic-layer.md#12-go-per-test-function-narrowing), [13](dynamic-layer.md#13-rust-per-test-function-narrowing),
[14](dynamic-layer.md#14-dart-and-flutter-per-test-file-narrowing) and [15](dynamic-layer.md#15-elixir-per-test-file-narrowing)). Off by default. It
is a table of its own (not `[dynamic]`) because `[[dynamic]]` is the array of dynamic-import declarations.

| Key | Default | Value |
|---|---|---|
| `ecosystems` | `[]` (off) | ecosystems to narrow: `"python"`, `"node"`, `"jvm"`, `"dotnet"`, `"ruby"`, `"php"`, `"go"`, `"rust"`, `"dart"`, `"elixir"` |
| `python` | `"python"` on PATH | interpreter for `bgraph record` and the Python environment fingerprint; a path with a separator is relative to the repository root |
| `node` | `"node"` on PATH | node executable for `bgraph record` and the Node fingerprint (same rules) |
| `ruby` | `"ruby"` on PATH | Ruby executable for `bgraph record`, the Ruby fingerprint and the parse check of changed files (same rules); its directory is put first on `PATH` for the recorded test processes |
| `php` | `"php"` on PATH | PHP executable for `bgraph record` (it must load Xdebug 3), the PHP fingerprint and the tokenizer cross-check of the function-level refinement (same rules) |
| `go` | `"go"` on PATH | go command for `bgraph record` and the Go fingerprint (same rules) |
| `cargo` | `"cargo"` on PATH | cargo command for `bgraph record` and the Rust fingerprint (same rules; recording also needs `llvm-profdata` and `llvm-cov` via `rustup component add llvm-tools-preview`) |
| `dart` | `"dart"` on PATH | Dart executable for `bgraph record --eco dart`, the Dart fingerprint and `dart analyze` compile validation (same rules) |
| `flutter` | `"flutter"` on PATH | Flutter executable for `bgraph record --eco dart` and the environment fingerprint of Flutter packages (same rules) |
| `elixir` | `"elixir"` on PATH | Elixir executable for `bgraph record --eco elixir`, the Elixir/OTP fingerprint and `Code.string_to_quoted/2` AST verification (same rules; its sibling `mix` is preferred first) |
| `trust_native_env` | `false` | native extension modules of the environment do not make a record incomplete; their versions are in the fingerprint. Records made under the other setting are not used. |

The CLI overrides these with `--dynamic` / `--dynamic=false`, `--python`, `--node`, `--ruby`, `--php`, `--go`, `--cargo`, `--dart`, `--flutter`, `--elixir` and `--trust-native-env`.

```toml
[dynamic_layer]
ecosystems = ["python"]
python = ".venv/bin/python"
```

## `[lockfile]`

| Key | Default | Value |
|---|---|---|
| `level` | `"L1"` | `"L0"`, `"L1"` or `"L2"` |

See [Lockfiles](lockfiles.md) for what each level does and which formats support it. `L2` is narrowing.

## `[precision]`

Optional static-analysis precision settings (all off by default):

| Key | Default | Value |
|---|---|---|
| `semantic_noop` | `false` | `true` or `false`: enable the pure-Go fail-closed semantic no-op diff filter (also `--skip-noop` on CLI), skipping modified source/test files proven to have only non-directive comment or formatting changes while guarding `ReadAsData` fixtures/embeds, Rust `build.rs`, Go `go/parser` self-readers, Python `inspect.getcomments`/`getsource` and JS `Function.prototype.toString()` |
| `ignore_line_shifts` | `false` | `true` or `false`: allow `semantic_noop` to skip comment/formatting-only edits even when token line numbers shift (retaining ASI newline rules and line locks on line-scoped `[[dynamic]]` files) |
| `barrel_narrowing` | `false` | `true` or `false`: let JS/TS pure named re-export barrels narrow runtime named imports directly to leaf modules even when `package.json` does not set `"sideEffects": false` (`import type` / `export type` and `"sideEffects": false` packages narrow automatically without this flag) |

```toml
[precision]
semantic_noop = true
# ignore_line_shifts = false
# barrel_narrowing = false
```

## `[options]`

| Key | Default | Value |
|---|---|---|
| `max_changed` | `5000` | above this many changed files, run the full suite (`diff_too_large`); must be at least 1 |
| `nested_global_inputs` | `"full"` | `"full"` or `"subtree"`: how far a file of the [global widening table](architecture.md#global-inputs-and-harmless-files) below the repository root widens (below) |
| `order` | `"alpha"` | `"alpha"` (alphabetical) or `"fail-fast"` (`previously_failed` + edited tests → 1-hop `RTP_add` diversity → transitive `MinDist <= 10` → widened, dropping zero tests); overridden by `--order` / `order` |
| `strip_coverage` | `false` | `true` or `false`: when `true`, narrowed (non-`full`) `bgraph command` plans disable repo-wide coverage gates (`--no-cov` on `pytest`, `--coverage=false` on `vitest`/`jest`/`bun`, `-cover*` stripped on `go`) while `full` plans keep enforcing coverage |
| `rust_runner` | `""` (`"cargo"`) | `"auto"`, `"cargo"` or `"nextest"`: emit `cargo nextest run` for Rust `lib`/`bin`/`test`/`bench`/`example` targets (`"auto"` detects `.config/nextest.toml`) while always keeping `cargo test --doc` for doc-tests; overridden by `--rust-runner` |
| `python_launcher` | `""` (`"python"`) | `"python"`, `"uv"` or `"poetry"`: default launcher prefix (`uv run` / `poetry run`) for Python `pytest`, `unittest` and `django` commands (overridable per runner or project in `[runner_launcher]`) |

### `nested_global_inputs`

Files of the global widening table (Dockerfiles, Makefiles, `.env` files, toolchain pins, workspace definitions...) select
the full suite wherever they lie (`"full"`, the default). In a monorepo that runs every test of every project when one
service's `Dockerfile` or one child workspace's `pnpm-workspace.yaml` changes.

With `"subtree"` (**narrowing**), such a file below the repository root widens to tier `module` instead, over a subtree:
the directory of its nearest enclosing project when that project is not at the repository root, otherwise its own
directory. Every test unit inside the subtree is selected, including the units of projects nested in it (a child pnpm
workspace's packages, the modules of a `go.work`). The reason stays `global_input`; the detail is the category followed
by `(nested_global_inputs = subtree: scoped to <dir>)`. The ecosystems still classify the file, so a `go.work` also
widens to the modules its `use` directives name outside its directory. A subtree without test units selects nothing.

What stays `full` in both modes: every file at the repository root, `.gitmodules`, and the `ci` category (a nested
`Jenkinsfile` or `azure-pipelines.yml` can run anything).

The trade-off: the mode assumes such a file only affects the tests of its own subtree. That is wrong when a file reaches
outside it, for example a `docker-compose.yaml` that builds sibling services, a Dockerfile whose build context is a parent
directory, or a `Makefile` that runs other directories' tests. Cover those with a `[[rule]]` (rules come first and
override the table), or keep the default.

## `[index]`

Files bgraph must not analyze, typically vendored third-party trees (an upstream C project, a copied PHP application)
whose own suites are not run from this repository. **Narrowing.**

| Key | Required | Value |
|---|---|---|
| `exclude` | yes | non-empty list of globs (`"vendor/upstream/**"`); `**`, `**/*` and a glob matching `bgraph.toml` are rejected |
| `reason` | yes | why no test depends on the analysis of these files |

An excluded file is not analyzed: it is not scanned for imports, and it contributes no project, build, runner config,
test unit or unresolved import (so none of its `dynamic_import`, `uncertain_scan` or `unknown_import` widenings). A
manifest under it (`CMakeLists.txt`, `*.csproj`, `package.json`, `go.mod`...) defines no project.

It still exists as a plain leaf file: an import of an analyzed file resolves to it, and a change to it reaches that
importer and its tests. A changed excluded file that no analyzed file depends on selects nothing: it is never a global
input, a manifest or an unknown file. A `[[rule]]` matching the file still applies (rules come first), and an unresolved
import of an analyzed file still fires on a changed excluded file within its scope.

What a wrong entry costs: a test inside the excluded tree is never selected, and a dependency that only the analysis of
the excluded files would have shown is missed (an excluded file that runs or loads an analyzed file, for example).

```toml
[index]
exclude = ["third_party/freeswitch/**", "third_party/fusionpbx/**"]
reason = "vendored upstream trees; their suites run upstream and no test here goes through them"
```

## `[runner_args]`, `[runner_env]` and `[runner_launcher]`

What your test command adds to a runner beyond the command bgraph composes: build tags, markers, profiles, environment
variables, or virtual-environment launchers. Keys are a runner name (`vitest`, `jest`, `playwright`, `bun`, `mocha`, `ava`,
`node-test`, `pytest`, `unittest`, `django`, `cargo`, `maven`, `gradle`, `sbt`, `mill`, `dotnet`, `go`, `phpunit`, `pest`,
`rspec`, `rails`, `minitest`, `rake`, `cucumber`, `swift`, `ctest`, `meson`, `dart`, `flutter`, `zig-build`, `zig-test`,
`mix`…) or `"<runner>@<project directory>"` for one project of a monorepo (the
directory of the unit's project, repo-relative; it wins over the plain runner key). Values are arrays of arguments for
`[runner_args]`, arrays of `KEY=VALUE` for `[runner_env]`, or `"python"` / `"uv"` / `"poetry"` for `[runner_launcher]`.

```toml
[runner_args]
go = ["-tags=integration"]
"pytest@services/api" = ["-m", "not slow", "-p", "myplugin"]

[runner_env]
go = ["CGO_ENABLED=0"]

[runner_launcher]
"pytest@services/api" = "uv"
"unittest@legacy" = "poetry"
```

Library callers pass the same thing as `Options.RunnerArgs` / `Options.RunnerEnv`; an entry there replaces the
`bgraph.toml` entry with the same key.

They matter to the [dynamic layer](dynamic-layer.md#51-runner-arguments): such arguments can change which code a test
loads (a file compiled only with `-tags integration`, a plugin, a marker), so the recorder runs each unit with its
arguments and environment, and a record is used only while they are unchanged. Flags that only change how a run is
reported, scheduled or timed (`-v`, `-count=1`, `-timeout`, `-n 4`, `--reporter`, `-B`…) are ignored, so adding one does
not invalidate the records. Without the tables, a recording made without your build tags could narrow away a test that
runs a tag-only file.

`bgraph command`, `bgraph.Commands` and the MCP `test_commands` tool apply the resolved `[runner_args]` and
`[runner_env]` entries (`<runner>@<project>` overriding `<runner>`) to each generated runner command using the same per-runner
argument placement as `bgraph record`, and merge `[runner_env]` into `Command.Env` (and `ShellLine`). Pass `--no-runner-args`
(`CommandOptions.NoRunnerArgs` in Go, `no_runner_args: true` in MCP `test_commands`) when a caller injects its own flags and
wants raw runner commands without them.

Placement details:

- `go`: arguments from `-args`, `--args` or `--` on go to the test binary, so they come after the package list.
- `dotnet`: a `--filter` is combined with the class layer's filter (`(yours)&(classes)`). A narrowed project with no
  affected class is only built, and that `dotnet build` keeps only the switches build accepts (`-c`, `-f`, `-r`,
  `-a`/`--arch`, `--os`, `-v`, `-p:`, `--no-restore`, MSBuild switches...).
- `maven`: with a `-Dtest` of your own (in `[runner_args]` or `MAVEN_ARGS`), the class layer does not add its class list;
  narrowed modules run with your `-Dtest`.
- `gradle`: `--tests` is an option of the test task, so it is repeated after every `:<project>:test` task (not after the
  `testClasses` task of a project with no affected class). Gradle requires both the command-line `--tests` patterns and
  the class layer's build-script filter to match a test, so both narrowings apply.
- `cargo`: target selectors (`--lib`, `--bins`, `--all-targets`...) are left out of the separate `cargo test --doc` command.
- `ctest`: arguments after `--` go to the test executables (CTest 4.4 or later). `meson`: they are passed as
  `--test-args`.
- `dart`, `flutter`: all arguments go before the test paths (these runners have no pass-through).
- `mix`: all arguments go before the test paths (`mix test` has no pass-through), on whole-project commands too.
- `zig-build`, `zig-test`: arguments go after the build step or the test file (`zig build test <args>`, `zig test <file> <args>`).
