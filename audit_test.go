package bgraph

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/audit"
)

func initAuditTestRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(cfg, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	for _, k := range []string{"AUTHOR", "COMMITTER"} {
		t.Setenv("GIT_"+k+"_NAME", "t")
		t.Setenv("GIT_"+k+"_EMAIL", "t@example.com")
	}
	root := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-c", "core.autocrlf=false"}, args...)...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", "-b", "main")
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "init")
	return root
}

func editRepoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustParseAudit(t *testing.T, raw, format string) AuditResult {
	t.Helper()
	r, err := audit.ParseBytes([]byte(raw), format)
	if err != nil {
		t.Fatalf("ParseBytes(%s): %v", format, err)
	}
	return r
}

func TestAuditMavenAndKotlinModules(t *testing.T) {
	root := initAuditTestRepo(t, map[string]string{
		"pom.xml":                                `<project><modelVersion>4.0.0</modelVersion><groupId>com.fx</groupId><artifactId>root</artifactId><version>1.0</version><packaging>pom</packaging><modules><module>mod-a</module><module>mod-b</module></modules></project>`,
		"mod-a/pom.xml":                          `<project><modelVersion>4.0.0</modelVersion><parent><groupId>com.fx</groupId><artifactId>root</artifactId><version>1.0</version></parent><artifactId>mod-a</artifactId></project>`,
		"mod-a/src/main/java/com/fx/a/SvcA.java": `package com.fx.a; public class SvcA { public static int v() { return 1; } }`,
		"mod-a/src/test/java/com/fx/a/SvcATest.java": `package com.fx.a; public class SvcATest {}`,
		"mod-b/pom.xml":                              `<project><modelVersion>4.0.0</modelVersion><parent><groupId>com.fx</groupId><artifactId>root</artifactId><version>1.0</version></parent><artifactId>mod-b</artifactId></project>`,
		"mod-b/src/main/java/com/fx/b/SvcB.java":     `package com.fx.b; public class SvcB { public static int v() { return 1; } }`,
		"mod-b/src/test/java/com/fx/b/SvcBTest.java": `package com.fx.b; public class SvcBTest {}`,
		"mod-b/src/test/kotlin/com/fx/b/Specs.kt":    "package com.fx.b\nclass OrderSpec {}\n",
	})
	editRepoFile(t, root, "mod-a/src/main/java/com/fx/a/SvcA.java", `package com.fx.a; public class SvcA { public static int v() { return 2; } }`)

	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	junit := `<?xml version="1.0"?>
<testsuites>
  <testsuite name="com.fx.a.SvcATest">
    <testcase classname="com.fx.a.SvcATest" name="works"><failure message="a failed"/></testcase>
  </testsuite>
  <testsuite name="com.fx.b.SvcBTest">
    <testcase classname="com.fx.b.SvcBTest$NestedCase" name="nested"><failure message="b nested failed"/></testcase>
    <testcase classname="com.fx.b.OrderSpec" name="kotlin multi-class file"><failure message="kt failed"/></testcase>
  </testsuite>
</testsuites>`
	rep, err := ix.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{mustParseAudit(t, junit, "auto")})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Clean || rep.Failed != 3 || len(rep.Unmapped) != 0 || len(rep.Missed) != 2 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if rep.Missed[0].Unit != "maven:mod-b" || rep.Missed[0].File != "mod-b/src/test/java/com/fx/b/SvcBTest.java" {
		t.Errorf("missed[0] = %+v", rep.Missed[0])
	}
	if rep.Missed[1].Unit != "maven:mod-b" || rep.Missed[1].File != "mod-b/src/test/kotlin/com/fx/b/Specs.kt" {
		t.Errorf("missed[1] = %+v", rep.Missed[1])
	}
}

func TestAuditDotnetTRXAndJUnit(t *testing.T) {
	root := initAuditTestRepo(t, map[string]string{
		"Root.Tool.csproj":                       `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><TargetFramework>net8.0</TargetFramework></PropertyGroup></Project>`,
		"src/Alpha/Alpha.csproj":                 `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><TargetFramework>net8.0</TargetFramework></PropertyGroup></Project>`,
		"src/Alpha/Calc.cs":                      "namespace Alpha; public class Calc { public static int Add(int a, int b) => a + b; }\n",
		"tests/Alpha.Tests/Alpha.Tests.csproj":   `<Project Sdk="Microsoft.NET.Sdk"><ItemGroup><ProjectReference Include="../../src/Alpha/Alpha.csproj" /></ItemGroup></Project>`,
		"tests/Alpha.Tests/CalcTests.cs":         "namespace Alpha.Tests; public class CalcTests {}\n",
		"src/Beta/Beta.csproj":                   `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><TargetFramework>net8.0</TargetFramework></PropertyGroup></Project>`,
		"src/Beta/Billing.cs":                    "namespace Beta; public class Billing { public static int Charge() => 1; }\n",
		"tests/Beta.Tests/Beta.Tests.csproj":     `<Project Sdk="Microsoft.NET.Sdk"><ItemGroup><ProjectReference Include="../../src/Beta/Beta.csproj" /></ItemGroup></Project>`,
		"tests/Beta.Tests/BillingTests.Part1.cs": "namespace Beta.Tests; public partial class BillingTests {}\n",
		"tests/Beta.Tests/BillingTests.Part2.cs": "namespace Beta.Tests; public partial class BillingTests {}\n",
	})
	editRepoFile(t, root, "src/Alpha/Calc.cs", "namespace Alpha; public class Calc { public static int Add(int a, int b) => a + b + 1; }\n")

	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	trx := `<?xml version="1.0" encoding="utf-8"?>
<TestRun xmlns="http://microsoft.com/schemas/VisualStudio/TeamTest/2010">
  <TestDefinitions>
    <UnitTest id="1" storage="` + root + `/tests/Alpha.Tests/bin/Debug/net8.0/Alpha.Tests.dll">
      <TestMethod className="Alpha.Tests.CalcTests" name="Add_Works" />
    </UnitTest>
    <UnitTest id="2">
      <TestMethod className="Beta.Tests.BillingTests+Nested" name="Partial_Class_Maps_Once" />
    </UnitTest>
    <UnitTest id="3" storage="` + root + `/artifacts/bin/Beta.Tests/debug/Beta.Tests.dll">
      <TestMethod className="GeneratedNs.RuntimeGeneratedTests" name="From_Assembly_Stem" />
    </UnitTest>
  </TestDefinitions>
  <Results>
    <UnitTestResult testId="1" testName="Add_Works" outcome="Failed" />
    <UnitTestResult testId="2" testName="Partial_Class_Maps_Once" outcome="Failed" />
    <UnitTestResult testId="3" testName="From_Assembly_Stem" outcome="Failed" />
  </Results>
</TestRun>`
	rep, err := ix.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{mustParseAudit(t, trx, "auto")})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Clean || rep.Failed != 3 || len(rep.Unmapped) != 0 || len(rep.Missed) != 2 {
		t.Fatalf("unexpected TRX audit report: %+v", rep)
	}
	for i, m := range rep.Missed {
		if m.Unit != "dotnet:tests/Beta.Tests/Beta.Tests.csproj" {
			t.Errorf("missed[%d] = %+v", i, m)
		}
	}
}

func TestAuditPHPJUnitFileAndClass(t *testing.T) {
	root := initAuditTestRepo(t, map[string]string{
		"services/auth/composer.json":            `{"name":"fx/auth","autoload":{"psr-4":{"Fx\\Auth\\":"src/"}}}`,
		"services/auth/phpunit.xml":              `<phpunit><testsuites><testsuite name="default"><directory>tests</directory></testsuite></testsuites></phpunit>`,
		"services/auth/src/Login.php":            "<?php\nnamespace Fx\\Auth;\nclass Login { public function ok(): bool { return true; } }\n",
		"services/auth/tests/LoginTest.php":      "<?php\nnamespace Fx\\Auth\\Tests;\nclass LoginTest {}\n",
		"services/billing/composer.json":         `{"name":"fx/billing","autoload":{"psr-4":{"Fx\\Billing\\":"src/"}}}`,
		"services/billing/phpunit.xml":           `<phpunit><testsuites><testsuite name="default"><directory>tests</directory></testsuite></testsuites></phpunit>`,
		"services/billing/src/Invoice.php":       "<?php\nnamespace Fx\\Billing;\nclass Invoice { public function total(): int { return 10; } }\n",
		"services/billing/tests/InvoiceTest.php": "<?php\nnamespace Fx\\Billing\\Tests;\nclass InvoiceTest {}\n",
		"services/billing/tests/TaxTest.php":     "<?php\nnamespace Fx\\Billing\\Tests;\nclass TaxTest {}\n",
	})
	editRepoFile(t, root, "services/auth/src/Login.php", "<?php\nnamespace Fx\\Auth;\nclass Login { public function ok(): bool { return false; } }\n")

	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	junit := `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="default">
    <testcase name="testOk" file="` + filepath.ToSlash(root) + `/services/auth/tests/LoginTest.php" class="Fx\Auth\Tests\LoginTest"><failure/></testcase>
    <testcase name="testTotal" file="services/billing/tests/InvoiceTest.php" class="Fx\Billing\Tests\InvoiceTest"><failure/></testcase>
    <testcase name="testRate" classname="Fx.Billing.Tests.TaxTest"><failure/></testcase>
  </testsuite>
</testsuites>`
	rep, err := ix.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{mustParseAudit(t, junit, "auto")})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Clean || rep.Failed != 3 || len(rep.Unmapped) != 0 || len(rep.Missed) != 2 {
		t.Fatalf("unexpected PHP audit report: %+v", rep)
	}
	if rep.Missed[0].Unit != "services/billing::php" || rep.Missed[0].File != "services/billing/tests/InvoiceTest.php" {
		t.Errorf("missed[0] = %+v", rep.Missed[0])
	}
	if rep.Missed[1].Unit != "services/billing::php" || rep.Missed[1].File != "services/billing/tests/TaxTest.php" {
		t.Errorf("missed[1] = %+v", rep.Missed[1])
	}
}

func TestAuditRustWorkspaceNextestAndDocTests(t *testing.T) {
	root := initAuditTestRepo(t, map[string]string{
		"Cargo.toml": `[workspace]
members = ["crates/alpha", "crates/beta"]
resolver = "2"
`,
		"crates/alpha/Cargo.toml": `[package]
name = "fx-alpha"
version = "0.1.0"
edition = "2021"
`,
		"crates/alpha/src/lib.rs":     "pub fn alpha() -> i32 { 1 }\n#[cfg(test)]\nmod tests { #[test] fn alpha_unit() {} }\n",
		"crates/alpha/tests/integ.rs": "#[test]\nfn alpha_integ() {}\n",
		"crates/beta/Cargo.toml": `[package]
name = "fx-beta"
version = "0.1.0"
edition = "2021"
`,
		"crates/beta/src/lib.rs":   "pub fn beta() -> i32 { 2 }\n#[cfg(test)]\nmod tests { #[tokio::test] async fn beta_async() {} }\n",
		"crates/beta/src/main.rs":  "fn main() {}\n#[test]\nfn beta_cli() {}\n",
		"crates/beta/tests/api.rs": "#[test]\nfn beta_api() {}\n",
	})
	editRepoFile(t, root, "crates/alpha/src/lib.rs", "pub fn alpha() -> i32 { 99 }\n#[cfg(test)]\nmod tests { #[test] fn alpha_unit() {} }\n")

	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	junit := `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="fx-alpha">
    <testcase classname="fx-alpha" name="tests::alpha_unit"><failure/></testcase>
    <testcase classname="fx-alpha::integ" name="alpha_integ"><failure/></testcase>
  </testsuite>
  <testsuite name="fx-beta">
    <testcase classname="fx-beta::api" name="beta_api"><failure/></testcase>
    <testcase classname="fx-beta::bin/fx-beta" name="beta_cli"><failure/></testcase>
    <testcase classname="fx_beta::tests" name="beta_async"><failure/></testcase>
    <testcase classname="doctest" name="crates/beta/src/lib.rs - beta (line 1)"><failure/></testcase>
  </testsuite>
</testsuites>`
	rep, err := ix.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{mustParseAudit(t, junit, "auto")})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Clean || rep.Failed != 6 || len(rep.Unmapped) != 0 || len(rep.Missed) != 4 {
		t.Fatalf("unexpected Rust audit report: %+v", rep)
	}
	gotUnits := []string{rep.Missed[0].Unit, rep.Missed[1].Unit, rep.Missed[2].Unit, rep.Missed[3].Unit}
	wantUnits := []string{"crates/beta::test:api", "crates/beta::bin:fx-beta", "crates/beta::lib", "crates/beta::doc"}
	for i := range wantUnits {
		if gotUnits[i] != wantUnits[i] {
			t.Errorf("missed[%d] unit = %q, want %q (all=%v)", i, gotUnits[i], wantUnits[i], gotUnits)
		}
	}

	// Regression: when crates/beta::lib IS selected and crates/beta::bin:fx-beta is NOT selected, a cargo2junit/libtest
	// failure in main.rs inside <testsuite name="fx-beta"> must resolve via ensureRustFns to crates/beta::bin:fx-beta (Missed),
	// never short-circuiting on bare f.Suite = "fx-beta" to ::lib.
	an, err := ix.analyzeRev(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	selLibOnly := Selection{
		Scope:   TierGraph,
		Changed: []string{"crates/beta/src/lib.rs"},
		Tests: []SelectedTest{
			{Unit: "crates/beta::lib", Project: "crates/beta", Runner: "cargo"},
		},
	}
	binJUnit := `<testsuite name="fx-beta"><testcase classname="fx_beta::cli" name="beta_cli"><failure/></testcase></testsuite>`
	repBin := ix.auditSelection(selLibOnly, false, 7, an, []AuditResult{mustParseAudit(t, binJUnit, "junit")})
	if repBin.Clean || len(repBin.Missed) != 1 || repBin.Missed[0].Unit != "crates/beta::bin:fx-beta" || len(repBin.Unmapped) != 0 {
		t.Fatalf("expected Missed on crates/beta::bin:fx-beta when only ::lib is selected, got %+v", repBin)
	}
	// Unknown macro-generated fn inside <testsuite name="fx-beta"> when crate is partially selected must be Unmapped (not Covered).
	macroJUnit := `<testsuite name="fx-beta"><testcase classname="fx_beta::gen" name="generated_case"><failure/></testcase></testsuite>`
	repMacro := ix.auditSelection(selLibOnly, false, 7, an, []AuditResult{mustParseAudit(t, macroJUnit, "junit")})
	if len(repMacro.Missed) != 0 || len(repMacro.Unmapped) != 1 {
		t.Fatalf("expected Unmapped for unknown fn in partially selected crate, got %+v", repMacro)
	}
}

func TestAuditSwiftTargets(t *testing.T) {
	root := initAuditTestRepo(t, map[string]string{
		"Package.swift": `// swift-tools-version: 5.9
import PackageDescription
let package = Package(
    name: "Kit",
    targets: [
        .target(name: "CoreA"),
        .target(name: "CoreB"),
        .testTarget(name: "CoreATests", dependencies: ["CoreA"]),
        .testTarget(name: "CoreBTests", dependencies: ["CoreB"]),
    ]
)
`,
		"Sources/CoreA/A.swift":         "public func valA() -> Int { 1 }\n",
		"Sources/CoreB/B.swift":         "public func valB() -> Int { 2 }\n",
		"Tests/CoreATests/ATests.swift": "import XCTest\nfinal class ATests: XCTestCase { func testA() {} }\n",
		"Tests/CoreBTests/BTests.swift": "import XCTest\nfinal class BTests: XCTestCase { func testB() {} }\n",
	})
	editRepoFile(t, root, "Sources/CoreA/A.swift", "public func valA() -> Int { 3 }\n")

	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	junit := `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="CoreATests.ATests">
    <testcase classname="CoreATests.ATests" name="testA"><failure/></testcase>
  </testsuite>
  <testsuite name="CoreBTests.BTests">
    <testcase classname="CoreBTests.BTests" name="testB"><failure/></testcase>
  </testsuite>
</testsuites>`
	rep, err := ix.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{mustParseAudit(t, junit, "auto")})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Clean || rep.Failed != 2 || len(rep.Unmapped) != 0 || len(rep.Missed) != 1 || rep.Missed[0].Unit != "swift:.::test:CoreBTests" {
		t.Fatalf("unexpected Swift audit report: %+v", rep)
	}
}

func TestAuditCPPCTestAndGTest(t *testing.T) {
	root := initAuditTestRepo(t, map[string]string{
		"CMakeLists.txt": `cmake_minimum_required(VERSION 3.20)
project(demo CXX)
enable_testing()
add_library(liba a.cpp)
add_executable(test_a_bin test_a.cpp)
target_link_libraries(test_a_bin PRIVATE liba)
add_test(NAME ctest_a COMMAND test_a_bin)

add_library(libb b.cpp)
add_executable(test_b_bin test_b.cpp)
target_link_libraries(test_b_bin PRIVATE libb)
add_test(NAME ctest_b COMMAND test_b_bin)
`,
		"a.h":        "int fa();\n",
		"a.cpp":      "#include \"a.h\"\nint fa() { return 1; }\n",
		"test_a.cpp": "#include \"a.h\"\nTEST(AlphaSuite, Works) {}\nint main() { return fa(); }\n",
		"b.h":        "int fb();\n",
		"b.cpp":      "#include \"b.h\"\nint fb() { return 2; }\n",
		"test_b.cpp": "#include \"b.h\"\nTEST_F(BetaFixture, HandlesEdge) {}\nint main() { return fb(); }\n",
	})
	editRepoFile(t, root, "a.cpp", "#include \"a.h\"\nint fa() { return 42; }\n")

	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	junit := `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="CTest">
  <testcase classname="ctest_a" name="ctest_a"><failure/></testcase>
  <testcase classname="ctest_b" name="ctest_b"><failure/></testcase>
  <testcase classname="BetaFixture" name="HandlesEdge"><failure/></testcase>
</testsuite>`
	rep, err := ix.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{mustParseAudit(t, junit, "auto")})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Clean || rep.Failed != 3 || len(rep.Unmapped) != 0 || len(rep.Missed) != 2 {
		t.Fatalf("unexpected C/C++ audit report: %+v", rep)
	}
	for i, m := range rep.Missed {
		if m.Unit != "cpp:cmake:.::test:ctest_b" {
			t.Errorf("missed[%d] = %+v", i, m)
		}
	}
}

func TestAuditDynamicClassFilterAndAmbiguity(t *testing.T) {
	root := initAuditTestRepo(t, map[string]string{
		// JVM Maven module
		"jvm/pom.xml":                               `<project><modelVersion>4.0.0</modelVersion><groupId>com.fx</groupId><artifactId>jvm</artifactId><version>1.0</version></project>`,
		"jvm/src/test/java/com/fx/KeptTest.java":    "package com.fx; public class KeptTest {}\n",
		"jvm/src/test/java/com/fx/RemovedTest.java": "package com.fx; public class RemovedTest {}\n",
		// Sibling JVM modules with an identically named test class for Kleene ambiguity checks
		"dup-a/pom.xml": `<project><modelVersion>4.0.0</modelVersion><groupId>com.fx</groupId><artifactId>dup-a</artifactId><version>1.0</version></project>`,
		"dup-a/src/test/java/com/dup/SharedTest.java": "package com.dup; public class SharedTest {}\n",
		"dup-b/pom.xml": `<project><modelVersion>4.0.0</modelVersion><groupId>com.fx</groupId><artifactId>dup-b</artifactId><version>1.0</version></project>`,
		"dup-b/src/test/java/com/dup/SharedTest.java": "package com.dup; public class SharedTest {}\n",
		// .NET test project
		"net/App.Tests.csproj": `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><TargetFramework>net8.0</TargetFramework></PropertyGroup></Project>`,
		"net/KeptTests.cs":     "namespace Net.Tests; public class KeptTests {}\n",
		"net/RemovedTests.cs":  "namespace Net.Tests; public class RemovedTests {}\n",
		// PHP project
		"php/composer.json":         `{"name":"fx/php"}`,
		"php/phpunit.xml":           `<phpunit><testsuites><testsuite name="all"><directory>tests</directory></testsuite></testsuites></phpunit>`,
		"php/tests/KeptTest.php":    "<?php\nnamespace Php\\Tests;\nclass KeptTest {}\n",
		"php/tests/RemovedTest.php": "<?php\nnamespace Php\\Tests;\nclass RemovedTest {}\n",
		// Go module (for JUnit gotestsum ClassFilter check)
		"go/go.mod":        "module example.com/gofx\n\ngo 1.22\n",
		"go/pkg/p_test.go": "package pkg\nimport \"testing\"\nfunc TestKept(t *testing.T) {}\nfunc TestRemoved(t *testing.T) {}\n",
	})

	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	an, err := ix.analyzeRev(ctx, "")
	if err != nil {
		t.Fatal(err)
	}

	sel := Selection{
		Scope:   TierGraph,
		Changed: []string{"jvm/src/main/X.java"},
		Tests: []SelectedTest{
			{Unit: "maven:jvm", Project: "jvm", Runner: "maven", ClassFilter: true, Classes: []string{"com.fx.KeptTest"}},
			{Unit: "dotnet:net/App.Tests.csproj", Project: "net", Runner: "dotnet", ClassFilter: true, Classes: []string{"Net.Tests.KeptTests"}},
			{Unit: "php::php", Project: "php", Runner: "phpunit", ClassFilter: true, Classes: []string{"php/tests/KeptTest.php"}},
			{Unit: "go:go/pkg", Project: "go", Dir: "go/pkg", Runner: "go", ClassFilter: true, Classes: []string{"TestKept"}},
			{Unit: "maven:dup-a", Project: "dup-a", Runner: "maven"}, // dup-a selected, dup-b NOT selected
		},
		Narrowed: []NarrowedTest{
			{Unit: "maven:jvm#com.fx.RemovedTest", Reason: "record by jvmdyn: 0 changed deps"},
			{Unit: "dotnet:net/App.Tests.csproj#Net.Tests.RemovedTests", Reason: "record by dotnetdyn: 0 changed deps"},
			{Unit: "php::php#php/tests/RemovedTest.php", Reason: "record by phpdyn: saw none of the changed functions"},
			{Unit: "go:go/pkg#TestRemoved", Reason: "record by godyn: did not execute changed lines"},
		},
	}

	junit := `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="suite">
    <testcase classname="com.fx.KeptTest$Inner" name="okNested"><failure/></testcase>
    <testcase classname="com.fx.RemovedTest$Inner" name="missedNested"><failure/></testcase>
    <testcase file="php/tests/KeptTest.php" name="testKept"><failure/></testcase>
    <testcase file="php/tests/RemovedTest.php" name="testRemoved"><failure/></testcase>
    <testcase classname="example.com/gofx/pkg" name="TestKept/sub"><failure/></testcase>
    <testcase classname="example.com/gofx/pkg" name="TestRemoved/sub"><failure/></testcase>
    <testcase classname="example.com/gofx/pkg" name="(package failed)"><failure/></testcase>
    <testcase classname="example.com/gofx/pkg" name="TestMain"><failure/></testcase>
    <testcase classname="com.dup.SharedTest" name="ambigMixed"><failure/></testcase>
  </testsuite>
  <testsuite name="example.com/gofx/pkg">
    <error message="package build failed"/>
  </testsuite>
</testsuites>`
	trx := `<?xml version="1.0" encoding="utf-8"?>
<TestRun xmlns="http://microsoft.com/schemas/VisualStudio/TeamTest/2010">
  <TestDefinitions>
    <UnitTest id="1"><TestMethod className="Net.Tests.KeptTests+Sub" name="Kept" /></UnitTest>
    <UnitTest id="2"><TestMethod className="Net.Tests.RemovedTests` + "`" + `1" name="Removed" /></UnitTest>
  </TestDefinitions>
  <Results>
    <UnitTestResult testId="1" testName="Kept" outcome="Failed" />
    <UnitTestResult testId="2" testName="Removed" outcome="Failed" />
  </Results>
</TestRun>`

	rep := ix.auditSelection(sel, false, 10, an, []AuditResult{
		mustParseAudit(t, junit, "auto"),
		mustParseAudit(t, trx, "auto"),
	})
	if rep.Clean || rep.Failed != 12 || len(rep.Missed) != 4 || len(rep.Unmapped) != 1 {
		t.Fatalf("unexpected ClassFilter report: failed=%d missed=%+v unmapped=%+v", rep.Failed, rep.Missed, rep.Unmapped)
	}
	for _, wantSub := range []string{"jvmdyn", "phpdyn", "godyn", "dotnetdyn"} {
		found := false
		for _, m := range rep.Missed {
			if strings.Contains(m.Reason, wantSub) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected dynamic reason containing %q in %+v", wantSub, rep.Missed)
		}
	}
	if !strings.Contains(rep.Unmapped[0].Reason, "ambiguous across units") {
		t.Errorf("expected mixed-coverage duplicate class to be ambiguous unmapped, got %+v", rep.Unmapped[0])
	}

	// Kleene case 2: when NEITHER dup-a nor dup-b is selected, SharedTest is guaranteed missed!
	selNone := Selection{Scope: TierGraph, Changed: []string{"jvm/src/main/X.java"}}
	repNone := ix.auditSelection(selNone, false, 10, an, []AuditResult{
		mustParseAudit(t, `<testsuite><testcase classname="com.dup.SharedTest" name="x"><failure/></testcase></testsuite>`, "junit"),
	})
	if repNone.Clean || len(repNone.Missed) != 1 || len(repNone.Unmapped) != 0 || !strings.Contains(repNone.Missed[0].Reason, "maven:dup-a, maven:dup-b") {
		t.Errorf("both unselected duplicate units must be Missed, got %+v", repNone)
	}

	// Kleene case 1: when BOTH dup-a and dup-b are selected, SharedTest is guaranteed covered!
	selBoth := Selection{Scope: TierGraph, Changed: []string{"jvm/src/main/X.java"}, Tests: []SelectedTest{
		{Unit: "maven:dup-a", Project: "dup-a", Runner: "maven"},
		{Unit: "maven:dup-b", Project: "dup-b", Runner: "maven"},
	}}
	repBoth := ix.auditSelection(selBoth, false, 10, an, []AuditResult{
		mustParseAudit(t, `<testsuite><testcase classname="com.dup.SharedTest" name="x"><failure/></testcase></testsuite>`, "junit"),
	})
	if !repBoth.Clean || len(repBoth.Missed) != 0 || len(repBoth.Unmapped) != 0 {
		t.Errorf("both selected duplicate units must be Covered, got %+v", repBoth)
	}
}

func TestAuditGradleRootAndJVMTypeStemCollision(t *testing.T) {
	root := initAuditTestRepo(t, map[string]string{
		"settings.gradle":                      "include('sub')\n",
		"build.gradle":                         "plugins { id 'java' }\n",
		"src/main/java/com/root/RootMain.java": "package com.root; public class RootMain {}\n",
		"src/test/java/com/root/RootTest.java": "package com.root; public class RootTest {}\n",
		// Subproject where src/main has a stem matching CollisionTest, while the actual test class lives in a multi-class src/test Kotlin file.
		"sub/build.gradle":                             "plugins { id 'kotlin' }\n",
		"src/main/java/com/fx/CollisionTest.java":      "package com.fx; public class HelperNotCollision {}\n",
		"sub/src/test/kotlin/com/fx/MultiTestSuite.kt": "package com.fx\nclass FirstSpec\nclass CollisionTest\n",
	})

	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	an, err := ix.analyzeRev(ctx, "")
	if err != nil {
		t.Fatal(err)
	}

	// Only subproject is selected; root Gradle project (package ":") is unselected.
	// Also subproject narrows Classes to FirstSpec (excluding CollisionTest).
	sel := Selection{
		Scope:   TierGraph,
		Changed: []string{"sub/src/main/X.kt"},
		Tests: []SelectedTest{
			{Unit: "gradle::sub", Project: "sub", Runner: "gradle", ClassFilter: true, Classes: []string{"com.fx.FirstSpec"}},
		},
	}
	junit := `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name=":test">
    <testcase classname=":test" name="executionError"><failure/></testcase>
  </testsuite>
  <testsuite name="com.fx.CollisionTest">
    <testcase classname="com.fx.CollisionTest" name="checkCollision"><failure/></testcase>
  </testsuite>
</testsuites>`
	rep := ix.auditSelection(sel, false, 2, an, []AuditResult{mustParseAudit(t, junit, "junit")})
	if rep.Clean || len(rep.Missed) != 2 || len(rep.Unmapped) != 0 {
		t.Fatalf("expected 2 Missed (root :test and sub CollisionTest), got %+v", rep)
	}
	if rep.Missed[0].Unit != "gradle::" {
		t.Errorf("missed[0] = %+v, want unit gradle::", rep.Missed[0])
	}
	if rep.Missed[1].Unit != "gradle::sub" || rep.Missed[1].File != "sub/src/test/kotlin/com/fx/MultiTestSuite.kt" ||
		!strings.Contains(rep.Missed[1].Reason, "com.fx.CollisionTest") {
		t.Errorf("missed[1] = %+v, want gradle::sub mapped to sub/src/test/kotlin/com/fx/MultiTestSuite.kt with ClassFilter reason", rep.Missed[1])
	}
}

// A failure of a test function the Rust layer removed from a narrowed Cargo target is missed (with the narrowing reason); a
// kept one is covered; a name the narrowing does not know is unmapped.
func TestAuditRustNarrowedTarget(t *testing.T) {
	root := initAuditTestRepo(t, map[string]string{
		"Cargo.toml":   "[package]\nname = \"fx\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"src/lib.rs":   "pub fn one() -> i32 { 1 }\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn kept() {}\n    #[test]\n    fn gone() {}\n}\n",
		"tests/api.rs": "#[test]\nfn api_kept() {}\n",
	})
	editRepoFile(t, root, "src/lib.rs", "pub fn one() -> i32 { 2 }\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn kept() {}\n    #[test]\n    fn gone() {}\n}\n")
	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	an, err := ix.analyzeRev(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	sel := Selection{
		Scope:   TierGraph,
		Changed: []string{"src/lib.rs"},
		Tests: []SelectedTest{
			{Unit: ".::lib", Project: ".", Runner: "cargo", ClassFilter: true, Classes: []string{"tests::kept"}},
			{Unit: ".::test:api", Project: ".", Runner: "cargo"},
		},
		Narrowed: []NarrowedTest{{Unit: ".::lib#tests::gone", Reason: "executed no changed function"}},
	}
	for _, tc := range []struct {
		name, junit      string
		missed, unmapped int
		reason           string
	}{
		// nextest: classname is the binary ID, name the full test path.
		{name: "nextest removed", junit: `<testsuite name="fx"><testcase classname="fx" name="tests::gone"><failure/></testcase></testsuite>`, missed: 1, reason: "tests::gone was removed by the dynamic layer: executed no changed function"},
		{name: "nextest kept", junit: `<testsuite name="fx"><testcase classname="fx" name="tests::kept"><failure/></testcase></testsuite>`},
		// libtest JUnit: classname is the module path, name the function.
		{name: "libtest removed", junit: `<testsuite name="test"><testcase classname="tests" name="gone"><failure/></testcase></testsuite>`, missed: 1, reason: "tests::gone"},
		{name: "libtest kept", junit: `<testsuite name="test"><testcase classname="tests" name="kept"><failure/></testcase></testsuite>`},
		{name: "unknown name", junit: `<testsuite name="fx"><testcase classname="fx" name="tests::other::gone"><failure/></testcase></testsuite>`, unmapped: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := ix.auditSelection(sel, false, 1, an, []AuditResult{mustParseAudit(t, tc.junit, "junit")})
			if len(rep.Missed) != tc.missed || len(rep.Unmapped) != tc.unmapped {
				t.Fatalf("report %+v", rep)
			}
			if tc.missed > 0 && (rep.Missed[0].Unit != ".::lib" || !strings.Contains(rep.Missed[0].Reason, tc.reason)) {
				t.Fatalf("missed %+v", rep.Missed[0])
			}
		})
	}
}

func TestAuditZigVirtualUnitsDeclarationsStepsAndKleeneAmbiguity(t *testing.T) {
	root := initAuditTestRepo(t, map[string]string{
		"build.zig": `const std = @import("std");
pub fn build(b: *std.Build) void {
    const t1 = b.addTest(.{ .root_source_file = b.path("src/math_test.zig") });
    const t2 = b.addTest(.{ .root_source_file = b.path("src/core_test.zig") });
    const step_core = b.step("test-core", "Run core tests");
    const run_t2 = b.addRunArtifact(t2);
    step_core.dependOn(&run_t2.step);
    const test_step = b.step("test", "Run unit tests");
    test_step.dependOn(&b.addRunArtifact(t1).step);
}
`,
		"src/math.zig":      `pub fn add(a: i32, b: i32) i32 { return a + b; }`,
		"src/core.zig":      `pub fn mul(a: i32, b: i32) i32 { return a * b; }`,
		"src/shared.zig":    `pub fn id(x: i32) i32 { return x; }`,
		"src/math_test.zig": `const m = @import("./math.zig"); const s = @import("./shared.zig"); test "adds numbers" { _ = m; _ = s; }`,
		"src/core_test.zig": `const c = @import("./core.zig"); const s = @import("./shared.zig"); test "core logic" { _ = c; _ = s; }`,
	})
	editRepoFile(t, root, "src/math.zig", `pub fn add(a: i32, b: i32) i32 { return a + b + 1; }`)

	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	junit := `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="zig">
    <testcase classname="math_test" name="adds numbers" file="src/math_test.zig:1:40"><failure message="covered root"/></testcase>
    <testcase classname="core_test" name="test.core logic"><failure message="missed by decl"/></testcase>
    <testcase classname="test-core" name="step binary crash"><failure message="missed by custom build step"/></testcase>
    <testcase classname="shared" name="helper failure" file="src/shared.zig"><failure message="ambiguous across math_test and core_test"/></testcase>
  </testsuite>
</testsuites>`
	rep, err := ix.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{mustParseAudit(t, junit, "auto")})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Clean || rep.Failed != 4 || len(rep.Missed) != 2 || len(rep.Unmapped) != 1 {
		t.Fatalf("unexpected Zig audit report: %+v", rep)
	}
	if rep.Missed[0].Unit != "zig:.::test:src/core_test.zig" || rep.Missed[0].File != "src/core_test.zig" {
		t.Errorf("missed[0] = %+v", rep.Missed[0])
	}
	if rep.Missed[1].Unit != "zig:.::test:src/core_test.zig" {
		t.Errorf("missed[1] = %+v", rep.Missed[1])
	}
	if !strings.Contains(rep.Unmapped[0].Reason, "ambiguous across units") {
		t.Errorf("unmapped[0] = %+v, want ambiguous across units", rep.Unmapped[0])
	}
}

func TestAuditZigOpaqueWholeProject(t *testing.T) {
	root := initAuditTestRepo(t, map[string]string{
		"pkgs/z1/build.zig": `const std = @import("std");
pub fn build(b: *std.Build) void {
    const dynamic_root = getDynamicRoot();
    const t = b.addTest(.{ .root_source_file = b.path(dynamic_root) });
    b.step("test", "test").dependOn(&b.addRunArtifact(t).step);
}
`,
		"pkgs/z1/src/z1.zig":      `pub fn f() i32 { return 1; }`,
		"pkgs/z1/src/z1_test.zig": `const z = @import("./z1.zig"); test "z1 opaque" { _ = z; }`,
		"pkgs/z2/build.zig": `const std = @import("std");
pub fn build(b: *std.Build) void {
    const t = b.addTest(.{ .root_source_file = b.path("src/z2_test.zig") });
    b.step("test", "test").dependOn(&b.addRunArtifact(t).step);
}
`,
		"pkgs/z2/src/z2.zig":      `pub fn g() i32 { return 2; }`,
		"pkgs/z2/src/z2_test.zig": `const z = @import("./z2.zig"); test "z2 static" { _ = z; }`,
	})
	// 1. Doc-only edit -> Scope=none (0 units selected), proving an unselected opaque Zig failure maps to zig:pkgs/z1::all.
	editRepoFile(t, root, "README.md", "# updated docs\n")

	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	junit := `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="zig">
  <testcase classname="z1_test" name="z1 opaque"><failure/></testcase>
</testsuite>`
	rep, err := ix.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{mustParseAudit(t, junit, "junit")})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Clean || len(rep.Missed) != 1 || len(rep.Unmapped) != 0 {
		t.Fatalf("expected 1 missed opaque Zig failure, got %+v", rep)
	}
	if rep.Missed[0].Unit != "zig:pkgs/z1::all" || rep.Missed[0].File != "pkgs/z1/src/z1_test.zig" {
		t.Errorf("missed[0] = %+v", rep.Missed[0])
	}

	// 2. Code change selects zig:pkgs/z1::all (Whole: true) and zig:pkgs/z2::test:src/z2_test.zig, covering both failures.
	editRepoFile(t, root, "pkgs/z2/src/z2.zig", `pub fn g() i32 { return 3; }`)
	junitBoth := `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="zig">
  <testcase classname="z2_test" name="z2 static"><failure/></testcase>
  <testcase classname="z1_test" name="z1 opaque"><failure/></testcase>
</testsuite>`
	rep, err = ix.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{mustParseAudit(t, junitBoth, "junit")})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Clean || len(rep.Missed) != 0 || len(rep.Unmapped) != 0 {
		t.Fatalf("expected clean report when opaque Zig project is selected, got %+v", rep)
	}
}

func TestAuditElixirUmbrellaModulesAndWholeUnits(t *testing.T) {
	root := initAuditTestRepo(t, map[string]string{
		"mix.exs": `defmodule Umb.MixProject do
  use Mix.Project
  def project, do: [apps_path: "apps"]
end
`,
		"apps/alpha/mix.exs": `defmodule Alpha.MixProject do
  use Mix.Project
  def project, do: [app: :alpha, deps: []]
end
`,
		"apps/alpha/lib/alpha.ex": `defmodule Alpha do
  def calc, do: 1
end
`,
		"apps/alpha/test/alpha_test.exs": `defmodule Alpha.CalcTest do
  use ExUnit.Case
  test "calc", do: assert Alpha.calc() == 1
end
`,
		"apps/alpha/test/dup_test.exs": `defmodule SharedSuiteTest do
  use ExUnit.Case
  test "alpha shared", do: assert Alpha.calc() == 1
end
`,
		"apps/beta/mix.exs": `defmodule Beta.MixProject do
  use Mix.Project
  def project, do: [app: :beta, deps: []]
end
`,
		"apps/beta/lib/beta.ex": `defmodule Beta do
  def bill, do: 2
end
`,
		"apps/beta/test/beta_test.exs": `defmodule Beta.BillTest do
  use ExUnit.Case
  test "bill", do: assert Beta.bill() == 2
end
`,
		"apps/beta/test/dup_test.exs": `defmodule SharedSuiteTest do
  use ExUnit.Case
  test "beta shared", do: assert Beta.bill() == 2
end
`,
		"apps/gamma/mix.exs": `defmodule Gamma.MixProject do
  use Mix.Project
  def project, do: [app: :gamma, test_paths: System.get_env("TP"), deps: []]
end
`,
		"apps/gamma/lib/gamma.ex": `defmodule Gamma do
  def run, do: :ok
end
`,
		"apps/gamma/test/gamma_test.exs": `defmodule Gamma.OpaqueTest do
  use ExUnit.Case
  test "opaque", do: assert Gamma.run() == :ok
end
`,
	})
	editRepoFile(t, root, "apps/alpha/lib/alpha.ex", "defmodule Alpha do\n  def calc, do: 2\nend\n")

	ctx := context.Background()
	ix, err := Open(ctx, root, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// ExUnit junit_formatter report with Elixir.<Module> classnames and no `file=` attributes.
	junit := `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="ExUnit">
    <testcase classname="Elixir.Alpha.CalcTest" name="test calc"><failure message="covered"/></testcase>
    <testcase classname="Elixir.Beta.BillTest" name="test bill"><failure message="missed file unit"/></testcase>
    <testcase classname="Elixir.Gamma.OpaqueTest" name="test opaque"><failure message="missed whole unit"/></testcase>
    <testcase classname="Elixir.SharedSuiteTest" name="test shared"><failure message="ambiguous across alpha and beta"/></testcase>
  </testsuite>
</testsuites>`
	rep, err := ix.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{mustParseAudit(t, junit, "junit")})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Clean || rep.Failed != 4 || len(rep.Missed) != 1 || len(rep.Unmapped) != 1 {
		t.Fatalf("unexpected Elixir audit report: %+v", rep)
	}
	if rep.Missed[0].File != "apps/beta/test/beta_test.exs" || rep.Missed[0].Unit != "apps/beta/test/beta_test.exs" {
		t.Errorf("missed[0] = %+v", rep.Missed[0])
	}
	if !strings.Contains(rep.Unmapped[0].Reason, "ambiguous across units") {
		t.Errorf("unmapped[0] = %+v", rep.Unmapped[0])
	}

	// Doc-only change -> Scope=none (0 units selected), proving Gamma.OpaqueTest maps to <elixir-all-tests:apps/gamma> when unselected.
	editRepoFile(t, root, "apps/alpha/lib/alpha.ex", "defmodule Alpha do\n  def calc, do: 1\nend\n")
	editRepoFile(t, root, "README.md", "# updated docs\n")
	junitGamma := `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="ExUnit">
  <testcase classname="Elixir.Gamma.OpaqueTest" name="test opaque"><failure message="missed whole unit"/></testcase>
</testsuite>`
	rep, err = ix.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{mustParseAudit(t, junitGamma, "junit")})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Clean || len(rep.Missed) != 1 || len(rep.Unmapped) != 0 {
		t.Fatalf("expected 1 missed whole-unit Elixir failure on doc-only change, got %+v", rep)
	}
	if rep.Missed[0].File != "apps/gamma/test/gamma_test.exs" || rep.Missed[0].Unit != "<elixir-all-tests:apps/gamma>" {
		t.Errorf("missed[0] = %+v", rep.Missed[0])
	}
}

func TestAuditPolyglotNodeAndOpaqueZigUnmappedStayFailClosed(t *testing.T) {
	// 1. Subdirectory opaque Zig (`zig:pkgs/z1::all`) + Node at repo root:
	// an unmappable describe-only Node failure (and bare `name="root"` case name) must NEVER be swallowed by `zig:pkgs/z1::all` or `src/root.zig`.
	subRoot := initAuditTestRepo(t, map[string]string{
		"package.json":  `{"name":"poly","devDependencies":{"vitest":"^2.0.0"}}`,
		"src/a.ts":      "export const a = 1;\n",
		"src/a.test.ts": "import { a } from './a';\n",
		"src/b.test.ts": "export const b = 1;\n",
		"pkgs/z1/build.zig": `const std = @import("std");
pub fn build(b: *std.Build) void {
    const path = if (true) "src/root.zig" else "src/alt.zig";
    const tests = b.addTest(.{ .root_source_file = b.path(path) });
    const step = b.step("test", "run");
    step.dependOn(&b.addRunArtifact(tests).step);
}
`,
		"pkgs/z1/src/root.zig": `const std = @import("std");
test "zig check" {
    try std.testing.expect(true);
}
`,
	})
	editRepoFile(t, subRoot, "src/a.ts", "export const a = 2;\n")

	ctx := context.Background()
	ix, err := Open(ctx, subRoot, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	junitUnmapped := `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="Billing Suite">
  <testcase classname="Billing Suite" name="root"><failure message="unmappable describe-only failure"/></testcase>
</testsuite>`
	ar := mustParseAudit(t, junitUnmapped, "junit")
	ar.Source = filepath.Join(subRoot, "junit.xml")
	rep, err := ix.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{ar})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Full || rep.Failed != 1 || len(rep.Unmapped) != 1 || len(rep.Warnings) == 0 {
		t.Fatalf("polyglot unmapped Node failure was swallowed by opaque Zig: %+v", rep)
	}

	// 2. Root-level opaque Zig (`zig:.::all`) + Node at repo root with root `junit.xml`:
	// `resDir == "."` shares `.` with Node, so an unmapped failure must still land in `rep.Unmapped`.
	sameDirRoot := initAuditTestRepo(t, map[string]string{
		"package.json":  `{"name":"poly-root","devDependencies":{"vitest":"^2.0.0"}}`,
		"src/a.ts":      "export const a = 1;\n",
		"src/a.test.ts": "import { a } from './a';\n",
		"build.zig": `const std = @import("std");
pub fn build(b: *std.Build) void {
    const path = if (true) "src/root.zig" else "src/alt.zig";
    const tests = b.addTest(.{ .root_source_file = b.path(path) });
    const step = b.step("test", "run");
    step.dependOn(&b.addRunArtifact(tests).step);
}
`,
		"src/root.zig": `const std = @import("std");
test "root zig" {
    try std.testing.expect(true);
}
`,
	})
	editRepoFile(t, sameDirRoot, "src/a.ts", "export const a = 2;\n")
	ix2, err := Open(ctx, sameDirRoot, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix2.Close()

	ar2 := mustParseAudit(t, junitUnmapped, "junit")
	ar2.Source = filepath.Join(sameDirRoot, "junit.xml")
	rep2, err := ix2.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{ar2})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Full || rep2.Failed != 1 || len(rep2.Unmapped) != 1 || len(rep2.Warnings) == 0 {
		t.Fatalf("root-level polyglot unmapped failure was swallowed by zig:.::all: %+v", rep2)
	}
}

func TestAuditZigCrossDirTestRootAndElixirCustomPatternWhole(t *testing.T) {
	// 1. Zig `addTest` pointing outside `pkgs/app` (`../shared/shared_test.zig`) importing a test-less sibling file.
	zigRoot := initAuditTestRepo(t, map[string]string{
		"pkgs/app/build.zig": `const std = @import("std");
pub fn build(b: *std.Build) void {
    const tests = b.addTest(.{ .root_source_file = b.path("../shared/shared_test.zig") });
    const step = b.step("test", "run");
    step.dependOn(&b.addRunArtifact(tests).step);
}
`,
		"pkgs/shared/helper.zig": `const std = @import("std");
pub fn val() usize { return 7; }
test "helper check" {
    try std.testing.expectEqual(@as(usize, 7), val());
}
`,
		"pkgs/shared/shared_test.zig": `const std = @import("std");
const h = @import("helper.zig");
test "shared root check" {
    try std.testing.expectEqual(@as(usize, 7), h.val());
}
`,
	})
	editRepoFile(t, zigRoot, "README.md", "# doc only\n")

	ctx := context.Background()
	ixZig, err := Open(ctx, zigRoot, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ixZig.Close()

	junitZig := `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="zig">
  <testcase classname="helper.test" name="test.helper check"><failure message="boom"/></testcase>
</testsuite>`
	repZig, err := ixZig.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{mustParseAudit(t, junitZig, "junit")})
	if err != nil {
		t.Fatal(err)
	}
	if repZig.Clean || len(repZig.Missed) != 1 || repZig.Missed[0].Unit != "zig:pkgs/app::test:../shared/shared_test.zig" {
		t.Fatalf("cross-dir Zig addTest attribution failed: %+v", repZig)
	}

	// 2. Elixir opaque project with dynamic `test_pattern` and non-`_test.exs` `*_spec.exs` files (RoleSource).
	exRoot := initAuditTestRepo(t, map[string]string{
		"mix.exs": `defmodule CustomPat.MixProject do
  use Mix.Project
  def project, do: [app: :custom_pat, test_pattern: System.get_env("TP"), deps: []]
end
`,
		"lib/custom_pat.ex": `defmodule CustomPat do
  def ok?, do: true
end
`,
		"test/custom_pat_spec.exs": `defmodule CustomPat.MainSpec do
  use ExUnit.Case
  test "spec runs", do: assert CustomPat.ok?()
end
`,
	})
	editRepoFile(t, exRoot, "README.md", "# doc only\n")

	ixEx, err := Open(ctx, exRoot, Options{MemoryOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ixEx.Close()

	junitEx := `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="ExUnit">
  <testcase classname="Elixir.CustomPat.MainSpec" name="test spec runs"><failure message="spec failed"/></testcase>
</testsuite>`
	repEx, err := ixEx.Audit(ctx, Change{Base: "HEAD", Worktree: true}, []AuditResult{mustParseAudit(t, junitEx, "junit")})
	if err != nil {
		t.Fatal(err)
	}
	if repEx.Clean || len(repEx.Missed) != 1 || repEx.Missed[0].Unit != "<elixir-all-tests:.>" || repEx.Missed[0].File != "test/custom_pat_spec.exs" {
		t.Fatalf("custom test_pattern Elixir opaque attribution failed: %+v", repEx)
	}
}
