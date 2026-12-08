---
name: use-github-ci
description: Verify bgraph changes on GitHub Actions instead of the developer machine. Push to the `verify` branch, pick or narrow the runs (real-toolchain smoke via `Verify`, sharded T2 and dynamic-layer evaluation via `Verify (evaluation)`), watch them without polling, read logs and artifacts, triage red jobs (bgraph bug vs harness bug vs flaky), fix, and rerun only what changed. Use whenever a change needs real toolchains (zig, mix, sbt, mill, cargo, dart, flutter...), an ecosystem evaluation (T1/T2/hybrid T2/guard rate/replay), or anything heavier than `go vet` and `go test ./...`.
---

# Verifying on GitHub CI

Heavy verification never runs on the developer machine. Locally: `gofmt -l`, `go vet ./...`, `go test ./...`, and light
`bgraph` CLI calls on a clone. Everything that installs a toolchain, clones evaluation repositories or runs their suites goes
to GitHub Actions through the `verify` branch. The repository is public, so hosted runners are free and jobs can fan out.

## 1. The two workflows

Both run on a push to `verify` or by hand (`workflow_dispatch`), never in the regular CI. A new push to `verify` cancels the
in-progress runs of the same workflow (concurrency group per ref).

| Workflow | File | What it checks | Inputs |
|---|---|---|---|
| `Verify` | `.github/workflows/verify.yml` | Smoke: a sample repository per ecosystem (`.github/verify/samples/<eco>.txtar`, driven by `.github/verify/lib.sh`); `affected`/`command --json` match expectations, every printed command passes with the real toolchain, the dynamic layer records and narrows, an injected fault fails the kept commands. ~10–20 min. | `ecosystems` (`zig,elixir,scala,rust,dart` or `all`) |
| `Verify (evaluation)` | `.github/workflows/verify-eval.yml` | `plan` → one job per repository and shard → `report`. Static T2 (`bgraph-eval t2 --shard K/N`), and for `<base>-dyn` the hybrid T2 and guard rate of a dynamic layer (one unsharded job per repository). ~1–2 h. | `ecosystems` (default `T2_CI_ECOS`), `shards` (default 4), `repos` (names or checkout dirs) |

Plugging in another ecosystem or layer: follow the header comment of `verify-eval.yml` (manifest `evalkit/manifest/t2-<eco>.json`
with a `toolchain` map, add to `T2_CI_ECOS`, toolchain steps keyed on `matrix.eco`).

## 2. Push and choose what runs

Work happens on a branch in its own worktree; `verify` is a throwaway pointer, so force-push to it:

```sh
git -C <worktree> push -f origin <branch>:verify
```

A push starts **both** workflows on everything. When only part of the code changed, cancel the full evaluation and dispatch
the subset (the smoke run is cheap; let it run):

```sh
gh run list -R qxbao/bgraph --branch verify --limit 4 --json databaseId,name,status,headSha
gh run cancel <evaluation run id> -R qxbao/bgraph
gh workflow run verify-eval.yml -R qxbao/bgraph --ref verify -f ecosystems=rust-dyn            # one ecosystem
gh workflow run verify-eval.yml -R qxbao/bgraph --ref verify -f ecosystems=scala -f repos=os-lib
gh workflow run verify.yml -R qxbao/bgraph --ref verify -f ecosystems=dart
```

Before pushing (to `verify` or to a PR), run what the regular CI runs (`.github/workflows/ci.yml`): `gofmt -l .`,
`go vet ./...` and `staticcheck ./...` for each of `GOOS=windows`, `linux` and `darwin`, then `go test ./...`. A red unit
test wastes a 2-hour run, and a lint finding (staticcheck SA6001 in evaluation code) has failed a release PR on all three
operating systems.

## 3. Wait without polling

Start one background watcher per run and work on something else; do not chain `sleep`s:

```sh
gh run watch <id> -R qxbao/bgraph --interval 300 >/dev/null 2>&1
gh run view <id> -R qxbao/bgraph --json conclusion,jobs \
  --jq '"run: \(.conclusion)", (.jobs[] | select(.conclusion!="success") | "\(.conclusion)\t\(.name)\t\(.databaseId)")'
```

(run in the background; it prints the failed jobs with their ids when the run ends). If a shard runs far past its expected
time, look at its live log instead of waiting: a hung shard is a harness bug (see §5), not patience.

## 4. Read the results

- **Logs.** `gh api --allow-escape-sequences repos/qxbao/bgraph/actions/jobs/<job id>/logs > job.log`, without the flag
  the call fails on ANSI escapes. Save to the scratchpad and `grep`; lines start with a 29-char timestamp (`cut -c30-`).
  Useful anchors: `##[error]`, `VIOLATION`, `| repo | eco |` (result tables), `why the layer was skipped`,
  `per-function oracle`, `record:`.
- **Artifacts.** `gh api repos/qxbao/bgraph/actions/runs/<id>/artifacts --jq '.artifacts[].name'`, then
  `gh run download <id> -R qxbao/bgraph -n <name> -D <new empty dir>`. `t2-merged` holds the merged static report;
  `t2-<eco>-<repo>-KofN` a shard; `dyn-<base>-<repo>` the hybrid `t2.json`/`t2.md`/`run.log` of a dynamic layer, with per
  mutant `static`/`hybrid` selections (`filtered`, `removed`, `missed`), `red_fns`, `violations`.
- **Exit codes of the report job.** 1: a killed mutant missed by the selection (safety violation). 3: a repository with no
  evidence (an error or no killed mutant) or a dynamic-layer violation.
- **What to report.** Per repository: killed mutants, violations, full widenings, median selected/units; for a layer also
  records usable, mutants narrowed, units removed, skip reasons, guard accept rate. A green run with median 1.000 is safe
  but says nothing about precision; say why the selection is the whole suite.

## 5. Triage a red job before touching bgraph

A violation is the one unacceptable outcome, so find the root cause; never relax a check to get green. Sort it first:

- **Harness bug** (the most common): the oracle and the selection disagree on names or state. Seen so far: libtest's
  `name - should panic` vs the filter's `name`; a toolchain step (`pub get`) rewriting tracked files so `record` refuses a
  dirty tree; the mutant only in the commit while the layer's compile check reads the working tree; sbt 2's incremental
  `test` (use `testFull`); a timed-out runner whose children keep the output pipes open (kill the process group, set
  `cmd.WaitDelay`); a crashed test binary with no failing function named (rerun with the hybrid filter on the mutated
  tree). Check the selection's actual contents in the artifact before believing the miss.
- **bgraph bug**: the selection really drops a red test, or a feature is inert on real repositories (e.g. every Rust
  record unusable because `Cargo.lock` was untracked). Fix in bgraph with a unit test and doc update, keep fail-closed.
- **Expected by design**: a fail-closed widening (dynamic dispatch, unresolved references), a guard refusing a change
  outside function bodies. Explain it; do not "fix" it. Confirm with `bgraph affected` on a clone at R, not with
  `bgraph dependents`, which ignores widenings.
- **Flaky / infra**: a download or cache failure, a runner lost. Rerun the failed jobs only:
  `gh run rerun <id> -R qxbao/bgraph --failed`.

Then fix, run the local checks, push to `verify` again and rerun only the affected ecosystems (§2). Keep one commit per
cause, with the evidence (run id, mutant id) in the message.

## 6. After green

- Write the numbers into `docs/evaluation.md` (CI results section) with links to the run ids.
- Merging into `dev`/`main`, tagging or releasing are separate decisions: ask the user unless they already said so.
- `verify` stays as it is; it is overwritten by the next force-push.
