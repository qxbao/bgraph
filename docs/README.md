# bgraph documentation

| Page | What it covers |
|---|---|
| [Architecture](architecture.md) | How a selection is computed: the fail-closed contract, the file & contract graph, scope tiers, every widening reason, caches |
| [Configuration](configuration.md) | `bgraph.toml` reference: `[[rule]]`, `[[generated]]`, `[[config]]`, `[[dynamic]]`, `[[ruby_autoload]]`, `[dynamic_layer]`, `[lockfile]`, `[precision]`, `[index]`, `[runner_args]`, `[runner_env]`, `[runner_launcher]`, `[options]` |
| [bgraph.example.toml](bgraph.example.toml) | An annotated example of every `bgraph.toml` key |
| [CLI](cli.md) | Commands, flags, JSON output, exit codes, pre-edit `impact`, `init`, LPT sharding, 3-state shadow audits, `serve` daemon, the MCP server |
| [Coding agents](agents.md) | Making agents run the affected tests: `bgraph agent install`, the 7 MCP v3 tools, token budgets, `bgraph serve`, the hook, the Go API |
| [Lockfiles](lockfiles.md) | Lockfile levels L0 / L1 / L2 across Node, Rust, Python, Ruby, Go, .NET and Elixir |
| [Dynamic layer](dynamic-layer.md) | Optional narrowing with recorded test dependencies across 10 ecosystems (Python, Node, JVM, .NET, Ruby, PHP, Go, Rust, Dart/Flutter, Elixir) and `uRTS` config slicing |
| [Roadmap](roadmap.md) | Ecosystems, runners, lockfiles and dynamic-layer work that may come next, with status and priority |
| [Evaluation](evaluation.md) | How soundness is tested (fixtures, FAIL_TO_PASS, mutation, provider checks) and the results |
| [Benchmarks](benchmarks.md) | Comparison with general code-graph tools (codegraph, GitNexus, graphify) |
| [Shadow-mode workflow](ci/shadow-github-actions.yml) | A GitHub Actions workflow that audits selections against full runs |
| [Selection workflow](ci/select-github-actions.yml) | A GitHub Actions workflow that runs only the affected tests with the `qxbao/bgraph` action |
| [Records workflow](ci/record-github-actions.yml) | A GitHub Actions workflow that records dynamic-layer records nightly and audits the dynamic layer on pull requests |
| [GitLab CI / Buildkite / CircleCI](ci/gitlab-ci.yml) | Ready-to-adapt templates for [GitLab CI](ci/gitlab-ci.yml), [Buildkite](ci/buildkite.pipeline.yml) and [CircleCI](ci/circleci-config.yml) |

## Ecosystems

| Ecosystem | Granularity | Page |
|---|---|---|
| Node (JS/TS) | test file | [ecosystems/node.md](ecosystems/node.md) |
| Python | test file (or directory for collection hooks) | [ecosystems/python.md](ecosystems/python.md) |
| Rust | Cargo target | [ecosystems/rust.md](ecosystems/rust.md) |
| JVM (Maven, Gradle, sbt, Mill) | module / project | [ecosystems/jvm.md](ecosystems/jvm.md) |
| .NET | MSBuild project | [ecosystems/dotnet.md](ecosystems/dotnet.md) |
| Go | package | [ecosystems/go.md](ecosystems/go.md) |
| PHP | Composer project | [ecosystems/php.md](ecosystems/php.md) |
| Ruby | test file (including Cucumber features) | [ecosystems/ruby.md](ecosystems/ruby.md) |
| Swift | SwiftPM test target or package | [ecosystems/swift.md](ecosystems/swift.md) |
| C and C++ | registered test or build project | [ecosystems/cpp.md](ecosystems/cpp.md) |
| Dart / Flutter | test file | [ecosystems/dart.md](ecosystems/dart.md) |
| Elixir | test file | [ecosystems/elixir.md](ecosystems/elixir.md) |
| Zig | test root or Zig project | [ecosystems/zig.md](ecosystems/zig.md) |
