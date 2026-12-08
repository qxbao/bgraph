# Elixir (Mix / ExUnit)

bgraph selects affected `mix test` ExUnit test files one test file at a time. Elixir module declarations, aliases,
protocols, and compile-time resources are extracted natively in Go by bgraph's Elixir lexer and scanner; bgraph never
runs `mix` or the Erlang VM to decide.

## At a glance

| | |
|---|---|
| Granularity | One ExUnit test file per unit; one whole-project unit when `mix.exs` cannot be interpreted statically |
| Unit IDs | Repo-relative path of the test file, e.g. `apps/core/test/math_test.exs`; `<elixir-all-tests:DIR>` for a whole-project unit, e.g. `<elixir-all-tests:.>` |
| Runners | `mix test` (ExUnit) |
| Manifests and configuration | `mix.exs`, `config/*.exs` (and custom `config_path`), `.formatter.exs`, `.credo.exs`, `.dialyzer_ignore.exs` |
| Lockfile | `mix.lock` at [L1](../lockfiles.md) (falls back to L0 on opaque manifests or parse errors) |
| Dynamic layer | Per-test-file narrowing via BEAM `:cover` (`elixir-cover-1`, off by default; [dynamic layer §15](../dynamic-layer.md#15-elixir-per-test-file-narrowing)) |

## Supported layouts

- **Standalone Mix projects.** Any directory containing a `mix.exs` (outside `_build/`, `deps/`, `.elixir_ls/`,
  `node_modules/`, and test/fixture directories such as `test/`, `fixtures/`, `priv/`).
- **Umbrella applications.** A root `mix.exs` declaring `apps_path: "apps"` owns child applications under
  `<apps_path>/*/mix.exs`. Sibling dependencies declared with `{:core, in_umbrella: true}` and local path dependencies
  declared with `{:shared, path: "../shared"}` link modules and protocol implementations across projects while keeping
  unrelated sibling applications isolated.
- **Custom `config_path`, `lockfile`, `test_paths`, and `test_pattern`.** Literal values in `mix.exs` are followed
  (including umbrella children pointing at `../../config/config.exs` and `../../mix.lock`, and `elixirc_paths(:test)`
  support directories).
- **Mixed repositories.** An Elixir or Phoenix application alongside a Node (`assets/package.json`), Python, or other
  project is supported. Subtrees holding another ecosystem's manifest and no `.ex`/`.exs` files are not claimed by
  Elixir, and Elixir widenings (`mix.exs`, `mix.lock`, `config/*.exs`) carry `Eco = "elixir"` so they select only
  Elixir units.
- A repository with no `mix.exs` returns immediately at zero cost: stray `.ex`/`.exs` files are left to the general
  rules.

## Test units

A file under a Mix project is a test unit when it lies under one of the project's `test_paths` (default `["test"]`),
matches `test_pattern` (default `"*_test.exs"`), and is neither `test_helper.exs` nor under a support directory
(`test/support/` or a test-scoped `elixirc_paths` directory).

**Whole-project unit.** When `mix.exs` cannot be lexed cleanly or uses computed (non-literal) `apps_path`, `test_paths`,
`test_pattern`, `deps:` (expressions outside literal dep tuples and local helper concatenations; a version requirement
returned by a local zero-argument helper whose every clause is a plain string, as in plug, is literal enough), or `path:`
dependencies, the project gets a single whole-suite unit `<elixir-all-tests:DIR>` (`Whole: true`) instead of individual
file units. It is selected whenever anything is selected or widened.

## What a unit depends on

- **Test infrastructure.** Every test unit in a Mix project depends implicitly on `<test_path>/test_helper.exs`, all
  `.ex`/`.exs` files under `<test_path>/support/`, and any non-`lib` directories listed in literal `elixirc_paths`
  clauses (including directories outside `test/`, such as `support/`).
- **Module references.** `alias` (including multi-alias `alias Foo.{A, B}` and `as:` short aliases, scoped per
  `defmodule` including one-line `defmodule ..., do:`), `import`, `require`, `use`, `defdelegate ..., to:`,
  `@behaviour`/`@behavior`/`@impl`, structs (`%Foo.Bar{}`), qualified calls (`Foo.Bar.baz()`), bare module aliases,
  `:Elixir.<Mod>` atoms, module calls inside `#{...}` string/sigil interpolations, and static `Module.concat` / 3-arity
  `apply` link to every file defining that module (`defmodule` / `defprotocol`) in the project and its transitive visible
  `in_umbrella` and `path:` dependencies.
- **Protocol implementations.** `defimpl Proto, for: Target` (single target or list of targets) is indexed by both
  `Proto` and `Target`: callers referencing either the protocol or an implemented struct depend on the `defimpl` file.
- **Compile-time resources, templates, and script loads.** `@external_resource`, `Code.require_file`, `Code.eval_file`,
  `EEx.eval_file`, and `EEx.function_from_file` with a literal path or `Path.join` / `Path.expand` anchored at `__DIR__`
  emit `fixture_data` edges (or `import` edges for `.ex`/`.exs` files). Phoenix `embed_templates "page_html/*"` (with
  optional literal `root:`) emits a `pattern` edge relative to the declaring file.

## Changes to manifests, configuration and lockfiles

`mix.exs` and `config/*.exs` are lexed into canonical token streams, so comment-only and blank-line edits do not widen.

| Change | Effect |
|---|---|
| `mix.exs`, comment-only or blank-line edit | none |
| `mix.exs`, semantic change, addition, or removal | `module`, `manifest_changed` (or `config_is_code` if opaque): the project, all child apps if it is an umbrella root, and every transitive `in_umbrella` / `path:` consumer |
| `mix.lock` | `module`, `lock_changed` at [L1](../lockfiles.md#level-l1): Mix projects (and umbrella children) whose resolved Hex/Git dependency closure changed, plus transitive `in_umbrella` / `path:` consumers; falls back to L0 on opaque `mix.exs` manifests or parse errors |
| `config/*.exs` (or custom `config_path`), comment-only edit | none |
| `config/*.exs` (or custom `config_path`), semantic change | `module`, `test_config_changed`: every owning Mix project, umbrella children, and transitive consumers |
| `src/**/*.{erl,hrl,xrl,yrl}` under a Mix project | `module`, `unknown_file`: the project, umbrella children, and transitive `in_umbrella` / `path:` consumers |
| Unreferenced templates (`.eex`, `.heex`, `.leex`, `.sface`) or `priv/**` assets under a Mix project | `module`, `unreferenced_file`: the project, umbrella children, and transitive `in_umbrella` / `path:` consumers (files wired via `@external_resource`, `EEx.*_file`, or `embed_templates` stay selective) |
| `.formatter.exs`, `.credo.exs`, `.dialyzer_ignore.exs` at a project root | none |

All Elixir manifest, lockfile, and configuration widenings set `Eco = "elixir"` and exact project scope (`Exact: true`)
unless the manifest itself is unreadable.

## Unresolved and uncertain imports

| Situation | Effect |
|---|---|
| Dynamic `use <expr>` | `dynamic_import` at module tier scoped to the project/umbrella (`**/*.ex`, `**/*.exs`; unreferenced test files skipped) |
| Unresolved module reference (`alias`/`import`/`require`/`use`/call) matching a visible repository module namespace (or in a project with no external deps), excluding pure prefix `alias` and names under a standard-library namespace (`Mix.Project`, `ExUnit.Case`; a repository module there, such as a `Mix.Tasks.*` task, is linked like any other) | `unknown_import` at module tier (`**/*.ex`, `**/*.exs`; may be macro-generated) |
| Dynamic `Module.concat` / `Module.safe_concat`, 3-arity `apply` (parenthesized, parenthesis-free, or piped) with a non-literal or interpolated module, `unquote(mod).fun()`, a remote call on a runtime value (`mod.run()`, `impl().call(x)`, `@adapter.call()`, `opts[:mod].f()`: the usual dispatch to an implementation chosen in config), or `Code.compile_file` / `eval_string` / `eval_quoted` | `dynamic_import` at module tier scoped to the project/umbrella (`**/*.ex`, `**/*.exs`; unreferenced test files skipped) |
| Computed `@external_resource`, `Code.require_file`, `Code.eval_file`, `EEx.eval_file`, `EEx.function_from_file`, or `embed_templates` path | `dynamic_import` at module tier without extension filter (can read non-Elixir data files) |
| Unterminated string/heredoc/sigil, unbalanced brackets, invalid UTF-8, or oversized file | `uncertain_scan` at module tier (`**/*.ex`, `**/*.exs`; also fires on test files) |
| `.ex`/`.exs` file outside every Mix project in a repository that has a `mix.exs` | `full`, `unreferenced_file` unless referenced in the graph |

`bgraph unresolved` lists these sites.

## Running the selection

`bgraph command` emits one `mix test` command per Mix project directory (e.g. `.` or `apps/core`), passing test paths
relative to that project directory. Long file lists exceeding `MaxArgChars` (8,000 characters by default) are split into
batches; whole-project units (`<elixir-all-tests:DIR>`) or files outside the project fall back to `mix test`.

For a change to `apps/core/lib/core/calc.ex` in an umbrella where `apps/web` depends on `:core` (`in_umbrella: true`),
bgraph prints:

```sh
# scope: graph
(cd apps/core && mix test test/calc_test.exs)
(cd apps/web && mix test test/controller_test.exs)
```

## Addressing units in bgraph.toml

In a [`[[rule]]`](../configuration.md#rule), use a test file path (the unit ID, e.g. `apps/core/test/calc_test.exs`), a
glob over test files (`apps/core/test/**/*_test.exs`), a project directory (`apps/core`), or a whole-project unit ID
such as `<elixir-all-tests:apps/core>`. A target that matches no unit makes the selection full.

## Known gaps and over-selection

- `mix.lock` is compared at L1 per Mix project (umbrella apps whose resolved Hex/Git closure is unchanged select
  nothing), but falls back to L0 when `mix.exs` has computed dependencies or when `mix.lock` does not parse; within an
  affected project, L2 per-module external import narrowing is not modeled.
- Every `.ex`/`.exs` file under `test/support/` (and non-`lib` literal `elixirc_paths`) is linked implicitly to every
  test in that Mix project, so editing a support helper selects all tests of that project.
- Macro-generated modules (`defmodule unquote(name)`) cannot be resolved statically; unresolved references targeting an
  in-repository namespace (or any project with no external dependencies) and `unquote(mod).fun()` widen conservatively.
- Mix-compiled Erlang/Leex/Yecc sources (`src/**/*.{erl,hrl,xrl,yrl}`) and unreferenced templates (`.eex`, `.heex`,
  `.leex`, `.sface`) or `priv/**` assets widen to their project and transitive `in_umbrella` / `path:` consumers unless
  wired via `@external_resource`, `EEx.*_file`, `embed_templates`, or a `[[rule]]`.
- `mix.exs` dependencies built by expressions outside literal dep tuples and local helper concatenations fall back to
  a whole-project `<elixir-all-tests:DIR>` unit.

## See also

- [Architecture](../architecture.md)
- [Configuration](../configuration.md)
- [Lockfiles](../lockfiles.md)
- [Dynamic layer](../dynamic-layer.md#15-elixir-per-test-file-narrowing)
- [Roadmap](../roadmap.md)
- [Mix documentation](https://hexdocs.pm/mix/Mix.html)
- [ExUnit documentation](https://hexdocs.pm/ex_unit/ExUnit.html)
