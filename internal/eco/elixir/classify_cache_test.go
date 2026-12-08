package elixir

import (
	"context"
	"path"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/tree"
)

type mixCountTree struct {
	tree.Tree
	filesCalls    atomic.Int64
	manifestReads atomic.Int64
}

func (c *mixCountTree) Files() []string {
	c.filesCalls.Add(1)
	return c.Tree.Files()
}

func (c *mixCountTree) Read(p string) ([]byte, error) {
	if path.Base(p) == "mix.exs" {
		c.manifestReads.Add(1)
	}
	return c.Tree.Read(p)
}

func TestClassifyChangeCachesRepoPerTree(t *testing.T) {
	baseMap := map[string]string{
		"mix.exs":                `defmodule Root.MixProject do use Mix.Project; def project, do: [apps_path: "apps"] end`,
		"apps/a/mix.exs":         `defmodule A.MixProject do use Mix.Project; def project, do: [app: :a] end`,
		"apps/a/test/a_test.exs": `defmodule ATest do use ExUnit.Case end`,
		"apps/b/mix.exs":         `defmodule B.MixProject do use Mix.Project; def project, do: [app: :b, deps: [{:a, in_umbrella: true}]] end`,
		"apps/b/test/b_test.exs": `defmodule BTest do use ExUnit.Case end`,
		"config/config.exs":      `import Config`,
		"mix.lock":               `%{}`,
		"apps/a/priv/data.txt":   `v1`,
	}
	headMap := map[string]string{
		"mix.exs":                `defmodule Root.MixProject do use Mix.Project; def project, do: [apps_path: "apps"] end`,
		"apps/a/mix.exs":         `defmodule A.MixProject do use Mix.Project; def project, do: [app: :a, version: "0.2.0"] end`,
		"apps/a/test/a_test.exs": `defmodule ATest do use ExUnit.Case end`,
		"apps/b/mix.exs":         `defmodule B.MixProject do use Mix.Project; def project, do: [app: :b, deps: [{:a, in_umbrella: true}]] end`,
		"apps/b/test/b_test.exs": `defmodule BTest do use ExUnit.Case end`,
		"config/config.exs":      `import Config; config :a, x: 1`,
		"mix.lock":               `%{a: :b}`,
		"apps/a/priv/data.txt":   `v2`,
	}
	base := &mixCountTree{Tree: tree.NewMapTree(baseMap)}
	head := &mixCountTree{Tree: tree.NewMapTree(headMap)}

	e := New()
	changed := []string{"apps/a/mix.exs", "apps/b/mix.exs", "mix.lock", "config/config.exs", "apps/a/priv/data.txt"}
	for _, f := range changed {
		e.ClassifyChange(f, base, head, nil)
	}
	// 1 loadRepo pass (2 Files() walks + 3 mix.exs reads) + 2 canonicalEqual reads for the 2 changed mix.exs files = 5.
	if got := base.filesCalls.Load(); got != 2 {
		t.Fatalf("base Files() calls = %d, want 2 (1 loadRepo pass)", got)
	}
	if got := head.filesCalls.Load(); got != 2 {
		t.Fatalf("head Files() calls = %d, want 2 (1 loadRepo pass)", got)
	}
	if got := base.manifestReads.Load(); got != 5 {
		t.Fatalf("base mix.exs reads = %d, want 5 (3 from 1 loadRepo + 2 canonicalEqual)", got)
	}
	if got := head.manifestReads.Load(); got != 5 {
		t.Fatalf("head mix.exs reads = %d, want 5 (3 from 1 loadRepo + 2 canonicalEqual)", got)
	}

	if _, err := e.Analyze(context.Background(), head, scancache.New()); err != nil {
		t.Fatal(err)
	}
	if got := head.manifestReads.Load(); got != 5 {
		t.Fatalf("Analyze re-read mix.exs on cached tree: reads=%d, want 5", got)
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for _, f := range changed {
				e.ClassifyChange(f, base, head, nil)
			}
		}()
		go func() {
			defer wg.Done()
			_, _ = e.Analyze(context.Background(), base, scancache.New())
		}()
	}
	wg.Wait()

	for i := 0; i < 16; i++ {
		tr := tree.NewMapTree(map[string]string{
			"mix.exs": `defmodule P.MixProject do use Mix.Project; def project, do: [app: :p] end`,
		})
		e.repoOf(tr)
	}
	e.mu.Lock()
	n := len(e.cache)
	e.mu.Unlock()
	if n > 8 {
		t.Fatalf("cache size = %d, want <= 8", n)
	}
}
