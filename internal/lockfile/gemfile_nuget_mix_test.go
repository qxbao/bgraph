package lockfile

import (
	"slices"
	"strings"
	"testing"
)

const sampleGemfileLock = `PATH
  remote: engines/billing
  specs:
    billing (0.1.0)
      money (~> 6.16)

PATH
  remote: engines/reporting
  specs:
    reporting (0.1.0)
      csv (~> 3.2)

GEM
  remote: https://rubygems.org/
  specs:
    csv (3.2.8)
    i18n (1.14.1)
    money (6.16.0)
      i18n (>= 0.6.4, <= 2)
    rack (3.0.9)

PLATFORMS
  ruby
  x86_64-linux

DEPENDENCIES
  billing!
  rack (~> 3.0)
  reporting!

CHECKSUMS
  csv (3.2.8) sha256=aaaa
  i18n (1.14.1) sha256=bbbb
  money (6.16.0) sha256=cccc
  rack (3.0.9) sha256=dddd

RUBY VERSION
   ruby 3.3.0p0

BUNDLED WITH
   2.5.6
`

func TestParseGemfileL1(t *testing.T) {
	base, err := Parse("Gemfile.lock", ".", []byte(sampleGemfileLock))
	if err != nil {
		t.Fatalf("Parse base: %v", err)
	}
	if base.Format != FormatGemfile {
		t.Fatalf("Format = %q, want %q", base.Format, FormatGemfile)
	}

	// Engine-only transitive dep bump narrows to engines/billing + root (not engines/reporting) and shared root is unchanged.
	headStr := strings.Replace(sampleGemfileLock, "i18n (1.14.1)", "i18n (1.14.5)", 2)
	head, err := Parse("Gemfile.lock", ".", []byte(headStr))
	if err != nil {
		t.Fatalf("Parse head: %v", err)
	}
	d, err := Compare(base, head)
	if err != nil {
		t.Fatalf("Compare: %v", err)
	}
	if got, want := d.ChangedProjects(), []string{".", "engines/billing"}; !slices.Equal(got, want) {
		t.Fatalf("ChangedProjects = %v, want %v", got, want)
	}
	if GemfileSharedRootChanged(d, ".") {
		t.Fatalf("expected GemfileSharedRootChanged=false for engine-only gem bump")
	}

	// Shared root gem bump marks GemfileSharedRootChanged=true.
	headRootStr := strings.Replace(sampleGemfileLock, "rack (3.0.9)", "rack (3.0.10)", 2)
	headRoot, err := Parse("Gemfile.lock", ".", []byte(headRootStr))
	if err != nil {
		t.Fatalf("Parse headRoot: %v", err)
	}
	dRoot, err := Compare(base, headRoot)
	if err != nil {
		t.Fatalf("Compare headRoot: %v", err)
	}
	if !GemfileSharedRootChanged(dRoot, ".") {
		t.Fatalf("expected GemfileSharedRootChanged=true for shared root gem bump")
	}

	// Cosmetic blank lines / trailing spaces -> empty ChangedProjects.
	headCosmetic, err := Parse("Gemfile.lock", ".", []byte("\n"+sampleGemfileLock+"\n\n"))
	if err != nil {
		t.Fatalf("Parse cosmetic: %v", err)
	}
	dCos, err := Compare(base, headCosmetic)
	if err != nil {
		t.Fatalf("Compare cosmetic: %v", err)
	}
	if len(dCos.ChangedProjects()) != 0 {
		t.Fatalf("cosmetic changed projects = %v, want empty", dCos.ChangedProjects())
	}

	// Global section changes (BUNDLED WITH, RUBY VERSION, PLATFORMS) fail closed to L0.
	for name, mod := range map[string]string{
		"BUNDLED WITH": strings.Replace(sampleGemfileLock, "2.5.6", "2.5.7", 1),
		"RUBY VERSION": strings.Replace(sampleGemfileLock, "3.3.0p0", "3.3.1p0", 1),
		"PLATFORMS":    strings.Replace(sampleGemfileLock, "x86_64-linux", "arm64-darwin-23", 1),
	} {
		h, err := Parse("Gemfile.lock", ".", []byte(mod))
		if err != nil {
			t.Fatalf("%s parse: %v", name, err)
		}
		if _, err := Compare(base, h); err == nil {
			t.Errorf("%s: expected IncomparableError, got nil", name)
		}
	}

	// Missing DEPENDENCIES section fails closed.
	if _, err := Parse("Gemfile.lock", ".", []byte("GEM\n  specs:\n    rack (3.0.9)\n")); err == nil {
		t.Fatalf("expected parse error without DEPENDENCIES")
	}
}

const sampleNuGetLock = `{
  "version": 1,
  "dependencies": {
    "net8.0": {
      "Newtonsoft.Json": {
        "type": "Direct",
        "requested": "[13.0.1, )",
        "resolved": "13.0.3",
        "contentHash": "sha512-abc"
      },
      "MyLib": {
        "type": "Project",
        "dependencies": {
          "Serilog": "[3.1.1, )"
        }
      },
      "Serilog": {
        "type": "Transitive",
        "resolved": "3.1.1",
        "contentHash": "sha512-serilog"
      }
    }
  }
}`

func TestParseNuGetL1(t *testing.T) {
	base, err := Parse("packages.lock.json", "src/App", []byte(sampleNuGetLock))
	if err != nil {
		t.Fatalf("Parse base: %v", err)
	}
	if base.Format != FormatNuGet {
		t.Fatalf("Format = %q, want %q", base.Format, FormatNuGet)
	}

	// Requested-only edit (same resolved + contentHash) -> unchanged closure!
	headReqOnly := strings.Replace(sampleNuGetLock, `"[13.0.1, )"`, `"[13.0.3, )"`, 1)
	h1, err := Parse("packages.lock.json", "src/App", []byte(headReqOnly))
	if err != nil {
		t.Fatalf("Parse reqOnly: %v", err)
	}
	d1, err := Compare(base, h1)
	if err != nil {
		t.Fatalf("Compare reqOnly: %v", err)
	}
	if len(d1.ChangedProjects()) != 0 {
		t.Fatalf("requested-only edit changed projects %v, want empty", d1.ChangedProjects())
	}

	// Transitive resolved bump -> project closure changes.
	headBump := strings.Replace(sampleNuGetLock, `"3.1.1"`, `"3.1.2"`, 1)
	h2, err := Parse("packages.lock.json", "src/App", []byte(headBump))
	if err != nil {
		t.Fatalf("Parse bump: %v", err)
	}
	d2, err := Compare(base, h2)
	if err != nil {
		t.Fatalf("Compare bump: %v", err)
	}
	if got, want := d2.ChangedProjects(), []string{"src/App"}; !slices.Equal(got, want) {
		t.Fatalf("ChangedProjects = %v, want %v", got, want)
	}

	// Version bump 1 -> 2 -> IncomparableError (L0).
	hVer, err := Parse("packages.lock.json", "src/App", []byte(strings.Replace(sampleNuGetLock, `"version": 1`, `"version": 2`, 1)))
	if err != nil {
		t.Fatalf("Parse v2: %v", err)
	}
	if _, err := Compare(base, hVer); err == nil {
		t.Fatalf("expected version 1->2 to be incomparable")
	}

	// Missing dependencies object -> parse error (L0).
	if _, err := Parse("packages.lock.json", "src/App", []byte(`{"version": 1}`)); err == nil {
		t.Fatalf("expected error on missing dependencies")
	}
}

const sampleMixLock = `%{
  "jason": {:hex, :jason, "1.4.1", "af1504e3", [:mix], [{:decimal, "~> 1.0 or ~> 2.0", [hex: :decimal, repo: "hexpm", optional: true]}], "hexpm", "fbb01ec"},
  "decimal": {:hex, :decimal, "2.1.1", "5611ddc", [:mix], [], "hexpm", "53cfe5f"},
  "custom_git": {:git, "https://example.com/repo.git", "deadbeef", [branch: "main"]},
}
`

func TestParseMixL1(t *testing.T) {
	base, err := Parse("mix.lock", ".", []byte(sampleMixLock))
	if err != nil {
		t.Fatalf("Parse base: %v", err)
	}
	if base.Format != FormatMix {
		t.Fatalf("Format = %q, want %q", base.Format, FormatMix)
	}
	if !base.Nodes["mix:custom_git"].Local {
		t.Fatalf("expected :git entry to have Local=true")
	}
	if base.Nodes["mix:jason"].Deps["decimal"] != "mix:decimal" {
		t.Fatalf("expected jason -> decimal edge, got %+v", base.Nodes["mix:jason"].Deps)
	}

	// Comment/formatting-only change -> unchanged closure.
	headCos, err := Parse("mix.lock", ".", []byte("# comment\n"+sampleMixLock))
	if err != nil {
		t.Fatalf("Parse cos: %v", err)
	}
	dCos, err := Compare(base, headCos)
	if err != nil {
		t.Fatalf("Compare cos: %v", err)
	}
	if len(dCos.ChangedProjects()) != 0 {
		t.Fatalf("cosmetic mix.lock changed %v, want empty", dCos.ChangedProjects())
	}

	// Shortened 3-element :hex tuple fails closed.
	if _, err := Parse("mix.lock", ".", []byte(`%{"jason": {:hex, :jason, "1.4.0"}}`)); err == nil {
		t.Fatalf("expected short hex tuple to fail closed")
	}
	// Unsupported source tag fails closed.
	if _, err := Parse("mix.lock", ".", []byte(`%{"foo": {:svn, "https://x", "1"}}`)); err == nil {
		t.Fatalf("expected unsupported source tag to fail closed")
	}
}
