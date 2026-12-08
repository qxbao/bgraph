package dotnetdyn

import (
	"testing"

	"github.com/qxbao/bgraph/internal/tree"
)

func TestNormalizeRuntimeLinePortability(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{
			in:   "Microsoft.NETCore.App 8.0.10 [/usr/share/dotnet/shared/Microsoft.NETCore.App]",
			want: "Microsoft.NETCore.App 8.0.10",
		},
		{
			in:   `Microsoft.AspNetCore.App 8.0.10 [C:\Program Files\dotnet\shared\Microsoft.AspNetCore.App]`,
			want: "Microsoft.AspNetCore.App 8.0.10",
		},
		{
			in:   "Microsoft.NETCore.App 9.0.1 [/home/runner/.dotnet/shared/Microsoft.NETCore.App]",
			want: "Microsoft.NETCore.App 9.0.1",
		},
		{
			in:   "8.0.404",
			want: "8.0.404",
		},
	}
	for _, tc := range cases {
		if got := NormalizeRuntimeLine(tc.in); got != tc.want {
			t.Errorf("NormalizeRuntimeLine(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Cross-host fingerprint equality when only install prefixes differ.
	mt := tree.NewMapTree(map[string]string{"app.csproj": "<Project/>"})
	ciSDK := []string{
		"--version 8.0.404",
		"--list-runtimes " + NormalizeRuntimeLine("Microsoft.NETCore.App 8.0.10 [/home/runner/.dotnet/shared/Microsoft.NETCore.App]"),
	}
	devSDK := []string{
		"--version 8.0.404",
		"--list-runtimes " + NormalizeRuntimeLine("Microsoft.NETCore.App 8.0.10 [/opt/homebrew/share/dotnet/shared/Microsoft.NETCore.App]"),
	}
	diffSDK := []string{
		"--version 8.0.404",
		"--list-runtimes " + NormalizeRuntimeLine("Microsoft.NETCore.App 8.0.11 [/opt/homebrew/share/dotnet/shared/Microsoft.NETCore.App]"),
	}
	fpCI := Fingerprint(ciSDK, nil, mt)
	fpDev := Fingerprint(devSDK, nil, mt)
	fpDiff := Fingerprint(diffSDK, nil, mt)
	if fpCI != fpDev {
		t.Fatalf("expected identical portable fingerprint across install paths: %s vs %s", fpCI, fpDev)
	}
	if fpCI == fpDiff {
		t.Fatalf("expected runtime version bump to change fingerprint")
	}
}
