package ruby

import (
	"path"
	"strings"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/model"
	rbscan "github.com/qxbao/bgraph/internal/scan/ruby"
	"github.com/qxbao/bgraph/internal/tree"
)

// harmlessDotfiles: linter and documentation tool configurations at a project root.
var harmlessDotfiles = map[string]bool{".rubocop.yml": true, ".rubocop_todo.yml": true, ".reek.yml": true, ".yardopts": true,
	".document": true, ".standard.yml": true}

var nativeSrc = map[string]bool{".c": true, ".h": true, ".cc": true, ".cpp": true, ".cxx": true, ".hpp": true, ".hh": true,
	".java": true, ".m": true, ".y": true}

func rubyDoc(name string) bool {
	return strings.HasPrefix(name, "CHANGELOG") || strings.HasSuffix(name, ".rdoc")
}

func hasRuby(a *eco.Analysis) bool {
	if a == nil {
		return false
	}
	for _, p := range a.Projects {
		if p.Eco == Name {
			return true
		}
	}
	return false
}

// treeHasMarkerAt reports whether tree t holds a Ruby project marker directly at dir outside test-data dirs.
func treeHasMarkerAt(t tree.Tree, dir string) bool {
	if t == nil {
		return false
	}
	probe := path.Join(dir, "Gemfile")
	if underDataDir(probe, true) || skipPath(probe) {
		return false
	}
	for _, m := range []string{"Gemfile", "gems.rb", "Rakefile", "rakefile", "Rakefile.rb", ".rspec"} {
		if t.Has(path.Join(dir, m)) {
			return true
		}
	}
	prefix := ""
	if dir != "." && dir != "" {
		prefix = dir + "/"
	}
	for _, f := range t.Files() {
		if prefix != "" && !strings.HasPrefix(f, prefix) {
			continue
		}
		rest := strings.TrimPrefix(f, prefix)
		if !strings.Contains(rest, "/") && strings.HasSuffix(rest, ".gemspec") {
			return true
		}
	}
	return false
}

func treeHasRuby(t tree.Tree) bool {
	if t == nil {
		return false
	}
	for _, f := range t.Files() {
		if skipPath(f) {
			continue
		}
		base := path.Base(f)
		if isMarker(base) && !underDataDir(f, true) {
			return true
		}
		if strings.HasSuffix(f, ".feature") {
			return true
		}
	}
	return false
}

func hasRubyAny(a *eco.Analysis, base, head tree.Tree) bool {
	return hasRuby(a) || treeHasRuby(base) || treeHasRuby(head)
}

// projectOf returns the deepest Ruby project containing p.
func projectOf(a *eco.Analysis, p string) (string, bool) {
	if a == nil {
		return "", false
	}
	best, depth, ok := "", -2, false
	for _, pr := range a.Projects {
		if pr.Eco != Name || !eco.Within(p, pr.Dir) {
			continue
		}
		d := strings.Count(pr.Dir, "/")
		if pr.Dir == "." {
			d = -1
		}
		if d > depth {
			best, depth, ok = pr.Dir, d, true
		}
	}
	return best, ok
}

func projectOfAny(a *eco.Analysis, base, head tree.Tree, p string) (string, bool) {
	if proj, ok := projectOf(a, p); ok {
		return proj, true
	}
	for d := path.Dir(p); ; d = path.Dir(d) {
		if treeHasMarkerAt(base, d) || treeHasMarkerAt(head, d) {
			return d, true
		}
		if d == "." || d == "/" || d == "" {
			break
		}
	}
	return "", false
}

func isProject(a *eco.Analysis, dir string) bool {
	if a == nil {
		return false
	}
	for _, pr := range a.Projects {
		if pr.Eco == Name && pr.Dir == dir {
			return true
		}
	}
	return false
}

// isProjectDir reports whether dir is a Ruby project in head analysis a, or had a Ruby project marker in base or head
// (so deleting a nested or sole Ruby project's marker is still claimed and widens fail-closed).
func isProjectDir(a *eco.Analysis, base, head tree.Tree, dir string) bool {
	return isProject(a, dir) || treeHasMarkerAt(base, dir) || treeHasMarkerAt(head, dir)
}

func w(reason, p, scope, detail string) model.Widening {
	return model.Widening{Tier: model.TierModule, Reason: reason, Path: p, Scope: scope, Eco: Name, Detail: detail}
}

func suggestRule(p string) string {
	return "[[rule]]\npaths = [\"" + p + "\"]\naffects = [\"<project or glob test>\"]  # or \"none\" if certainly harmless"
}

// ClassifyChange classifies Bundler manifests and lockfiles, gemspecs and test-runner configuration (see the package
// documentation). Files that look like these but do not sit at a Ruby project (test data) are left to the general rules.
func (e *Eco) ClassifyChange(p string, base, head tree.Tree, a *eco.Analysis) ([]model.Widening, bool) {
	if skipPath(p) {
		return nil, false
	}
	name := path.Base(p)
	dir := path.Dir(p)
	isExtNative := inExt(p) && (nativeSrc[strings.ToLower(path.Ext(name))] || name == "extconf.rb" || name == "depend")
	isRubyClassified := name == "Gemfile" || name == "gems.rb" || strings.HasSuffix(name, ".gemspec") ||
		name == "Gemfile.lock" || name == "gems.locked" ||
		name == "cucumber.yml" || name == "cucumber.yaml" ||
		name == ".rspec" || name == ".rspec-local" || name == ".rspec-parallel" || (name == "spec.opts" && path.Base(dir) == "spec") ||
		name == "Rakefile" || name == "rakefile" || name == "Rakefile.rb" ||
		isTaskFile(p) || name == ".simplecov" || harmlessDotfiles[name] || rubyDoc(name) || isExtNative
	if !isRubyClassified {
		if e.rules == nil || len(e.rules.RubyAutoload) == 0 || path.Ext(p) != ".rb" {
			return nil, false
		}
		if !hasRubyAny(a, base, head) {
			return nil, false
		}
		if why := e.autoloadChange(p, base, head); why != "" {
			return []model.Widening{w(model.ReasonConfigIsCode, p, ".", why)}, true
		}
		return nil, false
	}
	if !hasRubyAny(a, base, head) {
		return nil, false
	}
	if why := e.autoloadChange(p, base, head); why != "" {
		return []model.Widening{w(model.ReasonConfigIsCode, p, ".", why)}, true
	}
	proj, inProj := projectOfAny(a, base, head, p)
	switch {
	case name == "Gemfile" || name == "gems.rb":
		if !isProjectDir(a, base, head, dir) {
			return nil, false
		}
		return []model.Widening{w(model.ReasonManifestChanged, p, dir, name+" is code: dependencies, groups or sources may have changed")}, true
	case strings.HasSuffix(name, ".gemspec"):
		if !isProjectDir(a, base, head, dir) {
			return nil, false
		}
		if harmlessGemspec(p, base, head) {
			return nil, true
		}
		return []model.Widening{w(model.ReasonManifestChanged, p, dir, "gemspec changed beyond descriptive metadata")}, true
	case name == "Gemfile.lock" || name == "gems.locked":
		if !isProjectDir(a, base, head, dir) {
			return nil, false
		}
		return e.classifyLock(p, base, head, a), true
	case inProj && (name == "cucumber.yml" || name == "cucumber.yaml") && isCucumberProfile(p, proj) && hasCucumber(a, proj):
		wd := w(model.ReasonTestConfig, p, proj, "Cucumber profiles can change feature paths and loaded support")
		wd.Exact = true
		return []model.Widening{wd}, true
	case name == ".rspec" || name == ".rspec-local" || name == ".rspec-parallel" || name == "spec.opts" && path.Base(dir) == "spec":
		d := dir
		if name == "spec.opts" {
			d = path.Dir(dir)
		}
		if !isProjectDir(a, base, head, d) {
			return nil, false
		}
		return []model.Widening{w(model.ReasonTestConfig, p, d, "RSpec options changed")}, true
	case name == "Rakefile" || name == "rakefile" || name == "Rakefile.rb":
		if !isProjectDir(a, base, head, dir) {
			return nil, false
		}
		return []model.Widening{w(model.ReasonTestConfig, p, dir, "the Rakefile defines how tests are run")}, true
	case isTaskFile(p):
		if !inProj || underDataDir(p, true) {
			return nil, false
		}
		return []model.Widening{w(model.ReasonTestConfig, p, proj, "rake task file (may define test tasks)")}, true
	case name == ".simplecov":
		if !inProj || underDataDir(p, true) {
			return nil, false
		}
		return []model.Widening{w(model.ReasonTestConfig, p, proj, ".simplecov is code loaded when the tests start")}, true
	case harmlessDotfiles[name]:
		if isProjectDir(a, base, head, dir) {
			return nil, true
		}
	case rubyDoc(name):
		if inProj && !underDataDir(p, true) {
			return nil, true
		}
	}
	if inProj && isExtNative {
		wd := w(model.ReasonUnknownFile, p, proj, "native extension source of Ruby project "+proj+": the compiled library is loaded by tests")
		wd.Suggest = suggestRule(p)
		return []model.Widening{wd}, true
	}
	return nil, false
}

// inExt: p lies below a directory named ext.
func inExt(p string) bool {
	for _, s := range strings.Split(path.Dir(p), "/") {
		if s == "ext" {
			return true
		}
	}
	return false
}

// harmlessGemspec: both versions exist and differ only in harmless attributes.
func harmlessGemspec(p string, base, head tree.Tree) bool {
	if base == nil || head == nil {
		return false
	}
	bb, err1 := base.Read(p)
	hb, err2 := head.Read(p)
	if err1 != nil || err2 != nil {
		return false
	}
	fb, ok1 := rbscan.GemspecFingerprint(bb)
	fh, ok2 := rbscan.GemspecFingerprint(hb)
	return ok1 && ok2 && fb == fh
}
