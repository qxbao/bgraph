package python_test

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/python"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

func selectedUnits(res selector.Result) []string {
	out := make([]string, 0, len(res.Selection.Tests))
	for _, st := range res.Selection.Tests {
		out = append(out, st.Unit)
	}
	slices.Sort(out)
	return out
}

func TestMonorepoManifestChangeSelectsDownstreamConsumers(t *testing.T) {
	base := map[string]string{
		"packages/core/pyproject.toml":       "[project]\nname = \"core\"\nversion = \"1.0.0\"\ndependencies = [\"httpx>=0.25\"]\n",
		"packages/core/setup.cfg":            "[metadata]\nname = core\n[options]\ninstall_requires = httpx>=0.25\n",
		"packages/core/setup.py":             "from setuptools import setup\nsetup(name='core')\n",
		"packages/core/Pipfile":              "[packages]\nhttpx = \"*\"\n",
		"packages/core/core/__init__.py":     "",
		"packages/core/core/lib.py":          "def answer():\n    return 42\n",
		"packages/core/tests/test_core.py":   "from core.lib import answer\ndef test_core():\n    assert answer() == 42\n",
		"packages/app/pyproject.toml":        "[project]\nname = \"app\"\nversion = \"1.0.0\"\n",
		"packages/app/tests/test_app.py":     "from core.lib import answer\ndef test_app():\n    assert answer() == 42\n",
		"packages/other/pyproject.toml":      "[project]\nname = \"other\"\nversion = \"1.0.0\"\n",
		"packages/other/tests/test_other.py": "def test_other():\n    assert True\n",
	}

	cases := []struct {
		name string
		path string
		body string
	}{
		{"pyproject.toml", "packages/core/pyproject.toml", "[project]\nname = \"core\"\nversion = \"1.0.0\"\ndependencies = [\"httpx>=0.27\"]\n"},
		{"setup.cfg", "packages/core/setup.cfg", "[metadata]\nname = core\n[options]\ninstall_requires = httpx>=0.27\n"},
		{"setup.py", "packages/core/setup.py", "from setuptools import setup\nsetup(name='core', install_requires=['httpx>=0.27'])\n"},
		{"Pipfile", "packages/core/Pipfile", "[packages]\nhttpx = \"==0.27.0\"\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			head := maps.Clone(base)
			head[tc.path] = tc.body
			res := selector.Run(context.Background(), selector.Input{
				Base:     "b",
				Head:     "h",
				BaseTree: tree.NewMapTree(base),
				HeadTree: tree.NewMapTree(head),
				Changed:  []selector.Changed{{Path: tc.path, Status: 'M', OldMode: "100644", NewMode: "100644"}},
				Ecos:     []eco.Ecosystem{python.New(nil)},
				Scanner:  scancache.New(),
			})
			got := selectedUnits(res)
			want := []string{"packages/app/tests/test_app.py", "packages/core/tests/test_core.py"}
			if !slices.Equal(got, want) {
				t.Fatalf("selected = %v, want %v (widening=%+v)", got, want, res.Selection.Widening)
			}
		})
	}
}

func TestDeletedSolePythonManifestStillClaimed(t *testing.T) {
	base := tree.NewMapTree(map[string]string{
		"pyproject.toml": "[project]\nname = \"solo\"\nversion = \"1.0.0\"\n",
		"pkg/a.py":       "X = 1\n",
	})
	head := tree.NewMapTree(map[string]string{
		"README.md": "empty\n",
	})
	e := python.New(nil)
	ha, err := e.Analyze(context.Background(), head, scancache.New())
	if err != nil {
		t.Fatal(err)
	}
	ws, claimed := e.ClassifyChange("pyproject.toml", base, head, ha)
	if !claimed || len(ws) == 0 || ws[0].Reason != model.ReasonManifestChanged {
		t.Fatalf("ClassifyChange(deleted pyproject.toml) = (%+v, %v), want claimed ReasonManifestChanged", ws, claimed)
	}
}
