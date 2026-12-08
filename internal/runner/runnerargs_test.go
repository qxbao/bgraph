package runner

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/model"
)

func TestRunnerArgsAndEnvPlacementAcrossEcosystems(t *testing.T) {
	t.Run("node_runners", func(t *testing.T) {
		s := model.Selection{
			Scope: model.TierGraph,
			Tests: []model.SelectedTest{
				{
					Unit: "src/a.test.ts", Project: ".", Runner: "vitest",
					Files:      []string{"src/a.test.ts"},
					RunnerArgs: []string{"--pool=forks"},
					RunnerEnv:  []string{"NODE_ENV=test"},
				},
				{
					Unit: "pkg/src/b.test.js", Project: "pkg", Runner: "jest",
					Files:      []string{"pkg/src/b.test.js"},
					RunnerArgs: []string{"--selectProjects", "unit"},
					RunnerEnv:  []string{"CI=1"},
				},
				{
					// node --test requires Node options BEFORE file operands (nodedyn.Args).
					Unit: "test/c.test.mjs", Project: ".", Runner: "node-test",
					Files:      []string{"test/c.test.mjs"},
					RunnerArgs: []string{"--conditions=dev"},
					RunnerEnv:  []string{"TZ=UTC"},
				},
			},
		}
		p, err := Commands(s, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Commands) != 3 {
			t.Fatalf("got %d commands: %+v", len(p.Commands), p.Commands)
		}
		// Sorted by (project, runner): "."/node-test, "."/vitest, "pkg"/jest.
		if want := []string{"node", "--test", "--conditions=dev", "test/c.test.mjs"}; !reflect.DeepEqual(p.Commands[0].Argv, want) ||
			!reflect.DeepEqual(p.Commands[0].Env, []string{"TZ=UTC"}) {
			t.Errorf("node-test: %+v", p.Commands[0])
		}
		if want := []string{"npx", "vitest", "run", "src/a.test.ts", "--pool=forks"}; !reflect.DeepEqual(p.Commands[1].Argv, want) ||
			!reflect.DeepEqual(p.Commands[1].Env, []string{"NODE_ENV=test"}) {
			t.Errorf("vitest: %+v", p.Commands[1])
		}
		if want := []string{"npx", "jest", "--runTestsByPath", "src/b.test.js", "--selectProjects", "unit"}; !reflect.DeepEqual(p.Commands[2].Argv, want) ||
			!reflect.DeepEqual(p.Commands[2].Env, []string{"CI=1"}) {
			t.Errorf("jest: %+v", p.Commands[2])
		}

		// Opt-out via NoRunnerArgs omits both RunnerArgs and RunnerEnv.
		raw, err := Commands(s, Options{NoRunnerArgs: true})
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"node", "--test", "test/c.test.mjs"}; !reflect.DeepEqual(raw.Commands[0].Argv, want) || len(raw.Commands[0].Env) != 0 {
			t.Errorf("NoRunnerArgs node-test: %+v", raw.Commands[0])
		}
		if want := []string{"npx", "vitest", "run", "src/a.test.ts"}; !reflect.DeepEqual(raw.Commands[1].Argv, want) || len(raw.Commands[1].Env) != 0 {
			t.Errorf("NoRunnerArgs vitest: %+v", raw.Commands[1])
		}
	})

	t.Run("playwright_list_and_regex", func(t *testing.T) {
		dir := t.TempDir()
		s := model.Selection{
			Scope: model.TierGraph,
			Tests: []model.SelectedTest{{
				Unit: "web/e2e/a.spec.ts", Project: "web", Runner: "playwright",
				Files:      []string{"web/e2e/a.spec.ts", "web/e2e/b.spec.ts"},
				RunnerArgs: []string{"--project=chromium"},
				RunnerEnv:  []string{"PW_TEST_HTML_REPORT_OPEN=never"},
			}},
		}
		p, err := Commands(s, Options{ListDir: dir, MaxArgChars: 15})
		if err != nil || len(p.Commands) != 1 {
			t.Fatalf("playwright list: %+v, %v", p, err)
		}
		c := p.Commands[0]
		if c.ListFile == "" || c.Argv[len(c.Argv)-1] != "--project=chromium" || !reflect.DeepEqual(c.Env, []string{"PW_TEST_HTML_REPORT_OPEN=never"}) {
			t.Errorf("playwright list command: %+v", c)
		}
	})

	t.Run("python_pytest_and_django", func(t *testing.T) {
		dir := t.TempDir()
		s := model.Selection{
			Scope: model.TierGraph,
			Tests: []model.SelectedTest{
				{
					Unit: "services/api/tests/test_a.py", Project: "services/api", Runner: "pytest",
					Files:      []string{"services/api/tests/test_a.py"},
					RunnerArgs: []string{"-m", "not slow"},
					RunnerEnv:  []string{"APP_ENV=test"},
				},
				{
					Unit: "dj/app/tests/test_views.py", Project: "dj", Runner: "django", Config: "dj/manage.py",
					Files:      []string{"dj/app/tests/test_views.py"},
					RunnerArgs: []string{"--keepdb"},
					RunnerEnv:  []string{"DJANGO_SETTINGS_MODULE=dj.settings"},
				},
			},
		}
		p, err := Commands(s, Options{})
		if err != nil || len(p.Commands) != 2 {
			t.Fatalf("python: %+v, %v", p, err)
		}
		if want := []string{"python", "manage.py", "test", "app.tests.test_views", "--keepdb"}; !reflect.DeepEqual(p.Commands[0].Argv, want) ||
			!reflect.DeepEqual(p.Commands[0].Env, []string{"DJANGO_SETTINGS_MODULE=dj.settings"}) {
			t.Errorf("django: %+v", p.Commands[0])
		}
		if want := []string{"python", "-m", "pytest", "--rootdir", ".", "tests/test_a.py", "-m", "not slow"}; !reflect.DeepEqual(p.Commands[1].Argv, want) ||
			!reflect.DeepEqual(p.Commands[1].Env, []string{"APP_ENV=test"}) {
			t.Errorf("pytest: %+v", p.Commands[1])
		}
		// Pytest @argfile places RunnerArgs after @<file> (matching pydyn.Argv).
		pList, err := Commands(model.Selection{Scope: model.TierGraph, Tests: s.Tests[:1]}, Options{ListDir: dir, MaxArgChars: 20})
		if err != nil || len(pList.Commands) != 1 || pList.Commands[0].ListFile == "" {
			t.Fatalf("pytest argfile: %+v, %v", pList, err)
		}
		got := pList.Commands[0].Argv
		if !reflect.DeepEqual(got[len(got)-2:], []string{"-m", "not slow"}) || !strings.HasPrefix(got[len(got)-3], "@") {
			t.Errorf("pytest argfile argv: %v", got)
		}
	})

	t.Run("go_packages_filtered_and_test_args", func(t *testing.T) {
		s := model.Selection{
			Scope: model.TierGraph,
			Tests: []model.SelectedTest{
				{
					Unit: "go:a", Project: ".", Runner: "go",
					RunnerArgs: []string{"-tags=dev", "-args", "-custom=1"},
					RunnerEnv:  []string{"CGO_ENABLED=0"},
				},
				{
					Unit: "go:shop", Project: ".", Runner: "go",
					ClassFilter: true, Classes: []string{"TestTotal"},
					RunnerArgs: []string{"-tags=dev", "-args", "-custom=1"},
					RunnerEnv:  []string{"CGO_ENABLED=0"},
				},
			},
		}
		p, err := Commands(s, Options{})
		if err != nil || len(p.Commands) != 2 {
			t.Fatalf("go: %+v, %v", p, err)
		}
		if want := []string{"go", "test", "-tags=dev", "./a", "-args", "-custom=1"}; !reflect.DeepEqual(p.Commands[0].Argv, want) ||
			!reflect.DeepEqual(p.Commands[0].Env, []string{"CGO_ENABLED=0"}) {
			t.Errorf("go pkg: %+v", p.Commands[0])
		}
		if want := []string{"go", "test", "-tags=dev", "-run", "^(TestTotal)$", "./shop", "-args", "-custom=1"}; !reflect.DeepEqual(p.Commands[1].Argv, want) ||
			!reflect.DeepEqual(p.Commands[1].Env, []string{"CGO_ENABLED=0"}) {
			t.Errorf("go filtered: %+v", p.Commands[1])
		}
	})

	t.Run("ruby_minitest_before_e_and_rspec_after", func(t *testing.T) {
		s := model.Selection{
			Scope: model.TierGraph,
			Tests: []model.SelectedTest{
				{
					Unit: "test/a_test.rb", Project: ".", Runner: "minitest", Config: "Gemfile|lib,test",
					Files:      []string{"test/a_test.rb"},
					RunnerArgs: []string{"-W0"},
					RunnerEnv:  []string{"RAILS_ENV=test"},
				},
				{
					Unit: "spec/a_spec.rb", Project: ".", Runner: "rspec", Config: "Gemfile|",
					Files:      []string{"spec/a_spec.rb"},
					RunnerArgs: []string{"--tag", "~slow"},
				},
			},
		}
		p, err := Commands(s, Options{})
		if err != nil || len(p.Commands) != 2 {
			t.Fatalf("ruby: %+v, %v", p, err)
		}
		// minitest places -W0 BEFORE -e so minitestLoader does not require "-W0" as a file!
		if want := []string{"bundle", "exec", "ruby", "-Ilib", "-Itest", "-W0", "-e", minitestLoader, "test/a_test.rb"}; !reflect.DeepEqual(p.Commands[0].Argv, want) ||
			!reflect.DeepEqual(p.Commands[0].Env, []string{"RAILS_ENV=test"}) {
			t.Errorf("minitest: %+v", p.Commands[0])
		}
		if want := []string{"bundle", "exec", "rspec", "spec/a_spec.rb", "--tag", "~slow"}; !reflect.DeepEqual(p.Commands[1].Argv, want) {
			t.Errorf("rspec: %+v", p.Commands[1])
		}
	})

	t.Run("php_after_configuration_before_operands", func(t *testing.T) {
		oldGOOS := jvmGOOS
		jvmGOOS = "linux"
		defer func() { jvmGOOS = oldGOOS }()

		s := model.Selection{
			Scope: model.TierGraph,
			Tests: []model.SelectedTest{{
				Unit: ".::php", Project: ".", Runner: "phpunit", Config: "phpunit.xml", BinDir: "vendor/bin",
				ClassFilter: true, Classes: []string{"tests/FooTest.php"},
				RunnerArgs: []string{"--group", "fast"},
				RunnerEnv:  []string{"APP_ENV=testing"},
			}},
		}
		p, err := Commands(s, Options{})
		if err != nil || len(p.Commands) != 1 {
			t.Fatalf("php: %+v, %v", p, err)
		}
		if want := []string{"vendor/bin/phpunit", "--configuration", "phpunit.xml", "--group", "fast", "tests/FooTest.php"}; !reflect.DeepEqual(p.Commands[0].Argv, want) ||
			!reflect.DeepEqual(p.Commands[0].Env, []string{"APP_ENV=testing"}) {
			t.Errorf("phpunit: %+v", p.Commands[0])
		}
	})

	t.Run("maven_gradle_dotnet_cargo_swift_cpp_dart", func(t *testing.T) {
		oldGOOS := jvmGOOS
		jvmGOOS = "linux"
		defer func() { jvmGOOS = oldGOOS }()

		// Maven reactor with two subprojects having DIFFERENT <runner>@<project> overrides, plus MAVEN_ARGS merge.
		mvnSel := model.Selection{
			Scope: model.TierGraph,
			Tests: []model.SelectedTest{
				{
					Unit: "maven:services/auth", Project: "services/auth", Runner: "maven", Config: "pom.xml|mvnw",
					ClassFilter: true, Classes: []string{"com.fx.AuthTest"},
					RunnerArgs: []string{"-Pauth-it"},
					RunnerEnv:  []string{"MAVEN_ARGS=-B", "AUTH_DB=pg"},
				},
				{
					Unit: "maven:services/bill", Project: "services/bill", Runner: "maven", Config: "pom.xml|mvnw",
					RunnerArgs: []string{"-Dcommon=1"},
				},
			},
		}
		mp, err := Commands(mvnSel, Options{})
		if err != nil || len(mp.Commands) != 4 {
			t.Fatalf("maven split by setup: got %d cmds: %+v (%v)", len(mp.Commands), mp.Commands, err)
		}
		// Find the ClassFilter verify step for services/auth and verify MAVEN_ARGS merged "-B" with "-Dtest=...".
		foundMerged := false
		for _, c := range mp.Commands {
			for _, e := range c.Env {
				if e == "MAVEN_ARGS=-B -Dtest=com.fx.AuthTest,com.fx.AuthTest$*" {
					foundMerged = true
				}
			}
		}
		if !foundMerged {
			t.Errorf("expected merged MAVEN_ARGS on filtered Maven step, got %+v", mp.Commands)
		}

		// .NET, Cargo, Swift, Meson, Dart.
		mixSel := model.Selection{
			Scope: model.TierGraph,
			Tests: []model.SelectedTest{
				{
					Unit: "dotnet:App.Tests/App.Tests.csproj", Project: "App.Tests", Package: "App.Tests/App.Tests.csproj", Runner: "dotnet",
					ClassFilter: true, Classes: []string{"App.Tests.UnitTests"},
					RunnerArgs: []string{"-c", "Release"},
					RunnerEnv:  []string{"DOTNET_CLI_TELEMETRY_OPTOUT=1"},
				},
				{
					Unit: ".::lib", Project: ".", Package: "mycrate", Runner: "cargo",
					RunnerArgs: []string{"--features", "simd", "--", "--nocapture"},
					RunnerEnv:  []string{"RUST_BACKTRACE=1"},
				},
				{
					Unit: "swift:.::test:AlphaTests", Project: ".", Runner: "swift", TestModules: []string{"AlphaTests", "BetaTests"},
					RunnerArgs: []string{"--parallel"},
				},
				{
					Unit: "cpp:meson:native::test:one", Project: "native", Runner: "meson",
					RunnerArgs: []string{"--suite", "unit", "--", "--verbose"},
				},
				{
					Unit: "dart/test/a_test.dart", Project: "dart", Runner: "dart", Files: []string{"dart/test/a_test.dart"},
					RunnerArgs: []string{"-t", "fast", "--reporter", "expanded"},
				},
			},
		}
		xp, err := Commands(mixSel, Options{})
		if err != nil || len(xp.Commands) != 5 {
			t.Fatalf("mixed native/compiled runners: %+v, %v", xp, err)
		}
		if want := []string{"cargo", "test", "-p", "mycrate", "--lib", "--features", "simd", "--", "--nocapture"}; !reflect.DeepEqual(xp.Commands[0].Argv, want) {
			t.Errorf("cargo: %+v", xp.Commands[0])
		}
		if want := []string{"dotnet", "test", "App.Tests/App.Tests.csproj", "--filter", "FullyQualifiedName~App.Tests.UnitTests", "-c", "Release"}; !reflect.DeepEqual(xp.Commands[1].Argv, want) {
			t.Errorf("dotnet: %+v", xp.Commands[1])
		}
		if want := []string{"swift", "test", "--skip", `^(?:BetaTests)\.`, "--parallel"}; !reflect.DeepEqual(xp.Commands[2].Argv, want) {
			t.Errorf("swift: %+v", xp.Commands[2])
		}
		if want := []string{"meson", "test", "-C", "build", "--print-errorlogs", "--suite", "unit", "--test-args=--verbose", "one"}; !reflect.DeepEqual(xp.Commands[3].Argv, want) {
			t.Errorf("meson: %+v", xp.Commands[3])
		}
		if want := []string{"dart", "test", "-t", "fast", "--reporter", "expanded", "test/a_test.dart"}; !reflect.DeepEqual(xp.Commands[4].Argv, want) {
			t.Errorf("dart: %+v", xp.Commands[4])
		}
	})

	t.Run("review_edge_cases", func(t *testing.T) {
		// 1. dotnet ClassFilter 0-class build step strips test-only switches and `--` RunSettings while keeping MSBuild flags.
		dnSel := model.Selection{
			Scope: model.TierGraph,
			Tests: []model.SelectedTest{{
				Unit: "dotnet:App.Tests/App.Tests.csproj", Project: "App.Tests", Package: "App.Tests/App.Tests.csproj", Runner: "dotnet",
				ClassFilter: true, Classes: nil,
				RunnerArgs: []string{
					"-c", "Release", "-r", "linux-x64", "-p:TreatWarningsAsErrors=true", "--no-restore",
					"--logger", "trx", "-l:console;verbosity=detailed", "--results-directory", "TestResults",
					"--no-build", "--blame-hang", "--blame-hang-timeout", "5m", "--filter=Category=Fast",
					"--collect:XPlat Code Coverage", "-s", "test.runsettings", "-d", "diag.log",
					"--test-adapter-path", "adapters", "-a", "x64", "-e", "FOO=1", "-t", "--report-trx", "--", "RunConfiguration.MaxCpuCount=1",
				},
				RunnerEnv: []string{"DOTNET_NOLOGO=1"},
			}},
		}
		dp, err := Commands(dnSel, Options{})
		if err != nil || len(dp.Commands) != 1 {
			t.Fatalf("dotnet 0-class build: %+v, %v", dp, err)
		}
		wantDotnetBuild := []string{"dotnet", "build", "App.Tests/App.Tests.csproj", "-c", "Release", "-r", "linux-x64", "-p:TreatWarningsAsErrors=true", "--no-restore", "-a", "x64"}
		if !reflect.DeepEqual(dp.Commands[0].Argv, wantDotnetBuild) || !reflect.DeepEqual(dp.Commands[0].Env, []string{"DOTNET_NOLOGO=1"}) {
			t.Errorf("dotnet 0-class build got %+v, want argv %v", dp.Commands[0], wantDotnetBuild)
		}

		// 2. Whole-project minitest fallback (`rake test`) moves RUBYOPT-compatible Ruby flags to RUBYOPT and notes omitted flags.
		mtSel := model.Selection{
			Scope: model.TierGraph,
			Tests: []model.SelectedTest{{
				Unit: "app/test/foo_test.rb", Project: "app", Runner: "minitest", Config: "Gemfile|lib,test",
				Whole:      true,
				RunnerArgs: []string{"-W0", "-I", "extra/lib", "-v", "--enable", "frozen-string-literal", "-p", "-Imy lib"},
				RunnerEnv:  []string{"RUBYOPT=-rsetup"},
			}},
		}
		mp, err := Commands(mtSel, Options{})
		if err != nil || len(mp.Commands) != 1 {
			t.Fatalf("minitest whole: %+v, %v", mp, err)
		}
		if want := []string{"bundle", "exec", "rake", "test"}; !reflect.DeepEqual(mp.Commands[0].Argv, want) {
			t.Errorf("minitest whole argv = %v, want %v", mp.Commands[0].Argv, want)
		}
		wantRubyOpt := []string{"RUBYOPT=-rsetup -W0 -Iextra/lib --verbose --enable=frozen-string-literal"}
		if !reflect.DeepEqual(mp.Commands[0].Env, wantRubyOpt) {
			t.Errorf("minitest whole env = %v, want %v", mp.Commands[0].Env, wantRubyOpt)
		}
		foundNote := false
		for _, n := range mp.Notes {
			if strings.Contains(n, "app/minitest: runner_args [-p -Imy lib] cannot be represented in RUBYOPT") {
				foundNote = true
			}
		}
		if !foundNote {
			t.Errorf("expected note for omitted minitest RUBYOPT args, got %v", mp.Notes)
		}

		// 3. C/C++ units in the same project with distinct setup groups share one build directory without colliding and emit one cmake --build.
		cppSel := model.Selection{
			Scope: model.TierGraph,
			Tests: []model.SelectedTest{
				{Unit: "cpp:cmake:native::test:fast", Project: "native", Runner: "ctest", RunnerArgs: []string{"-j8"}},
				{Unit: "cpp:cmake:native::test:serial", Project: "native", Runner: "ctest", RunnerArgs: []string{"-j1"}, RunnerEnv: []string{"OMP_NUM_THREADS=1"}},
			},
		}
		cp, err := Commands(cppSel, Options{})
		if err != nil || len(cp.Commands) != 3 {
			t.Fatalf("cpp distinct setup groups: got %d cmds: %+v (%v)", len(cp.Commands), cp.Commands, err)
		}
		if want := []string{"cmake", "--build", "build"}; !reflect.DeepEqual(cp.Commands[0].Argv, want) {
			t.Errorf("cpp build step: %+v", cp.Commands[0])
		}
		if want := []string{"ctest", "--test-dir", "build", "--output-on-failure", "--no-tests=error", "-j1", "-R", "^(serial)$"}; !reflect.DeepEqual(cp.Commands[1].Argv, want) ||
			!reflect.DeepEqual(cp.Commands[1].Env, []string{"OMP_NUM_THREADS=1"}) {
			t.Errorf("cpp serial ctest step: %+v", cp.Commands[1])
		}
		if want := []string{"ctest", "--test-dir", "build", "--output-on-failure", "--no-tests=error", "-j8", "-R", "^(fast)$"}; !reflect.DeepEqual(cp.Commands[2].Argv, want) {
			t.Errorf("cpp fast ctest step: %+v", cp.Commands[2])
		}
	})

	t.Run("zig_elixir_sbt_mill_and_cargo_classfilter", func(t *testing.T) {
		sel := model.Selection{
			Scope: model.TierGraph,
			Tests: []model.SelectedTest{
				{
					Unit: "zig:pkg::build:test", Project: "pkg", Runner: "zig-build", Package: "test",
					RunnerArgs: []string{"-Doptimize=ReleaseSafe"}, RunnerEnv: []string{"ZIG_GLOBAL_CACHE_DIR=/tmp/zc"},
				},
				{
					Unit: "zig:pkg::test:src/math.zig", Project: "pkg", Runner: "zig-test", Package: "src/math.zig",
					RunnerArgs: []string{"-OReleaseSafe", "--", "--summary", "all"}, RunnerEnv: []string{"ZIG_ENV=1"},
				},
				{
					Unit: "apps/core/test/math_test.exs", Project: "apps/core", Runner: "mix",
					Files:      []string{"apps/core/test/math_test.exs"},
					RunnerArgs: []string{"--trace"}, RunnerEnv: []string{"MIX_ENV=test"},
				},
				{
					Unit: "jvm:sbt:.:core", Project: "core", Runner: "sbt", Package: "core", Config: "build.sbt",
					RunnerArgs: []string{"--batch"}, RunnerEnv: []string{"SBT_OPTS=-Xmx2g"},
				},
				{
					Unit: "jvm:mill:.:api", Project: "api", Runner: "mill", Package: "api", Config: "build.mill",
					RunnerArgs: []string{"--no-server"}, RunnerEnv: []string{"MILL_OPTS=-Xmx1g"},
				},
				{
					Unit: "crates/a::lib", Project: "crates/a", Runner: "cargo", Package: "a",
					ClassFilter: true, Classes: []string{"math::tests::add"},
					RunnerArgs: []string{"--features", "fast", "--", "--nocapture"}, RunnerEnv: []string{"RUST_LOG=info"},
				},
				{
					Unit: "crates/b::lib", Project: "crates/b", Runner: "cargo", Package: "b",
					ClassFilter: true, Classes: nil,
					RunnerArgs: []string{"--all-features", "--", "--nocapture"}, RunnerEnv: []string{"RUST_BACKTRACE=1"},
				},
			},
		}
		p, err := Commands(sel, Options{})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]Command{}
		for _, c := range p.Commands {
			got[c.Runner+"@"+c.Project] = c
		}
		if c := got["zig-build@pkg"]; !reflect.DeepEqual(c.Argv, []string{"zig", "build", "test", "-Doptimize=ReleaseSafe"}) ||
			!reflect.DeepEqual(c.Env, []string{"ZIG_GLOBAL_CACHE_DIR=/tmp/zc"}) {
			t.Errorf("zig-build: %+v", c)
		}
		if c := got["zig-test@pkg"]; !reflect.DeepEqual(c.Argv, []string{"zig", "test", "src/math.zig", "-OReleaseSafe", "--", "--summary", "all"}) ||
			!reflect.DeepEqual(c.Env, []string{"ZIG_ENV=1"}) {
			t.Errorf("zig-test: %+v", c)
		}
		if c := got["mix@apps/core"]; !reflect.DeepEqual(c.Argv, []string{"mix", "test", "--trace", "test/math_test.exs"}) ||
			!reflect.DeepEqual(c.Env, []string{"MIX_ENV=test"}) {
			t.Errorf("mix: %+v", c)
		}
		if c := got["sbt@."]; !reflect.DeepEqual(c.Argv, []string{"sbt", "--batch", "core/test"}) ||
			!reflect.DeepEqual(c.Env, []string{"SBT_OPTS=-Xmx2g"}) {
			t.Errorf("sbt: %+v", c)
		}
		if c := got["mill@."]; !reflect.DeepEqual(c.Argv, []string{"mill", "--no-server", "api.test"}) ||
			!reflect.DeepEqual(c.Env, []string{"MILL_OPTS=-Xmx1g"}) {
			t.Errorf("mill: %+v", c)
		}
		if c := got["cargo@crates/a"]; !reflect.DeepEqual(c.Argv, []string{"cargo", "test", "-p", "a", "--lib", "--features", "fast", "--", "--exact", "math::tests::add", "--nocapture"}) ||
			!reflect.DeepEqual(c.Env, []string{"RUST_LOG=info"}) {
			t.Errorf("cargo filtered: %+v", c)
		}
		if c := got["cargo@crates/b"]; !reflect.DeepEqual(c.Argv, []string{"cargo", "test", "-p", "b", "--lib", "--no-run", "--all-features"}) ||
			!reflect.DeepEqual(c.Env, []string{"RUST_BACKTRACE=1"}) {
			t.Errorf("cargo no-run: %+v", c)
		}
		raw, err := Commands(sel, Options{NoRunnerArgs: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range raw.Commands {
			if len(c.Env) != 0 {
				t.Errorf("NoRunnerArgs kept env on %+v", c)
			}
		}
	})
}

// TestRunnerArgsReviewFixes pins the runner_args handling fixed after review: go test terminators, the dotnet build-only
// allowlist (MTP switches, -a = --arch), a user --filter combined with the class filter, a user -Dtest with the Maven class
// layer, cargo target selectors on the --doc command, meson --test-args, and dart arguments before the test paths.
func TestRunnerArgsReviewFixes(t *testing.T) {
	run := func(t *testing.T, tests ...model.SelectedTest) Plan {
		t.Helper()
		p, err := Commands(model.Selection{Scope: model.TierGraph, Tests: tests}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("go terminators", func(t *testing.T) {
		for _, sep := range []string{"-args", "--args", "--"} {
			p := run(t,
				model.SelectedTest{Unit: "go:a", Project: ".", Runner: "go", RunnerArgs: []string{"-count=1", sep, "-update"}},
				model.SelectedTest{Unit: "go:b", Project: ".", Runner: "go", RunnerArgs: []string{"-count=1", sep, "-update"}},
				model.SelectedTest{Unit: "go:c", Project: ".", Runner: "go", ClassFilter: true, Classes: []string{"TestC"}, RunnerArgs: []string{"-count=1", sep, "-update"}},
			)
			if want := []string{"go", "test", "-count=1", "./a", "./b", sep, "-update"}; !reflect.DeepEqual(p.Commands[0].Argv, want) {
				t.Errorf("%s: packages after the terminator: %v", sep, p.Commands[0].Argv)
			}
			if want := []string{"go", "test", "-count=1", "-run", "^(TestC)$", "./c", sep, "-update"}; !reflect.DeepEqual(p.Commands[1].Argv, want) {
				t.Errorf("%s: filtered package after the terminator: %v", sep, p.Commands[1].Argv)
			}
		}
	})

	t.Run("dotnet build-only MTP switches", func(t *testing.T) {
		p := run(t, model.SelectedTest{
			Unit: "dotnet:P/P.csproj", Project: "P", Package: "P/P.csproj", Runner: "dotnet", Config: "global.json",
			ClassFilter: true,
			RunnerArgs: []string{"--coverage", "--crashdump", "--hangdump", "--hangdump-timeout", "5m", "--timeout", "10m",
				"--retry-failed-tests", "3", "--output", "Detailed", "-c", "Release", "--arch", "x64", "-bl", "/p:CI=true"},
		})
		want := []string{"dotnet", "build", "P/P.csproj", "-c", "Release", "--arch", "x64", "-bl", "/p:CI=true"}
		if !reflect.DeepEqual(p.Commands[0].Argv, want) || !strings.Contains(p.Commands[0].Note, "left out") {
			t.Errorf("dotnet MTP build-only: %+v, want %v", p.Commands[0], want)
		}
	})

	t.Run("dotnet user filter", func(t *testing.T) {
		p := run(t, model.SelectedTest{
			Unit: "dotnet:P/P.csproj", Project: "P", Package: "P/P.csproj", Runner: "dotnet",
			ClassFilter: true, Classes: []string{"N.A", "N.B"},
			RunnerArgs: []string{"--filter", "Category!=Slow", "-c", "Release"},
		})
		want := []string{"dotnet", "test", "P/P.csproj", "--filter", "(Category!=Slow)&(FullyQualifiedName~N.A|FullyQualifiedName~N.B)", "-c", "Release"}
		if !reflect.DeepEqual(p.Commands[0].Argv, want) {
			t.Errorf("dotnet filters: %v, want %v", p.Commands[0].Argv, want)
		}
		long := make([]string, 0, 400)
		for i := range 400 {
			long = append(long, fmt.Sprintf("N.Class%03d", i))
		}
		p = run(t, model.SelectedTest{
			Unit: "dotnet:P/P.csproj", Project: "P", Package: "P/P.csproj", Runner: "dotnet",
			ClassFilter: true, Classes: long, RunnerArgs: []string{"-c", "Release"},
		})
		if !slices.ContainsFunc(p.Notes, func(n string) bool { return strings.Contains(n, "and its runner_args are longer") }) {
			t.Errorf("dotnet long filter note: %v", p.Notes)
		}
	})

	t.Run("maven user -Dtest", func(t *testing.T) {
		p := run(t, model.SelectedTest{
			Unit: "jvm:m", Project: "m", Runner: "maven", ClassFilter: true, Classes: []string{"p.ATest"},
			RunnerArgs: []string{"-Dtest=Smoke*"},
		})
		for _, c := range p.Commands {
			for _, kv := range c.Env {
				if strings.HasPrefix(kv, "MAVEN_ARGS=") && strings.Contains(kv, "-Dtest=") {
					t.Errorf("class list added next to the user's -Dtest: %+v", c)
				}
			}
		}
		if last := p.Commands[len(p.Commands)-1]; !reflect.DeepEqual(last.Argv, []string{"mvn", "-Dtest=Smoke*", "-pl", "m", "verify"}) {
			t.Errorf("maven step 2: %v", last.Argv)
		}
		if !slices.ContainsFunc(p.Notes, func(n string) bool { return strings.Contains(n, "already set -Dtest") }) {
			t.Errorf("maven note missing: %v", p.Notes)
		}
	})

	t.Run("cargo doc command", func(t *testing.T) {
		p := run(t,
			model.SelectedTest{Unit: ".::lib", Project: ".", Package: "c", Runner: "cargo", RunnerArgs: []string{"--all-targets", "--bin", "tool", "--features", "x", "--", "--nocapture"}},
			model.SelectedTest{Unit: ".::doc", Project: ".", Package: "c", Runner: "cargo", RunnerArgs: []string{"--all-targets", "--bin", "tool", "--features", "x", "--", "--nocapture"}},
		)
		var doc []string
		for _, c := range p.Commands {
			if slices.Contains(c.Argv, "--doc") {
				doc = c.Argv
			}
		}
		if want := []string{"cargo", "test", "-p", "c", "--doc", "--features", "x", "--", "--nocapture"}; !reflect.DeepEqual(doc, want) {
			t.Errorf("cargo --doc: %v, want %v (all: %+v)", doc, want, p.Commands)
		}
	})

	t.Run("meson test args quoting", func(t *testing.T) {
		p := run(t, model.SelectedTest{Unit: "cpp:meson:.::test:one", Project: ".", Runner: "meson", RunnerArgs: []string{"--", "--gtest_filter=A.*", "it's"}})
		want := []string{"meson", "test", "-C", "build", "--print-errorlogs", `--test-args='--gtest_filter=A.*' 'it'"'"'s'`, "one"}
		if !reflect.DeepEqual(p.Commands[0].Argv, want) {
			t.Errorf("meson: %v, want %v", p.Commands[0].Argv, want)
		}
	})
}

// TestGradleUserTestsOption: a user --tests is a Test task option, so it follows every test task (never the testClasses
// task of a project the class layer emptied) instead of preceding the task list, where Gradle rejects it. The class layer's
// init script stays: Gradle ANDs command-line --tests with build-script includes, so both narrowings apply.
func TestGradleUserTestsOption(t *testing.T) {
	oldGOOS := jvmGOOS
	jvmGOOS = "linux"
	defer func() { jvmGOOS = oldGOOS }()
	listDir := t.TempDir()
	p, err := Commands(model.Selection{Scope: model.TierGraph, Tests: []model.SelectedTest{
		{Unit: "gradle::a", Project: "a", Package: ":a", Runner: "gradle", ClassFilter: true, Classes: []string{"p.ATest"},
			RunnerArgs: []string{"--offline", "--tests", "*Smoke*", "--tests=*Fast*"}},
		{Unit: "gradle::b", Project: "b", Package: ":b", Runner: "gradle",
			RunnerArgs: []string{"--offline", "--tests", "*Smoke*", "--tests=*Fast*"}},
		{Unit: "gradle::c", Project: "c", Package: ":c", Runner: "gradle", ClassFilter: true,
			RunnerArgs: []string{"--offline", "--tests", "*Smoke*", "--tests=*Fast*"}},
	}}, Options{ListDir: listDir})
	if err != nil || len(p.Commands) != 1 {
		t.Fatalf("gradle: %+v, %v", p, err)
	}
	argv := p.Commands[0].Argv
	if argv[0] != "gradle" || argv[1] != "-I" || p.Commands[0].ListFile == "" {
		t.Fatalf("class filter init script missing: %v", argv)
	}
	tsts := []string{"--tests", "*Smoke*", "--tests", "*Fast*"}
	want := append(append(append(append([]string{"--offline", ":a:test"}, tsts...), ":b:test"), tsts...), ":c:testClasses")
	if got := argv[3:]; !reflect.DeepEqual(got, want) {
		t.Errorf("gradle argv tail = %v, want %v", got, want)
	}
}
