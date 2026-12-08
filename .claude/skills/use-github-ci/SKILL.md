---
name: use-github-ci
description: Verify bgraph changes on GitHub Actions instead of the developer machine. Push to the `verify` branch, pick or narrow the runs (real-toolchain smoke via `Verify`, sharded T2 and dynamic-layer evaluation via `Verify (evaluation)`), watch them without polling, read logs and artifacts, triage red jobs (bgraph bug vs harness bug vs flaky), fix, and rerun only what changed. Use whenever a change needs real toolchains (zig, mix, sbt, mill, cargo, dart, flutter...), an ecosystem evaluation (T1/T2/hybrid T2/guard rate/replay), or anything heavier than `go vet` and `go test ./...`.
---

The canonical version of this skill lives in `.agents/skills/use-github-ci/SKILL.md` (shared with other agents).
Read that file in full now and follow it; edit only that file when the workflow changes.
