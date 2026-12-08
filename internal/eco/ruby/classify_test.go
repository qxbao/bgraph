package ruby_test

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/ruby"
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

func TestDeletedNestedRubyMarkersClaimedAndWiden(t *testing.T) {
	cases := []struct {
		name       string
		marker     string
		extraFiles map[string]string
		wantReason string
	}{
		{
			name:       "deleted sole nested Gemfile",
			marker:     "engines/billing/Gemfile",
			extraFiles: map[string]string{"engines/billing/Gemfile": "source 'https://rubygems.org'\n"},
			wantReason: model.ReasonManifestChanged,
		},
		{
			name:       "deleted nested Gemfile.lock with Gemfile",
			marker:     "engines/billing/Gemfile.lock",
			extraFiles: map[string]string{"engines/billing/Gemfile": "source 'https://rubygems.org'\n", "engines/billing/Gemfile.lock": "GEM\n  specs:\n"},
			wantReason: model.ReasonLockChanged,
		},
		{
			name:       "deleted sole nested gemspec",
			marker:     "engines/billing/billing.gemspec",
			extraFiles: map[string]string{"engines/billing/billing.gemspec": "Gem::Specification.new { |s| s.name = 'billing' }\n"},
			wantReason: model.ReasonManifestChanged,
		},
		{
			name:       "deleted sole nested .rspec",
			marker:     "engines/billing/.rspec",
			extraFiles: map[string]string{"engines/billing/.rspec": "--require spec_helper\n"},
			wantReason: model.ReasonTestConfig,
		},
		{
			name:       "deleted sole nested Rakefile",
			marker:     "engines/billing/Rakefile",
			extraFiles: map[string]string{"engines/billing/Rakefile": "task :default\n"},
			wantReason: model.ReasonTestConfig,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := map[string]string{
				"Gemfile":                           "source 'https://rubygems.org'\n",
				"spec/root_spec.rb":                 "RSpec.describe('root') {}\n",
				"engines/billing/spec/bill_spec.rb": "RSpec.describe('bill') {}\n",
			}
			for k, v := range tc.extraFiles {
				base[k] = v
			}
			head := maps.Clone(base)
			// Delete the marker (and for Gemfile.lock test, delete Gemfile too so headA has no project at engines/billing).
			delete(head, tc.marker)
			changed := []selector.Changed{{Path: tc.marker, Status: 'D', OldMode: "100644"}}
			if tc.marker == "engines/billing/Gemfile.lock" {
				// Simulate deleting the project's Gemfile in the same commit or earlier: verify ClassifyChange on head without project.
				delete(head, "engines/billing/Gemfile")
			}

			res := selector.Run(context.Background(), selector.Input{
				Base:     "b",
				Head:     "h",
				BaseTree: tree.NewMapTree(base),
				HeadTree: tree.NewMapTree(head),
				Changed:  changed,
				Ecos:     []eco.Ecosystem{ruby.New(nil)},
				Scanner:  scancache.New(),
			})
			got := selectedUnits(res)
			if !slices.Contains(got, "engines/billing/spec/bill_spec.rb") {
				t.Fatalf("deleted %s selected %v, want engines/billing/spec/bill_spec.rb (scope=%s widening=%+v)",
					tc.marker, got, res.Selection.Scope, res.Selection.Widening)
			}
			if !slices.ContainsFunc(res.Selection.Widening, func(w model.Widening) bool {
				return w.Path == tc.marker && w.Reason == tc.wantReason
			}) {
				t.Fatalf("expected widening reason %q for %s, got %+v", tc.wantReason, tc.marker, res.Selection.Widening)
			}
		})
	}
}
