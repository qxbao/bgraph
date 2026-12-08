package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/qxbao/bgraph/internal/evalkit"
)

// cmdLock replays a repository's lockfile commits (docs/evaluation.md, "Lockfile replay"). Exit 1 on a violation, 3 when a
// repository has no evidence.
func cmdLock(ctx context.Context, args []string) (int, error) {
	fs := flag.NewFlagSet("lock", flag.ExitOnError)
	manPath := fs.String("manifest", "", "lockfile replay manifest (evalkit/manifest/t2-lock-<eco>.json)")
	dir := fs.String("dir", filepath.Join(evalkit.EvalDir(), "lock"), "root directory (checkouts, tools, state, virtual environments)")
	out := fs.String("out", "", "report directory (default <dir>/out)")
	repos := fs.String("repos", "", "only these repos (name or directory, comma-separated)")
	run := fs.Bool("run-tests", false, "install and run the poisoned suite when the selection does not hold every unit (default: selections only)")
	shard := fs.String("shard", "", "K/N: replay only every N-th lockfile commit, starting at the K-th")
	budget := fs.Duration("budget", 0, "stop starting new commits after this long (0 = no limit)")
	fs.Parse(args)
	if *manPath == "" {
		return 2, fmt.Errorf("lock: --manifest is required")
	}
	sk, sn, err := evalkit.ParseShard(*shard)
	if err != nil {
		return 2, err
	}
	if *out == "" {
		*out = filepath.Join(*dir, "out")
	}
	if err := evalkit.SetupHermeticEnv(filepath.Join(*dir, "gitcfg")); err != nil {
		return 2, err
	}
	man, err := evalkit.LoadLockManifest(*manPath)
	if err != nil {
		return 2, err
	}
	var sel []string
	if *repos != "" {
		sel = strings.Split(*repos, ",")
	}
	var dl time.Time
	if *budget > 0 {
		dl = time.Now().Add(*budget)
	}
	r := evalkit.RunLock(ctx, evalkit.LockConfig{Dir: *dir, Out: *out, Manifest: man, Repos: sel, RunTests: *run, Shard: sk, Shards: sn,
		Deadline: dl, Log: logger(*out)})
	if err := evalkit.WriteLock(*out, r); err != nil {
		return 2, err
	}
	fmt.Print(evalkit.LockSummary(r))
	switch {
	case r.Violations() > 0:
		return 1, nil
	case len(evalkit.LockIncomplete(r)) > 0:
		return 3, nil
	}
	return 0, nil
}

// cmdLockMerge merges the lock.json of several shards.
func cmdLockMerge(args []string) (int, error) {
	fs := flag.NewFlagSet("lock-merge", flag.ExitOnError)
	out := fs.String("out", "lock-merged", "report directory")
	fs.Parse(args)
	parts, err := evalkit.LoadLockResults(fs.Args())
	if err != nil {
		return 2, err
	}
	if len(parts) == 0 {
		return 2, fmt.Errorf("lock-merge: no lock.json under %v", fs.Args())
	}
	m := evalkit.MergeLock(parts)
	if err := evalkit.WriteLock(*out, m); err != nil {
		return 2, err
	}
	sum := evalkit.LockSummary(m)
	if err := os.WriteFile(filepath.Join(*out, "summary.md"), []byte(sum), 0o644); err != nil {
		return 2, err
	}
	fmt.Print(sum)
	switch {
	case m.Violations() > 0:
		return 1, nil
	case len(evalkit.LockIncomplete(m)) > 0:
		return 3, nil
	}
	return 0, nil
}
