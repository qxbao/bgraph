package lockfile

import (
	"strings"
	"testing"
)

const pnpm9Sample = `lockfileVersion: '9.0'

importers:
  .:
    dependencies:
      esbuild:
        specifier: ^0.20.0
        version: 0.20.0
      lodash:
        specifier: ^4.17.21
        version: 4.17.21

packages:
  esbuild@0.20.0:
    resolution: {integrity: sha512-esbuild}
  lodash@4.17.21:
    resolution: {integrity: sha512-lodash}

snapshots:
  esbuild@0.20.0: {}
  lodash@4.17.21: {}
`

func TestPnpmV10BuildPolicyL2(t *testing.T) {
	// Without any v10 policy, pnpm 9.0 stays ScriptsKnown=false.
	gNoPol, err := ParseFiles("pnpm-lock.yaml", ".", []byte(pnpm9Sample), mapFiles{
		"pnpm-workspace.yaml": "packages:\n  - packages/*\n",
		"package.json":        `{"name":"root"}`,
	})
	if err != nil {
		t.Fatalf("ParseFiles no policy: %v", err)
	}
	if gNoPol.ScriptsKnown {
		t.Fatalf("expected ScriptsKnown=false without pnpm v10 policy")
	}

	// With onlyBuiltDependencies in pnpm-workspace.yaml: ScriptsKnown=true, lodash=false, esbuild=true.
	wsFiles := mapFiles{
		"pnpm-workspace.yaml": "packages:\n  - packages/*\nonlyBuiltDependencies:\n  - esbuild\n",
		"package.json":        `{"name":"root"}`,
	}
	gPol, err := ParseFiles("pnpm-lock.yaml", ".", []byte(pnpm9Sample), wsFiles)
	if err != nil {
		t.Fatalf("ParseFiles with policy: %v", err)
	}
	if !gPol.ScriptsKnown {
		t.Fatalf("expected ScriptsKnown=true with onlyBuiltDependencies")
	}
	if gPol.Nodes["pnpm:lodash@4.17.21"].Scripts {
		t.Fatalf("expected lodash.Scripts=false")
	}
	if !gPol.Nodes["pnpm:esbuild@0.20.0"].Scripts {
		t.Fatalf("expected esbuild.Scripts=true")
	}

	// With ignoredBuiltDependencies in package.json["pnpm"]: ScriptsKnown=true, both false.
	gIgn, err := ParseFiles("pnpm-lock.yaml", ".", []byte(pnpm9Sample), mapFiles{
		"package.json": `{"name":"root","pnpm":{"ignoredBuiltDependencies":["esbuild"]}}`,
	})
	if err != nil {
		t.Fatalf("ParseFiles ignored: %v", err)
	}
	if !gIgn.ScriptsKnown || gIgn.Nodes["pnpm:esbuild@0.20.0"].Scripts || gIgn.Nodes["pnpm:lodash@4.17.21"].Scripts {
		t.Fatalf("ignoredBuiltDependencies: ScriptsKnown=%v esbuild=%v lodash=%v",
			gIgn.ScriptsKnown, gIgn.Nodes["pnpm:esbuild@0.20.0"].Scripts, gIgn.Nodes["pnpm:lodash@4.17.21"].Scripts)
	}

	// Fail closed on dangerouslyAllowAllBuilds, onlyBuiltDependenciesFile, or .pnpmfile.cjs.
	for name, fs := range map[string]mapFiles{
		"dangerouslyAllowAllBuilds": {
			"pnpm-workspace.yaml": "onlyBuiltDependencies: []\ndangerouslyAllowAllBuilds: true\n",
		},
		"onlyBuiltDependenciesFile": {
			"pnpm-workspace.yaml": "onlyBuiltDependencies: []\nonlyBuiltDependenciesFile: built.json\n",
		},
		"pnpmfile": {
			"pnpm-workspace.yaml": "onlyBuiltDependencies: []\n",
			".pnpmfile.cjs":       "module.exports = {}",
		},
	} {
		g, err := ParseFiles("pnpm-lock.yaml", ".", []byte(pnpm9Sample), fs)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if g.ScriptsKnown {
			t.Errorf("%s: expected fail-closed ScriptsKnown=false", name)
		}
	}
}

func TestBunTrustedDependenciesL2(t *testing.T) {
	lock := `{
  "lockfileVersion": 1,
  "workspaces": {
    "": {
      "name": "root",
      "dependencies": {
        "lodash": "^4.17.21",
        "my-native": "^1.0.0",
        "sharp": "^0.33.0"
      }
    }
  },
  "packages": {
    "lodash": ["lodash@4.17.21", "", {}, "sha512-lodash"],
    "my-native": ["my-native@1.0.0", "", {}, "sha512-native"],
    "sharp": ["sharp@0.33.0", "", {}, "sha512-sharp"]
  }
}`
	files := mapFiles{
		"package.json": `{"name":"root","trustedDependencies":["my-native"]}`,
	}
	g, err := ParseFiles("bun.lock", ".", []byte(lock), files)
	if err != nil {
		t.Fatalf("ParseBun: %v", err)
	}
	if !g.ScriptsKnown {
		t.Fatalf("expected bun ScriptsKnown=true")
	}
	if g.Nodes["bun:lodash"].Scripts {
		t.Fatalf("expected lodash.Scripts=false")
	}
	if !g.Nodes["bun:my-native"].Scripts {
		t.Fatalf("expected trusted my-native.Scripts=true")
	}
	if !g.Nodes["bun:sharp"].Scripts {
		t.Fatalf("expected bunDefaultTrusted sharp.Scripts=true")
	}

	// Changing package.json trustedDependencies makes graphs incomparable.
	g2, err := ParseFiles("bun.lock", ".", []byte(lock), mapFiles{
		"package.json": `{"name":"root","trustedDependencies":["my-native","lodash"]}`,
	})
	if err != nil {
		t.Fatalf("ParseBun g2: %v", err)
	}
	if _, err := Compare(g, g2); err == nil {
		t.Fatalf("expected Compare to fail when package.json trustedDependencies changes")
	}

	// bunfig.toml with unknown [install] key fails closed to ScriptsKnown=false.
	gCfg, err := ParseFiles("bun.lock", ".", []byte(lock), mapFiles{
		"package.json": `{"name":"root"}`,
		"bunfig.toml":  "[install]\nlifecycleScripts = true\n",
	})
	if err != nil {
		t.Fatalf("ParseBun bunfig: %v", err)
	}
	if gCfg.ScriptsKnown {
		t.Fatalf("expected bunfig.toml with unknown [install] option to fail closed ScriptsKnown=false")
	}
}

func TestUvPureWheelScriptsKnown(t *testing.T) {
	lock := `version = 1
revision = 3

[[package]]
name = "demo"
version = "0.1.0"
source = { editable = "." }
dependencies = [
    { name = "pure-lib" },
    { name = "sdist-lib" },
    { name = "native-lib" },
    { name = "git-lib" },
]

[[package]]
name = "pure-lib"
version = "1.0.0"
source = { registry = "https://pypi.org/simple" }
sdist = { url = "https://files/pure_lib-1.0.0.tar.gz", hash = "sha256:a" }
wheels = [
    { url = "https://files/pure_lib-1.0.0-py3-none-any.whl", hash = "sha256:b" },
]

[[package]]
name = "sdist-lib"
version = "1.0.0"
source = { registry = "https://pypi.org/simple" }
sdist = { url = "https://files/sdist_lib-1.0.0.tar.gz", hash = "sha256:c" }

[[package]]
name = "native-lib"
version = "1.0.0"
source = { registry = "https://pypi.org/simple" }
wheels = [
    { url = "https://files/native_lib-1.0.0-cp312-cp312-manylinux_2_17_x86_64.whl", hash = "sha256:d" },
]

[[package]]
name = "git-lib"
version = "1.0.0"
source = { git = "https://github.com/example/git-lib.git?rev=deadbeef" }
`
	g, err := Parse("uv.lock", ".", []byte(lock))
	if err != nil {
		t.Fatalf("Parse uv.lock: %v", err)
	}
	if !g.ScriptsKnown {
		t.Fatalf("expected uv.lock ScriptsKnown=true")
	}
	find := func(name string) *Node {
		for _, n := range g.Nodes {
			if n.Package == name {
				return n
			}
		}
		t.Fatalf("missing node %s", name)
		return nil
	}
	if n := find("pure-lib"); n.Scripts || n.Local {
		t.Fatalf("pure-lib: Scripts=%v Local=%v, want false/false", n.Scripts, n.Local)
	}
	if n := find("sdist-lib"); !n.Scripts || n.Local {
		t.Fatalf("sdist-lib: Scripts=%v Local=%v, want true/false", n.Scripts, n.Local)
	}
	if n := find("native-lib"); !n.Scripts || n.Local {
		t.Fatalf("native-lib: Scripts=%v Local=%v, want true/false", n.Scripts, n.Local)
	}
	if n := find("git-lib"); !n.Scripts || !n.Local {
		t.Fatalf("git-lib: Scripts=%v Local=%v, want true/true", n.Scripts, n.Local)
	}

	// Verify DirectChanges refuses sdist-lib bump while allowing pure-lib bump.
	hPure, err := Parse("uv.lock", ".", []byte(strings.Replace(lock, "sha256:b", "sha256:b2", 1)))
	if err != nil {
		t.Fatal(err)
	}
	dPure, err := Compare(g, hPure)
	if err != nil {
		t.Fatal(err)
	}
	if dc := dPure.DirectChanges("."); dc.Risky != "" || len(dc.Deps) != 1 {
		t.Fatalf("pure-lib DirectChanges = %+v, want non-risky 1 dep", dc)
	}

	hSdist, err := Parse("uv.lock", ".", []byte(strings.Replace(lock, "sha256:c", "sha256:c2", 1)))
	if err != nil {
		t.Fatal(err)
	}
	dSdist, err := Compare(g, hSdist)
	if err != nil {
		t.Fatal(err)
	}
	if dc := dSdist.DirectChanges("."); dc.Risky == "" {
		t.Fatalf("sdist-lib DirectChanges expected Risky != empty, got %+v", dc)
	}
}
