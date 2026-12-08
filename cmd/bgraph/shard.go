package main

import (
	"flag"
	"fmt"
	"io"
	"strconv"

	"github.com/qxbao/bgraph/internal/runner"
)

// triBoolFlag is a boolean flag with three states: unset (follow bgraph.toml), forced on, or forced off (=false).
type triBoolFlag struct {
	set bool
	val bool
}

func (f *triBoolFlag) register(fs *flag.FlagSet, name, usage string) {
	fs.Var(f, name, usage)
}

func (f *triBoolFlag) IsBoolFlag() bool { return true }

func (f *triBoolFlag) String() string {
	if !f.set {
		return ""
	}
	return strconv.FormatBool(f.val)
}

func (f *triBoolFlag) Set(v string) error {
	b, err := strconv.ParseBool(v)
	if err != nil {
		return err
	}
	f.set = true
	f.val = b
	return nil
}

func (f triBoolFlag) forceOn() bool  { return f.set && f.val }
func (f triBoolFlag) forceOff() bool { return f.set && !f.val }

func validateCommandShardFlags(shardSpec string, matrixJSON bool, maxShards, minUnits int, stderr io.Writer) (shardIdx, shardTot int, ok bool) {
	if shardSpec != "" && matrixJSON {
		fmt.Fprintln(stderr, "command: --shard and --matrix-json are mutually exclusive")
		return 0, 0, false
	}
	if maxShards < 1 {
		fmt.Fprintf(stderr, "invalid --max-shards: %d (want >= 1)\n", maxShards)
		return 0, 0, false
	}
	if minUnits < 1 {
		fmt.Fprintf(stderr, "invalid --min-units-per-shard: %d (want >= 1)\n", minUnits)
		return 0, 0, false
	}
	if shardSpec != "" {
		idx, tot, err := runner.ParseShardSpec(shardSpec)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 0, 0, false
		}
		return idx, tot, true
	}
	return 0, 0, true
}
