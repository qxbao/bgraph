package evalkit

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// The Node inventory reads hoisted, scoped, nested, workspace-local and pnpm-store copies; a changed copy (version or package.json)
// marks the package changed, and the poison reaches every JS file of every copy but not its nested dependencies.
func TestNodeLockInventoryAndPoison(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"node_modules/a/package.json":                            `{"name":"a","version":"1.0.0"}`,
		"node_modules/a/index.js":                                "module.exports = 1\n",
		"node_modules/a/bin/cli.js":                              "#!/usr/bin/env node\nconsole.log(1)\n",
		"node_modules/a/node_modules/b/package.json":             `{"name":"b","version":"2.0.0"}`,
		"node_modules/a/node_modules/b/index.js":                 "module.exports = 2\n",
		"node_modules/@s/c/package.json":                         `{"name":"@s/c","version":"3.0.0"}`,
		"node_modules/@s/c/index.mjs":                            "export default 3\n",
		"node_modules/.pnpm/d@4.0.0/node_modules/d/package.json": `{"name":"d","version":"4.0.0"}`,
		"node_modules/.pnpm/d@4.0.0/node_modules/d/index.cjs":    "module.exports = 4\n",
		"packages/w/node_modules/b/package.json":                 `{"name":"b","version":"2.1.0"}`,
		"packages/w/node_modules/b/index.js":                     "module.exports = 21\n",
	})
	n := &nodeLock{root: root}
	before, err := n.inventory()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b", "@s/c", "d"} {
		if len(before.ids[name]) == 0 {
			t.Errorf("inventory misses %s: %v", name, before.ids)
		}
	}
	if len(before.ids["b"]) != 2 {
		t.Errorf("b: want the nested and the workspace copy, got %v", before.ids["b"])
	}
	writeTree(t, root, map[string]string{"packages/w/node_modules/b/package.json": `{"name":"b","version":"2.2.0"}`})
	after, _ := n.inventory()
	if got := after.changedSince(before); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("changed = %v, want [b]", got)
	}
	restore, k, err := n.poison(after, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if k != 2 {
		t.Errorf("poisoned %d files, want a's index.js and bin/cli.js (not the nested b)", k)
	}
	cli, _ := os.ReadFile(filepath.Join(root, "node_modules/a/bin/cli.js"))
	if !strings.HasPrefix(string(cli), "#!/usr/bin/env node\nthrow new Error(") {
		t.Errorf("shebang file: %q", cli)
	}
	nested, _ := os.ReadFile(filepath.Join(root, "node_modules/a/node_modules/b/index.js"))
	if strings.Contains(string(nested), "throw") {
		t.Error("the poison reached a's nested dependency b")
	}
	restore()
	idx, _ := os.ReadFile(filepath.Join(root, "node_modules/a/index.js"))
	if string(idx) != "module.exports = 1\n" {
		t.Errorf("not restored: %q", idx)
	}
}

// The Python inventory skips editable installs, normalizes names and poisons the .py files RECORD lists inside site-packages.
func TestPyLockInventoryAndPoison(t *testing.T) {
	dir := t.TempDir()
	sp := filepath.Join(dir, "venv", "lib", "python3.12", "site-packages")
	if os.PathSeparator == '\\' {
		sp = filepath.Join(dir, "venv", "Lib", "site-packages")
	}
	writeTree(t, sp, map[string]string{
		"Foo_Bar-1.0.dist-info/METADATA":     "Metadata-Version: 2.1\nName: Foo_Bar\nVersion: 1.0\n\nbody\n",
		"Foo_Bar-1.0.dist-info/RECORD":       "foo_bar/__init__.py,sha256=x,1\nfoo_bar/_c.so,sha256=y,2\nFoo_Bar-1.0.dist-info/METADATA,,\n../../../bin/foo,,\n",
		"foo_bar/__init__.py":                "X = 1\n",
		"proj-0.1.dist-info/METADATA":        "Name: proj\nVersion: 0.1\n",
		"proj-0.1.dist-info/RECORD":          "__editable__.proj.pth,,\n",
		"proj-0.1.dist-info/direct_url.json": `{"url": "file:///repo", "dir_info": {"editable": true}}`,
	})
	p := &pyLock{r: LockRepo{T2Repo: T2Repo{Venv: "venv"}}, cfg: &T2Config{Dir: dir}}
	inv, err := p.inventory()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := inv.ids["proj"]; ok {
		t.Error("an editable install (repository code) is in the inventory")
	}
	if len(inv.ids["foo-bar"]) != 1 || len(inv.dirs["foo-bar"]) != 1 {
		t.Fatalf("foo-bar: ids %v files %v", inv.ids["foo-bar"], inv.dirs["foo-bar"])
	}
	restore, k, err := p.poison(inv, []string{"foo-bar"})
	if err != nil || k != 1 {
		t.Fatalf("poison: %d files, %v", k, err)
	}
	b, _ := os.ReadFile(filepath.Join(sp, "foo_bar", "__init__.py"))
	if !strings.HasPrefix(string(b), "raise RuntimeError(") {
		t.Errorf("not poisoned: %q", b)
	}
	restore()
	b, _ = os.ReadFile(filepath.Join(sp, "foo_bar", "__init__.py"))
	if string(b) != "X = 1\n" {
		t.Errorf("not restored: %q", b)
	}
}

func TestMergeLockAndSummary(t *testing.T) {
	repo := LockRepo{T2Repo: T2Repo{Name: "o/r"}, Lockfiles: []string{"yarn.lock"}}
	a := LockResult{Repos: []LockRepoResult{{Repo: repo, Found: 3, Cases: []LockCase{{Commit: "1", Status: "all"}, {Commit: "3", Status: "checked", Selected: 1, Units: 4, Missed: []string{"t.test.js"}}}}}}
	b := LockResult{Repos: []LockRepoResult{{Repo: repo, Found: 3, Cases: []LockCase{{Commit: "2", Status: "unchanged", Selected: 0, Units: 4}}}}}
	m := MergeLock([]LockResult{a, b})
	if len(m.Repos) != 1 || len(m.Repos[0].Cases) != 3 || m.Violations() != 1 {
		t.Fatalf("merged: %+v", m)
	}
	s := LockSummary(m)
	if !strings.Contains(s, "FAIL") || !strings.Contains(s, "| o/r | yarn.lock | 3 | 3 | 1 | 0 | 0 | 1 | 1 | 0 | 0 | 1 | 0.250 |") {
		t.Errorf("summary:\n%s", s)
	}
	if len(LockIncomplete(LockResult{Repos: []LockRepoResult{{Repo: repo}}})) != 1 {
		t.Error("a repository without a replayed commit is not reported incomplete")
	}
}

// Every lockfile replay manifest parses, pins full SHAs and gives each repository lockfiles, a commit count and an install command.
func TestLockManifests(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("..", "..", "evalkit", "manifest", "t2-lock-*.json"))
	if len(files) == 0 {
		t.Fatal("no t2-lock-*.json manifest")
	}
	for _, f := range files {
		m, err := LoadLockManifest(f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		base := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "t2-lock-"), ".json")
		for _, r := range m.Repos {
			eco := r.Eco
			if eco == "" {
				eco = "node"
			}
			if eco != base || len(r.R) != 40 || r.Dir == "" || r.Remote == "" || len(r.Lockfiles) == 0 || r.Commits <= 0 || ((eco == "node" || eco == "python") && r.Toolchain["install"] == "") {
				t.Errorf("%s: bad repo entry %s", f, r.Name)
			}
			if eco == "python" && (r.Venv == "" || r.Toolchain["python"] == "") {
				t.Errorf("%s: %s needs venv and toolchain.python", f, r.Name)
			}
			if eco == "node" && (r.Bin == "" || r.Toolchain["node"] == "") {
				t.Errorf("%s: %s needs bin and toolchain.node", f, r.Name)
			}
		}
	}
}

// The static replay finds the first-parent commits that changed the lockfile, selects for each one and lists the changed lockfile.
func TestRunLockStatic(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	if err := SetupHermeticEnv(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "app")
	os.MkdirAll(repo, 0o755)
	tgit(t, repo, "init", "-q")
	lock := func(v string) string {
		return `{"name":"app","lockfileVersion":3,"requires":true,"packages":{"":{"name":"app","dependencies":{"dep":"^1.0.0"}},` +
			`"node_modules/dep":{"version":"` + v + `","resolved":"https://registry.npmjs.org/dep/-/dep-` + v + `.tgz","integrity":"sha512-` + v + `"}}}`
	}
	writeTree(t, repo, map[string]string{
		"package.json":      `{"name":"app","version":"1.0.0","dependencies":{"dep":"^1.0.0"},"devDependencies":{"jest":"^29.0.0"}}`,
		"package-lock.json": lock("1.0.0"),
		"src/a.js":          "module.exports = require('dep')\n",
		"test/a.test.js":    "const a = require('../src/a')\ntest('a', () => expect(a).toBeDefined())\n",
	})
	tgit(t, repo, "add", "-A")
	tgit(t, repo, "commit", "-q", "-m", "initial")
	writeTree(t, repo, map[string]string{"src/a.js": "module.exports = require('dep') // x\n"})
	tgit(t, repo, "commit", "-qam", "source only")
	writeTree(t, repo, map[string]string{"package-lock.json": lock("1.0.1")})
	tgit(t, repo, "commit", "-qam", "bump dep")
	r := tgit(t, repo, "rev-parse", "HEAD")
	man := LockManifest{Repos: []LockRepo{{T2Repo: T2Repo{Name: "o/app", Dir: "app", R: r, Runner: "jest"}, Lockfiles: []string{"package-lock.json"}, Commits: 5}}}
	res := RunLock(context.Background(), LockConfig{Dir: dir, Manifest: man})
	if len(res.Repos) != 1 || res.Repos[0].Error != "" {
		t.Fatalf("result: %+v", res)
	}
	rr := res.Repos[0]
	if rr.Found != 1 || len(rr.Cases) != 1 {
		t.Fatalf("found %d, cases %+v; want only the bump (the initial commit has no parent)", rr.Found, rr.Cases)
	}
	c := rr.Cases[0]
	if c.Subject != "bump dep" || !slices.Equal(c.Lockfiles, []string{"package-lock.json"}) || c.Files != 1 || c.Units != 1 {
		t.Errorf("case %+v", c)
	}
	if c.Status != "all" || c.Selected != 1 {
		t.Errorf("a changed dependency of the only project selects its test: status %s, selected %d/%d", c.Status, c.Selected, c.Units)
	}
	if head := tgit(t, repo, "rev-parse", "HEAD"); head != r {
		t.Errorf("checkout left at %s, want R", head)
	}
}
