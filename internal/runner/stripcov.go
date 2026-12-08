package runner

import (
	"slices"
	"strings"

	"github.com/qxbao/bgraph/internal/model"
)

// stripCoverageTests returns a shallow-cloned slice of SelectedTests with coverage-disabling flags applied for
// narrowed (non-full) runs so repository-wide coverage thresholds (--cov-fail-under, coverageThreshold) do not
// fail partial PR test selections. Callers must NEVER invoke this on TierFull plans.
func stripCoverageTests(tests []model.SelectedTest) ([]model.SelectedTest, bool) {
	if len(tests) == 0 {
		return tests, false
	}
	out := slices.Clone(tests)
	changed := false
	for i := range out {
		args, mod := stripCoverageRunnerArgs(out[i].Runner, out[i].RunnerArgs)
		if mod {
			out[i].RunnerArgs = args
			changed = true
		}
	}
	return out, changed
}

func insertBeforeDoubleDash(args []string, flag string) []string {
	for i, a := range args {
		if a == "--" {
			out := make([]string, 0, len(args)+1)
			out = append(out, args[:i]...)
			out = append(out, flag)
			out = append(out, args[i:]...)
			return out
		}
	}
	return append(args, flag)
}

func stripCoverageRunnerArgs(runnerName string, args []string) ([]string, bool) {
	switch runnerName {
	case "pytest":
		var cleaned []string
		hasNoCov := false
		mod := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				cleaned = append(cleaned, args[i:]...)
				break
			}
			if a == "--no-cov" {
				hasNoCov = true
				cleaned = append(cleaned, a)
				continue
			}
			if a == "--cov-fail-under" {
				mod = true
				if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
					i++
				}
				continue
			}
			if strings.HasPrefix(a, "--cov-fail-under=") {
				mod = true
				continue
			}
			cleaned = append(cleaned, a)
		}
		if !hasNoCov {
			cleaned = insertBeforeDoubleDash(cleaned, "--no-cov")
			mod = true
		}
		return cleaned, mod

	case "vitest", "jest", "bun":
		var cleaned []string
		hasDisabled := false
		mod := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				cleaned = append(cleaned, args[i:]...)
				break
			}
			switch {
			case a == "--coverage=false" || a == "--no-coverage" || a == "--coverage.enabled=false":
				hasDisabled = true
				cleaned = append(cleaned, a)
			case a == "--coverage" || a == "--coverage=true" || a == "--coverage.enabled=true" || a == "--coverage.enabled":
				mod = true
			case strings.HasPrefix(a, "--coverageThreshold") || strings.HasPrefix(a, "--coverage.thresholds"):
				mod = true
				if !strings.Contains(a, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
					i++
				}
			default:
				cleaned = append(cleaned, a)
			}
		}
		if !hasDisabled {
			cleaned = insertBeforeDoubleDash(cleaned, "--coverage=false")
			mod = true
		}
		return cleaned, mod

	case "go":
		// Strip explicit -cover / -coverprofile from [runner_args] on narrowed runs without adding unknown flags.
		var cleaned []string
		mod := false
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "-args" {
				cleaned = append(cleaned, args[i:]...)
				break
			}
			switch {
			case a == "-cover" || a == "--cover" || strings.HasPrefix(a, "-cover=") || strings.HasPrefix(a, "--cover="):
				mod = true
			case a == "-coverprofile" || a == "--coverprofile" || a == "-covermode" || a == "--covermode" || a == "-coverpkg" || a == "--coverpkg":
				mod = true
				if i+1 < len(args) {
					i++
				}
			case strings.HasPrefix(a, "-coverprofile=") || strings.HasPrefix(a, "--coverprofile=") ||
				strings.HasPrefix(a, "-covermode=") || strings.HasPrefix(a, "--covermode=") ||
				strings.HasPrefix(a, "-coverpkg=") || strings.HasPrefix(a, "--coverpkg="):
				mod = true
			default:
				cleaned = append(cleaned, a)
			}
		}
		return cleaned, mod
	}
	return args, false
}
