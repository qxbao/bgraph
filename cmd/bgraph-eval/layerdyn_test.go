package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/evalkit"
)

// --render merges shard reports and exits 3 when any shard holds a violation of the layer.
func TestLayerDynRenderMergesShards(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, rs []evalkit.DynT2Result) string {
		p := filepath.Join(dir, name)
		b, _ := json.Marshal(rs)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a := write("a.json", []evalkit.DynT2Result{{Eco: "rust", Repo: "x/y", R: "r", Shard: "1/2", Mutants: []evalkit.DynMutant{{ID: "m1"}}}})
	b := write("b.json", []evalkit.DynT2Result{{Eco: "rust", Repo: "x/y", R: "r", Shard: "2/2", Mutants: []evalkit.DynMutant{{ID: "m2", Violations: []string{".::lib#t"}}}}})
	out := filepath.Join(dir, "out")
	code, err := cmdLayerDyn(context.Background(), "rust", []string{"t2", "--render", "--from", a + "," + b, "--out", out})
	if err != nil || code != 3 {
		t.Fatalf("code %d err %v, want 3", code, err)
	}
	md, err := os.ReadFile(filepath.Join(out, "t2.md"))
	if err != nil || !strings.Contains(string(md), "| x/y | rust | r | 2 | 0 | 1 |") {
		t.Fatalf("t2.md: %v\n%s", err, md)
	}
	code, err = cmdLayerDyn(context.Background(), "rust", []string{"t2", "--render", "--from", a, "--out", filepath.Join(dir, "out2")})
	if err != nil || code != 0 {
		t.Fatalf("clean shard: code %d err %v", code, err)
	}
	if _, err := cmdLayerDyn(context.Background(), "zig", []string{"t2"}); err == nil {
		t.Fatal("unknown ecosystem accepted")
	}
	if code, err := cmdLayerDyn(context.Background(), "rust", []string{"t2", "--shard", "3/2"}); err == nil || code != 2 {
		t.Fatalf("bad shard: code %d err %v", code, err)
	}
}
