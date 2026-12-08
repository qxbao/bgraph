package elixirdyn

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/qxbao/bgraph/internal/dynamic"
	"github.com/qxbao/bgraph/internal/eco/elixir"
	exscan "github.com/qxbao/bgraph/internal/scan/elixir"
	"github.com/qxbao/bgraph/internal/tree"
)

// RepoRel converts an OS file path into a clean repo-relative slash path, or "" if it lies outside root.
func RepoRel(root, raw string) string {
	if raw == "" {
		return ""
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return ""
	}
	if ev, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = ev
	}
	p := raw
	if !filepath.IsAbs(p) {
		p = filepath.Join(absRoot, filepath.FromSlash(p))
	}
	absP, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	if ev, err := filepath.EvalSymlinks(absP); err == nil {
		absP = ev
	}
	rel, err := filepath.Rel(absRoot, absP)
	if err != nil {
		return ""
	}
	rel = filepath.ToSlash(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return ""
	}
	return path.Clean(rel)
}

func isMixIgnoredPath(rel string) bool {
	for _, seg := range strings.Split(rel, "/") {
		switch seg {
		case "_build", "deps", ".elixir_ls", ".mix", ".hex":
			return true
		}
	}
	return false
}

// RecordOf converts one isolated collector Outcome into a dynamic.Record.
// It enforces collector ID & nonce matching, the unit canary, external port/process tracing checks,
// tracked-file checks, static-dep fail-closed inclusion, and unobserved I/O auditing across all recorded deps.
func RecordOf(o Outcome, u Unit, wt tree.Tree, root, env, commit string, now time.Time) dynamic.Record {
	r := dynamic.Record{
		Eco:       Eco,
		Unit:      u.ID,
		Collector: CollectorID,
		Commit:    commit,
		Deps:      map[string]string{},
		LineCov:   map[string]string{},
		Env:       env,
		Recorded:  now.UTC(),
	}
	var why []string
	switch {
	case o.TimedOut:
		why = append(why, "timed out")
	case o.Err != "":
		why = append(why, o.Err)
	}
	if o.ReportErr != "" {
		why = append(why, o.ReportErr)
	}

	canarySeen := false
	mergedHits := map[string]map[int]int{}
	if rep := o.Report; rep != nil {
		if rep.Collector != CollectorID {
			why = append(why, fmt.Sprintf("collector mismatch: got %q, want %q", rep.Collector, CollectorID))
		}
		if o.Nonce != "" && rep.Nonce != o.Nonce {
			why = append(why, "collector nonce mismatch")
		}
		if rep.AnotherCover {
			why = append(why, "another coverage tool active (:cover already started)")
		}
		if len(rep.PortsOpened) > 0 {
			why = append(why, "opened external port or OS command: "+strings.Join(rep.PortsOpened, ", "))
		}
		if rep.TestsRan == 0 {
			why = append(why, "zero tests ran")
		}
		if rep.TestsSkipped > 0 {
			why = append(why, "test skipped")
		}
		for _, m := range rep.UnmappedModules {
			why = append(why, "unmapped BEAM module "+m)
		}
		why = append(why, rep.Incomplete...)

		for src, pairs := range rep.LineCov {
			rel := RepoRel(root, src)
			if rel == "" || isMixIgnoredPath(rel) {
				continue
			}
			if !wt.Has(rel) {
				why = append(why, "executed untracked repository file "+rel)
				continue
			}
			if rel == u.ID {
				canarySeen = true
			}
			if mergedHits[rel] == nil {
				mergedHits[rel] = map[int]int{}
			}
			for _, pair := range pairs {
				if len(pair) != 2 || pair[0] <= 0 || pair[1] < 0 {
					why = append(why, "malformed coverage entry for "+rel)
					continue
				}
				mergedHits[rel][pair[0]] += pair[1]
			}
		}

		for _, src := range rep.LoadedSources {
			rel := RepoRel(root, src)
			if rel == "" || isMixIgnoredPath(rel) {
				continue
			}
			if !wt.Has(rel) {
				why = append(why, "loaded untracked repository file "+rel)
				continue
			}
			if rel == u.ID {
				canarySeen = true
			}
			if k := wt.Key(rel); k != "" {
				r.Deps[rel] = k
			} else {
				why = append(why, "cannot hash "+rel)
			}
		}
	} else if o.ReportErr == "" && !o.TimedOut && o.Err == "" {
		why = append(why, "missing collector report")
	}

	for rel, hits := range mergedHits {
		if k := wt.Key(rel); k != "" {
			r.Deps[rel] = k
		} else {
			why = append(why, "cannot hash "+rel)
		}
		if lc := FormatLineCov(hits); lc != "|" {
			r.LineCov[rel] = lc
		}
	}

	// Mandatory canary check: the unit's own test file must have been observed loaded or covered by the collector.
	if !canarySeen {
		why = append(why, "missing coverage canary for "+u.ID)
	}

	// Fail-closed: include statically linked repo .ex/.exs files omitted by :cover in Deps WITHOUT LineCov,
	// so any edit to an uncovered dependency keeps the test unit.
	for _, sd := range u.StaticDeps {
		if !wt.Has(sd) {
			continue
		}
		if _, ok := r.Deps[sd]; !ok {
			if k := wt.Key(sd); k != "" {
				r.Deps[sd] = k
			}
		}
	}
	if wt.Has(u.ID) {
		if _, ok := r.Deps[u.ID]; !ok {
			if k := wt.Key(u.ID); k != "" {
				r.Deps[u.ID] = k
			}
		}
	}

	// Audit every recorded Elixir dependency for unobserved I/O (File/System/Port/:os/:file/:filelib/NIF/Code.eval_*).
	depFiles := make([]string, 0, len(r.Deps))
	for f := range r.Deps {
		depFiles = append(depFiles, f)
	}
	slices.Sort(depFiles)
	for _, f := range depFiles {
		if !elixir.DynamicSource(f) {
			continue
		}
		src, err := wt.Read(f)
		if err != nil {
			why = append(why, "cannot read dependency "+f)
			continue
		}
		why = append(why, auditElixirSource(f, src)...)
	}

	why = dedupeStrings(why)
	if len(r.LineCov) == 0 {
		r.LineCov = nil
	}
	r.Pass = !o.TimedOut && o.Err == "" && o.Exit == 0 && o.Report != nil && o.Report.Passed &&
		o.Report.TestsRan > 0 && o.Report.TestsFailed == 0
	r.Complete = len(why) == 0
	r.Incomplete = strings.Join(why, "; ")
	return r
}

// auditElixirSource detects constructs in Elixir file f that BEAM :cover cannot observe:
//   - filesystem I/O (File, :file, :filelib, Path.wildcard, Application.app_dir, :code.priv_dir),
//   - OS/port/process execution (System, Port, :os, :erlang.open_port, :erlang.load_nif),
//   - dynamic code loading (Code.eval_*, Code.require_file, Code.compile_*, :code.load_*),
//   - aliasing/importing/applying File/System/Port/Code/Path/Application (incl. Elixir.* & multi-alias),
//   - compile-time remote module calls (Alias.fn(...) / :atom.fn(...)) outside def/defp/test/setup bodies
//     (e.g. `@limit Helper.default_limit()`, which evaluates during `mix compile` before :cover starts).
func auditElixirSource(file string, src []byte) []string {
	lx := exscan.Lex(src)
	if lx.Uncertain {
		return []string{"uncertain scan of " + file + " (" + lx.UncertainReason + ")"}
	}
	var reasons []string
	toks := lx.Tokens
	isCompiledEx := strings.HasSuffix(file, ".ex")
	runtimeMask, typespecMask, inModuleMask := buildElixirScopeMasks(toks)
	for i := 0; i < len(toks); i++ {
		tk := toks[i]
		// Compile-time remote call check outside runtime def/defp/test/setup bodies and typespecs.
		if (isCompiledEx || inModuleMask[i]) && !runtimeMask[i] && !typespecMask[i] {
			if (tk.Kind == exscan.Alias || tk.Kind == exscan.Atom) && hasDotCallAny(toks, i) {
				reasons = append(reasons, "uses compile-time call outside def/defp: "+file)
			}
		}
		// Qualified or aliased Elixir module references: File, System, Port, Code, Path, Application.
		if tk.Kind == exscan.Alias {
			switch tk.Text {
			case "File":
				if (isRootAlias(toks, i) && hasDotCallAny(toks, i)) || isDirectiveTarget(toks, i) || isApplyArg(toks, i) {
					reasons = append(reasons, "uses unobserved I/O (File): "+file)
				}
			case "System":
				if (isRootAlias(toks, i) && hasDotCallAny(toks, i)) || isDirectiveTarget(toks, i) || isApplyArg(toks, i) {
					reasons = append(reasons, "uses unobserved I/O (System): "+file)
				}
			case "Port":
				if (isRootAlias(toks, i) && hasDotCallAny(toks, i)) || isDirectiveTarget(toks, i) || isApplyArg(toks, i) {
					reasons = append(reasons, "uses unobserved I/O (Port): "+file)
				}
			case "Code":
				if (isRootAlias(toks, i) && hasDotCall(toks, i, "eval_file", "eval_string", "eval_quoted", "require_file", "compile_file", "compile_string", "compile_quoted", "load_file")) ||
					isDirectiveTarget(toks, i) || isApplyArg(toks, i) {
					reasons = append(reasons, "uses dynamic code loading (Code): "+file)
				}
			case "Path":
				if (isRootAlias(toks, i) && hasDotCall(toks, i, "wildcard")) ||
					isDirectiveTarget(toks, i) || isApplyArg(toks, i) {
					reasons = append(reasons, "uses unobserved I/O (Path): "+file)
				}
			case "Application":
				if (isRootAlias(toks, i) && hasDotCall(toks, i, "app_dir")) ||
					isDirectiveTarget(toks, i) || isApplyArg(toks, i) {
					reasons = append(reasons, "uses unobserved I/O (Application): "+file)
				}
			}
			continue
		}
		// Erlang module atom calls: :os, :file, :filelib, :erlang.open_port/load_nif, :code.load_*/priv_dir.
		if tk.Kind == exscan.Atom {
			switch tk.Decoded {
			case "os":
				if hasDotCallAny(toks, i) || isApplyArg(toks, i) {
					reasons = append(reasons, "uses unobserved I/O (:os): "+file)
				}
			case "file", "filelib":
				if hasDotCallAny(toks, i) || isApplyArg(toks, i) {
					reasons = append(reasons, "uses unobserved I/O (:"+tk.Decoded+"): "+file)
				}
			case "erlang":
				if hasDotCall(toks, i, "open_port", "load_nif") || isApplyArg(toks, i) {
					reasons = append(reasons, "uses unobserved native/port I/O (:erlang): "+file)
				}
			case "code":
				if hasDotCall(toks, i, "load_file", "load_abs", "load_binary", "priv_dir") || isApplyArg(toks, i) {
					reasons = append(reasons, "uses dynamic code/priv loading (:code): "+file)
				}
			}
		}
	}
	return dedupeStrings(reasons)
}

// buildElixirScopeMasks computes token masks for runtime bodies (def/defp/test/setup/setup_all),
// non-evaluated typespec attributes (@spec/@type/@typep/@opaque/@callback/@macrocallback), and
// tokens inside defmodule blocks.
func buildElixirScopeMasks(toks []exscan.Token) (runtimeMask, typespecMask, inModuleMask []bool) {
	n := len(toks)
	runtimeMask = make([]bool, n)
	typespecMask = make([]bool, n)
	inModuleMask = make([]bool, n)

	// Mark tokens inside defmodule ... do ... end blocks.
	for i := 0; i < n; i++ {
		if toks[i].Kind == exscan.Word && !isDottedOrKey(toks, i) && toks[i].Text == "defmodule" {
			if doIdx := findBlockDo(toks, i+1); doIdx >= 0 {
				if endIdx := findMatchingEnd(toks, doIdx+1); endIdx < n {
					for k := doIdx + 1; k < endIdx; k++ {
						inModuleMask[k] = true
					}
				}
			}
		}
	}

	// Mark typespec attributes (pure Dialyzer annotations, not executed at compile time).
	for i := 0; i < n; i++ {
		if toks[i].Kind != exscan.Attr {
			continue
		}
		switch toks[i].Decoded {
		case "spec", "type", "typep", "opaque", "callback", "macrocallback":
			typespecMask[i] = true
			depth := 0
			for j := i + 1; j < n; j++ {
				tk := toks[j]
				if tk.Kind == exscan.Punct {
					switch tk.Text {
					case "(", "[", "{":
						depth++
					case ")", "]", "}":
						if depth > 0 {
							depth--
						}
					}
				}
				if tk.Kind == exscan.Newline && depth == 0 {
					prev := toks[j-1]
					if !(prev.Kind == exscan.Punct && (prev.Text == "|" || prev.Text == "," || prev.Text == "::" || prev.Text == "->")) &&
						!(prev.Kind == exscan.Word && prev.Text == "when") {
						i = j
						break
					}
				}
				typespecMask[j] = true
				i = j
			}
		}
	}

	// Mark runtime function and ExUnit test/setup blocks (def, defp, test, setup, setup_all).
	for i := 0; i < n; i++ {
		tk := toks[i]
		if tk.Kind != exscan.Word || isDottedOrKey(toks, i) {
			continue
		}
		switch tk.Text {
		case "def", "defp", "test", "setup", "setup_all":
			if doColonIdx := findInlineDoColon(toks, i+1); doColonIdx >= 0 {
				if endIdx, ok, _ := findInlineBodyEnd(toks, doColonIdx+2); ok {
					for k := i; k < endIdx; k++ {
						runtimeMask[k] = true
					}
					i = endIdx - 1
					continue
				}
			}
			if doIdx := findBlockDo(toks, i+1); doIdx >= 0 {
				if endIdx := findMatchingEnd(toks, doIdx+1); endIdx < n {
					for k := i; k <= endIdx; k++ {
						runtimeMask[k] = true
					}
					i = endIdx
					continue
				}
			}
		}
	}
	return runtimeMask, typespecMask, inModuleMask
}

// isRootAlias reports whether toks[i] is NOT a sub-segment of a dotted module like `MyApp.File`.
func isRootAlias(toks []exscan.Token, i int) bool {
	if i == 0 {
		return true
	}
	prev := toks[i-1]
	if prev.Kind == exscan.Punct && prev.Text == "." {
		// Allow `Elixir.File` (root Elixir prefix).
		if i >= 2 && toks[i-2].Kind == exscan.Alias && toks[i-2].Text == "Elixir" {
			return i == 2 || toks[i-3].Kind != exscan.Punct || toks[i-3].Text != "."
		}
		return false
	}
	return true
}

func rootAliasStart(toks []exscan.Token, i int) (int, bool) {
	if i == 0 {
		return 0, true
	}
	if toks[i-1].Kind == exscan.Punct && toks[i-1].Text == "." {
		if i >= 2 && toks[i-2].Kind == exscan.Alias && toks[i-2].Text == "Elixir" {
			if i == 2 || toks[i-3].Kind != exscan.Punct || toks[i-3].Text != "." {
				return i - 2, true
			}
		}
		return 0, false
	}
	return i, true
}

func isDirectiveWord(tk exscan.Token) bool {
	if tk.Kind != exscan.Word {
		return false
	}
	switch tk.Text {
	case "alias", "import", "require", "defdelegate":
		return true
	}
	return false
}

// isDirectiveTarget reports whether toks[i] is targeted by alias/import/require/defdelegate,
// including `alias Elixir.File, as: F` and multi-alias `alias Elixir.{File, System}`.
func isDirectiveTarget(toks []exscan.Token, i int) bool {
	if head, ok := rootAliasStart(toks, i); ok {
		if head > 0 && isDirectiveWord(toks[head-1]) {
			return true
		}
	}
	// Multi-alias form: `alias Elixir.{File, System}` or `alias {File, System}`.
	// Reject `alias Elixir.{MyApp.File}` where toks[i-1] is `.`.
	if i > 0 && toks[i-1].Kind == exscan.Punct && toks[i-1].Text == "." {
		return false
	}
	for j := i - 1; j >= 0; j-- {
		tk := toks[j]
		if tk.Kind == exscan.Newline || tk.Kind == exscan.Alias ||
			(tk.Kind == exscan.Punct && (tk.Text == "," || tk.Text == ".")) {
			continue
		}
		if tk.Kind == exscan.Punct && tk.Text == "{" {
			if j > 0 && isDirectiveWord(toks[j-1]) {
				return true
			}
			if j >= 3 && toks[j-1].Kind == exscan.Punct && toks[j-1].Text == "." &&
				toks[j-2].Kind == exscan.Alias && toks[j-2].Text == "Elixir" &&
				isDirectiveWord(toks[j-3]) {
				return true
			}
		}
		break
	}
	return false
}

// isApplyArg reports whether toks[i] (module Alias or Erlang atom) is passed as the module argument to apply/Kernel.apply.
func isApplyArg(toks []exscan.Token, i int) bool {
	head := i
	if toks[i].Kind == exscan.Alias {
		var ok bool
		head, ok = rootAliasStart(toks, i)
		if !ok {
			return false
		}
	}
	if head >= 2 && toks[head-1].Kind == exscan.Punct && toks[head-1].Text == "(" &&
		toks[head-2].Kind == exscan.Word && toks[head-2].Text == "apply" {
		return true
	}
	if head >= 1 && toks[head-1].Kind == exscan.Word && toks[head-1].Text == "apply" {
		return true
	}
	return false
}

func hasDotCallAny(toks []exscan.Token, i int) bool {
	return i+2 < len(toks) && toks[i+1].Kind == exscan.Punct && toks[i+1].Text == "." && toks[i+2].Kind == exscan.Word
}

func hasDotCall(toks []exscan.Token, i int, names ...string) bool {
	if !hasDotCallAny(toks, i) {
		return false
	}
	return slices.Contains(names, toks[i+2].Text)
}

func dedupeStrings(in []string) []string {
	if len(in) <= 1 {
		return in
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
