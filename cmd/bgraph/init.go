package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/agent"
)

type initJSON struct {
	bgraph.InitReport
	AgentChanges []agent.Change `json:"agent_changes,omitempty"`
	Notes        []string       `json:"notes,omitempty"`
}

// runInit implements `bgraph init`: synthesize a validated, zero-placeholder bgraph.toml tailored to the repository,
// optionally writing it to disk (--write, --force) and installing coding-agent guidance (--agent).
func runInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bgraph init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "directory inside the repo")
	stateDir := fs.String("state-dir", "", "durable state and cache directory (overrides $BGRAPH_CACHE_DIR and user cache dir)")
	write := fs.Bool("write", false, "write synthesized bgraph.toml to the repository root (default: print preview to stdout)")
	force := fs.Bool("force", false, "overwrite an existing bgraph.toml when --write is set")
	withAgent := fs.Bool("agent", false, "also install coding-agent guidance (CLAUDE.md / AGENTS.md) when --write is set")
	asJSON := fs.Bool("json", false, "in JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "init: extra arguments: %v\n", fs.Args())
		return 2
	}

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, *root, bgraph.Options{StateDir: *stateDir, OneShot: true})
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	defer closeIndex(ix, stderr)

	rep, err := ix.Init(ctx, bgraph.InitOptions{Write: *write, Force: *force})
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}

	var agentChanges []agent.Change
	var notes []string
	if *withAgent {
		if *write {
			agentChanges, err = agent.Install(ix.Root(), agent.InstallOptions{})
			if err != nil {
				fmt.Fprintln(stderr, "error:", err)
				return 1
			}
		} else {
			notes = append(notes, "dry-run preview: pass --write to write bgraph.toml and install agent guidance")
		}
	}

	if *asJSON {
		return printJSON(stdout, stderr, initJSON{
			InitReport:   rep,
			AgentChanges: agentChanges,
			Notes:        notes,
		})
	}

	if !*write {
		for _, n := range notes {
			fmt.Fprintln(stderr, "note:", n)
		}
		text := rep.TOML
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		fmt.Fprint(stdout, text)
		return 0
	}

	action := "created"
	if rep.Overwritten {
		action = "updated"
	}
	fmt.Fprintf(stdout, "%-9s %s\n", action, rep.Path)
	for _, c := range agentChanges {
		if c.Note != "" {
			fmt.Fprintf(stdout, "%-9s %s (%s)\n", c.Action, c.Path, c.Note)
		} else {
			fmt.Fprintf(stdout, "%-9s %s\n", c.Action, c.Path)
		}
	}
	return 0
}
