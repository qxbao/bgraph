package evalkit

import (
	"path/filepath"
	"regexp"
	"testing"
)

// The CI-run T2 manifests must parse, pin full commit SHAs, name a toolchain and target the ecosystem their file name says.
func TestCIT2Manifests(t *testing.T) {
	sha := regexp.MustCompile(`^[0-9a-f]{40}$`)
	for _, eco := range []string{"elixir", "zig"} {
		m, err := LoadT2Manifest(filepath.Join("..", "..", "evalkit", "manifest", "t2-"+eco+".json"))
		if err != nil {
			t.Fatalf("%s: %v", eco, err)
		}
		if len(m.Repos) == 0 {
			t.Fatalf("%s: no repos", eco)
		}
		dirs := map[string]bool{}
		for _, r := range m.Repos {
			if r.Eco != eco || !sha.MatchString(r.R) || r.Dir == "" || dirs[r.Dir] || r.Remote == "" || len(r.Toolchain) == 0 || r.Mutants <= 0 || r.Seed == "" {
				t.Errorf("%s: bad repo entry %+v", eco, r)
			}
			dirs[r.Dir] = true
		}
	}
}
