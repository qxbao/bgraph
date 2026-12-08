package bgraph_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/qxbao/bgraph"
	"github.com/qxbao/bgraph/agent"
)

func ageBenchTree(b *testing.B, root string, age time.Duration) {
	b.Helper()
	past := time.Now().Add(-age)
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		return os.Chtimes(p, past, past)
	})
	if err != nil {
		b.Fatal(err)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chtimes(dirs[i], past, past); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkMCPWarmWorkTree measures back-to-back MCP tool calls (affected_tests -> test_commands -> explain_selection)
// on an open Index with an unchanged working tree (files aged past the 2s racy-git window).
func BenchmarkMCPWarmWorkTree(b *testing.B) {
	dir, _, _ := buildSyntheticMonorepo(b, 10, 15, 10, 10)
	// Introduce an unstaged working-tree edit and age timestamps >2s to model a settled working tree.
	editPath := filepath.Join(dir, "go", "pkg00", "f00.go")
	if err := os.WriteFile(editPath, []byte("package pkg00\nfunc F00() int { return 777 }\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	ageBenchTree(b, dir, 10*time.Second)

	ctx := context.Background()
	ix, err := bgraph.Open(ctx, dir, bgraph.Options{StateDir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	defer ix.Close()
	tools := agent.NewTools(ix)

	// Warm up once (populates WorkTree freshness probe, DefaultBase/Refs probe, and per-eco memo).
	aff, err := tools.Affected(ctx, agent.AffectedInput{})
	if err != nil || aff.TestsTotal == 0 {
		b.Fatalf("warm-up Affected failed: total=%d err=%v", aff.TestsTotal, err)
	}
	target := aff.Tests[0].Unit
	if _, err := tools.TestCommands(ctx, agent.TestCommandsInput{}); err != nil {
		b.Fatal(err)
	}
	if _, err := tools.Explain(ctx, agent.ExplainInput{Target: target}); err != nil {
		b.Fatal(err)
	}

	b.Run("affected_tests", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			out, err := tools.Affected(ctx, agent.AffectedInput{})
			if err != nil || out.TestsTotal == 0 {
				b.Fatalf("Affected failed: %v", err)
			}
		}
	})
	b.Run("test_commands", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			out, err := tools.TestCommands(ctx, agent.TestCommandsInput{})
			if err != nil || len(out.Commands) == 0 {
				b.Fatalf("TestCommands failed: %v", err)
			}
		}
	})
	b.Run("explain_selection", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			out, err := tools.Explain(ctx, agent.ExplainInput{Target: target})
			if err != nil || len(out.Lines) == 0 {
				b.Fatalf("Explain failed: %v", err)
			}
		}
	})
	b.Run("mcp_3call_sequence", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if _, err := tools.Affected(ctx, agent.AffectedInput{}); err != nil {
				b.Fatal(err)
			}
			if _, err := tools.TestCommands(ctx, agent.TestCommandsInput{}); err != nil {
				b.Fatal(err)
			}
			if _, err := tools.Explain(ctx, agent.ExplainInput{Target: target}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
