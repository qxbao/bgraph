package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/qxbao/bgraph/internal/evalkit"
)

// cmdT2Merge merges the t2.json files of sharded T2 runs (one per CI job) into one report: <out>/t2.json, t2.md and summary.md
// (the CI step summary). Exit status: 1 when a mutant killed by the full suite is missed by bgraph's selection, 3 when a repository
// has no usable evidence (an error, or no killed mutant), 0 otherwise.
func cmdT2Merge(args []string) (int, error) {
	fs := flag.NewFlagSet("t2-merge", flag.ExitOnError)
	out := fs.String("out", "t2-merged", "report directory")
	allowIncomplete := fs.Bool("allow-incomplete", false, "exit 0 when evidence is missing (still exit 1 on a violation)")
	fs.Parse(args)
	if fs.NArg() == 0 {
		return 2, fmt.Errorf("t2-merge: give the shard directories or t2.json files")
	}
	parts, files, err := evalkit.LoadT2Results(fs.Args())
	if err != nil {
		return 2, err
	}
	if len(parts) == 0 {
		return 2, fmt.Errorf("t2-merge: no t2.json under %v", fs.Args())
	}
	q := evalkit.MergeT2(parts)
	if err := evalkit.WriteT2(*out, q); err != nil {
		return 2, err
	}
	sum := evalkit.T2Summary(q) + fmt.Sprintf("\nMerged %d shard report(s).\n", len(files))
	if err := os.WriteFile(filepath.Join(*out, "summary.md"), []byte(sum), 0o644); err != nil {
		return 2, err
	}
	fmt.Println(sum)
	switch {
	case q.Violations > 0:
		return 1, nil
	case len(evalkit.T2Incomplete(q)) > 0 && !*allowIncomplete:
		return 3, nil
	}
	return 0, nil
}
