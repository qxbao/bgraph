package evalkit

import (
	"testing"
)

func TestCheckLockGraph(t *testing.T) {
	gem := "GEM\n  remote: https://rubygems.org/\n  specs:\n    mini_portile2 (2.8.5)\n    nokogiri (1.16.0)\n      mini_portile2 (~> 2.8.2)\n      racc (~> 1.4)\n" +
		"    nokogiri (1.16.0-x86_64-linux)\n      racc (~> 1.4)\n    racc (1.7.3)\n\nPLATFORMS\n  ruby\n  x86_64-linux\n\nDEPENDENCIES\n  nokogiri\n\nBUNDLED WITH\n   2.5.3\n"
	nuget := `{"version": 1, "dependencies": {"net8.0": {
	  "Serilog": {"type": "Direct", "requested": "[3.1.1, )", "resolved": "3.1.1", "contentHash": "a"},
	  "Serilog.Sinks.Console": {"type": "Direct", "requested": "[5.0.0, )", "resolved": "5.0.0", "contentHash": "b", "dependencies": {"Serilog": "3.1.1"}},
	  "System.Text.Json": {"type": "Transitive", "resolved": "8.0.0", "contentHash": "c", "dependencies": {"System.Text.Encodings.Web": "8.0.0"}},
	  "System.Text.Encodings.Web": {"type": "Transitive", "resolved": "8.0.0", "contentHash": "d"},
	  "core": {"type": "Project", "dependencies": {"System.Text.Json": "[8.0.0, )"}}
	}}}`
	mix := `%{
  "jason": {:hex, :jason, "1.4.1", "af1504e35f629ddcdd6addb3513c3853991f694921b1b9368b0bd32beb9f1b63", [:mix], [{:decimal, "~> 1.0 or ~> 2.0", [hex: :decimal, repo: "hexpm", optional: true]}], "hexpm", "fbb01ecdfd565b56261302f7e1fcc27c4fb8f32d56eab74db621fc154604a7a1"},
  "decimal": {:hex, :decimal, "2.1.1", "5611dca5d4b2c3dd497dec8f68751f1f1a54755e8ed2a966c2633cf885973ad6", [:mix], [], "hexpm", "53cfe5f497ed0e7771ae1a475575603d77425099ba5faef9394932b35020ffcc"},
}
`
	for _, tc := range []struct{ path, data string }{{"Gemfile.lock", gem}, {"src/Api/packages.lock.json", nuget}, {"mix.lock", mix}} {
		msg := checkLockGraph(tc.path, []byte(tc.data))
		t.Logf("%s: %q", tc.path, msg)
		if msg != "" {
			t.Errorf("%s: %s", tc.path, msg)
		}
	}
}
