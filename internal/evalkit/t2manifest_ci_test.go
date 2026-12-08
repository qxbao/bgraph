package evalkit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The CI-run T2 manifests must parse, pin full commit SHAs, name a toolchain and target the ecosystem their file name says.
func TestCIT2Manifests(t *testing.T) {
	sha := regexp.MustCompile(`^[0-9a-f]{40}$`)
	for _, eco := range []string{"elixir", "zig", "go"} {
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

// Every ecosystem the verify-eval workflow runs by default has a manifest the plan job can turn into jobs: full SHAs, distinct
// dirs, remotes, and for Scala the JDK and runner the toolchain steps read; a <base>-dyn manifest targets <base>.
func TestVerifyEvalDefaultEcosystems(t *testing.T) {
	wf, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "verify-eval.yml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^  T2_CI_ECOS: (\S+)$`).FindSubmatch(wf)
	if m == nil {
		t.Fatal("T2_CI_ECOS not found in verify-eval.yml")
	}
	sha := regexp.MustCompile(`^[0-9a-f]{40}$`)
	for _, eco := range strings.Split(string(m[1]), ",") {
		man, err := LoadT2Manifest(filepath.Join("..", "..", "evalkit", "manifest", "t2-"+eco+".json"))
		if err != nil {
			t.Errorf("%s: %v", eco, err)
			continue
		}
		want := eco
		switch {
		case strings.HasSuffix(eco, "-dyn"):
			want = strings.TrimSuffix(eco, "-dyn")
		case eco == "scala":
			want = "jvm"
		case eco == "node":
			want = "" // a Node repo leaves eco empty
		}
		dirs := map[string]bool{}
		for _, r := range man.Repos {
			if r.Eco != want || !sha.MatchString(r.R) || r.Dir == "" || dirs[r.Dir] || r.Remote == "" || (r.Mutants <= 0 && r.Tries <= 0) {
				t.Errorf("%s: bad repo entry %s (eco %q, r %q)", eco, r.Name, r.Eco, r.R)
			}
			if eco == "scala" && (r.Jdk == "" || (r.Runner != "sbt" && r.Runner != "mill")) {
				t.Errorf("%s: %s needs jdk and runner sbt|mill for the toolchain steps", eco, r.Name)
			}
			if eco == "node" && (r.Toolchain["node"] == "" || r.Toolchain["install"] == "") {
				t.Errorf("%s: %s needs toolchain.node and toolchain.install for the Node steps", eco, r.Name)
			}
			dirs[r.Dir] = true
		}
		if len(man.Repos) == 0 {
			t.Errorf("%s: no repos", eco)
		}
	}
}
