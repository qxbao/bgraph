package bgraph

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/tree"
)

func TestBinarySnapshotRoundTripAllFields(t *testing.T) {
	orig := &eco.Analysis{
		Projects: []eco.Project{
			{Eco: "node", Dir: ".", Name: "root"},
			{Eco: "go", Dir: "svc/api", Name: "example.com/svc/api"},
			{Eco: "php", Dir: "web", Name: ""},
		},
		Roles: map[string]model.Role{
			"src/a.ts":        model.RoleSource,
			"src/a.test.ts":   model.RoleTest,
			"package.json":    model.RoleManifest,
			"tsconfig.json":   model.RoleConfig,
			"pnpm-lock.yaml":  model.RoleLock,
			"fixtures/a.json": model.RoleData,
			"gen/out.go":      model.RoleGenerated,
			"misc/tiếng.txt":  model.RoleUnknown,
		},
		Edges: []model.Edge{
			{From: "src/a.test.ts", To: "src/a.ts", Kind: model.EdgeImport, Line: 1, Spec: "./a", Provenance: model.ProvScan},
			{From: "src/a.ts", To: "fixtures/*.json", Kind: model.EdgePattern, Line: 0, Spec: "", Provenance: model.ProvRule},
			{From: "src/b.ts", To: "src/a.ts", Kind: model.EdgeReExport, Line: -1, Spec: "./a", Provenance: model.ProvProvider},
			{From: "link/a.ts", To: "src/a.ts", Kind: model.EdgeSymlink, Line: 42000, Spec: "", Provenance: model.ProvDyn},
		},
		Unresolved: []model.Unresolved{
			{
				File:         "src/a.ts",
				Spec:         "./dyn/${x}",
				Class:        model.UnresolvedDynamic,
				Line:         17,
				ScopeTier:    model.TierModule,
				ScopeDir:     ".",
				Detail:       "dynamic template import",
				TriggerGlobs: []string{"src/**/*.ts", "src/**/*.json"},
				SkipTests:    true,
			},
			{
				File:         "src/b.ts",
				Spec:         "missing",
				Class:        model.UnresolvedUnknown,
				Line:         0,
				ScopeTier:    model.TierPackage,
				ScopeDir:     "src",
				Detail:       "",
				TriggerGlobs: []string{},
				SkipTests:    false,
			},
			{
				File:         "src/c.ts",
				Spec:         "ambig",
				Class:        model.UnresolvedAmbiguous,
				Line:         99,
				ScopeTier:    model.TierFull,
				ScopeDir:     "",
				Detail:       "multiple matches",
				TriggerGlobs: nil,
				SkipTests:    false,
			},
		},
		Tests: []model.TestUnit{
			{
				Eco:         "node",
				ID:          "src/a.test.ts",
				Project:     ".",
				Files:       []string{"src/a.test.ts"},
				Runner:      "vitest",
				Whole:       false,
				Package:     "root",
				Config:      "vitest.config.ts",
				BinDir:      "",
				RunnerPaths: nil,
				TestModules: nil,
				Dir:         "src",
			},
			{
				Eco:         "php",
				ID:          "web::tests/ATest.php",
				Project:     "web",
				Files:       []string{},
				Runner:      "phpunit",
				Whole:       true,
				Package:     "app/web",
				Config:      "web/phpunit.xml",
				BinDir:      "web/vendor/bin",
				RunnerPaths: []string{"web/tests/ATest.php", "web/tests/BTest.php"},
				TestModules: []string{"CoreTests", "IntegrationTests"},
				Dir:         "web/tests",
			},
		},
		Warnings: []model.Widening{
			{
				Tier:    model.TierModule,
				Reason:  model.ReasonCaseMismatch,
				Path:    "src/a.ts",
				Scope:   ".",
				Detail:  "case mismatch on import",
				Suggest: "fix casing",
				Eco:     "node",
				Exact:   true,
				Seeds:   []string{"src/a.ts", "src/A.ts"},
			},
			{
				Tier:   model.TierPackage,
				Reason: model.ReasonRuleRejected,
				Path:   "src/b.ts",
				Scope:  "src",
				Exact:  false,
				Seeds:  []string{},
			},
		},
	}

	b1 := encodeAnalysis(orig)
	b2 := encodeAnalysis(orig)
	if !bytes.Equal(b1, b2) {
		t.Fatal("encodeAnalysis output is not deterministic")
	}
	got, err := decodeAnalysis(b1)
	if err != nil {
		t.Fatalf("decodeAnalysis failed: %v", err)
	}
	if !reflect.DeepEqual(got, orig) {
		t.Fatalf("round-trip mismatch:\ngot:  %#v\nwant: %#v", got, orig)
	}
}

func TestBinarySnapshotRoundTripAll13Ecosystems(t *testing.T) {
	mt := tree.NewMapTree(map[string]string{
		// 1. node
		"js/package.json": `{"name":"jsapp","devDependencies":{"vitest":"^1.0.0"}}`,
		"js/a.ts":         "export const x = 1\n",
		"js/a.test.ts":    "import { x } from './a'\nconsole.log(x)\n",
		// 2. rust
		"rs/Cargo.toml": "[package]\nname = \"rsapp\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"rs/src/lib.rs": "pub fn f() -> i32 { 1 }\n#[test] fn t() { assert_eq!(f(), 1); }\n",
		// 3. python
		"py/pyproject.toml":  "[project]\nname = \"pyapp\"\nversion = \"0.1.0\"\n",
		"py/pkg/__init__.py": "",
		"py/pkg/a.py":        "def f(): return 1\n",
		"py/test_a.py":       "from pkg.a import f\ndef test_f(): assert f() == 1\n",
		// 4. dotnet
		"dn/App.csproj": `<Project Sdk="Microsoft.NET.Sdk">
  <PropertyGroup><TargetFramework>net8.0</TargetFramework></PropertyGroup>
  <ItemGroup><PackageReference Include="xunit" Version="2.6.0" /></ItemGroup>
</Project>
`,
		"dn/AppTests.cs": "using Xunit;\npublic class AppTests { [Fact] public void T() {} }\n",
		// 5. jvm
		"jvm/pom.xml":                         `<project><modelVersion>4.0.0</modelVersion><groupId>com.ex</groupId><artifactId>demo</artifactId><version>1.0</version></project>`,
		"jvm/src/main/java/com/ex/A.java":     "package com.ex;\npublic class A {}\n",
		"jvm/src/test/java/com/ex/ATest.java": "package com.ex;\npublic class ATest { A a = new A(); }\n",
		// 6. go
		"goapp/go.mod":      "module example.com/goapp\n\ngo 1.22\n",
		"goapp/a/a.go":      "package a\nfunc A() int { return 1 }\n",
		"goapp/a/a_test.go": "package a\nimport \"testing\"\nfunc TestA(t *testing.T) { _ = A() }\n",
		// 7. php
		"phpapp/composer.json":   `{"name":"ex/phpapp","autoload":{"psr-4":{"App\\":"src/"}},"require-dev":{"phpunit/phpunit":"^10.0"}}`,
		"phpapp/phpunit.xml":     `<phpunit><testsuites><testsuite name="all"><directory>tests</directory></testsuite></testsuites></phpunit>`,
		"phpapp/src/A.php":       "<?php\nnamespace App;\nclass A {}\n",
		"phpapp/tests/ATest.php": "<?php\nuse App\\A;\nclass ATest { public function testA() { new A(); } }\n",
		// 8. ruby
		"rbapp/Gemfile":        "source 'https://rubygems.org'\ngem 'rspec'\n",
		"rbapp/lib/a.rb":       "module A; end\n",
		"rbapp/spec/a_spec.rb": "require_relative '../lib/a'\nRSpec.describe A do end\n",
		// 9. swift
		"swapp/Package.swift":               "// swift-tools-version:5.9\nimport PackageDescription\nlet package = Package(name: \"Sw\", targets: [.target(name: \"Lib\"), .testTarget(name: \"LibTests\", dependencies: [\"Lib\"])])\n",
		"swapp/Sources/Lib/A.swift":         "public struct A {}\n",
		"swapp/Tests/LibTests/ATests.swift": "import Lib\n",
		// 10. cpp
		"cppapp/CMakeLists.txt":  "cmake_minimum_required(VERSION 3.20)\nproject(cppapp)\nenable_testing()\nadd_executable(a_test tests/a_test.cc src/a.cc)\nadd_test(NAME a_test COMMAND a_test)\n",
		"cppapp/src/a.h":         "#pragma once\nint f();\n",
		"cppapp/src/a.cc":        "#include \"a.h\"\nint f() { return 1; }\n",
		"cppapp/tests/a_test.cc": "#include \"../src/a.h\"\nint main() { return f() - 1; }\n",
		// 11. dart
		"dtapp/pubspec.yaml":     "name: dtapp\nenvironment:\n  sdk: '>=3.0.0 <4.0.0'\ndev_dependencies:\n  test: ^1.24.0\n",
		"dtapp/lib/a.dart":       "int f() => 1;\n",
		"dtapp/test/a_test.dart": "import 'package:dtapp/a.dart';\nvoid main() { f(); }\n",
		// 12. zig
		"zgapp/build.zig":    "const std = @import(\"std\");\npub fn build(b: *std.Build) void { _ = b.addTest(.{ .root_source_file = b.path(\"src/main.zig\") }); }\n",
		"zgapp/src/main.zig": "pub fn f() i32 { return 1; }\ntest \"f\" { _ = f(); }\n",
		// 13. elixir
		"exapp/mix.exs":         "defmodule ExApp.MixProject do\n  use Mix.Project\n  def project, do: [app: :ex_app, version: \"0.1.0\"]\nend\n",
		"exapp/lib/a.ex":        "defmodule ExApp.A do\n  def f, do: 1\nend\n",
		"exapp/test/a_test.exs": "defmodule ExApp.ATest do\n  use ExUnit.Case\n  alias ExApp.A\n  test \"f\", do: assert A.f() == 1\nend\n",
	})

	sc := scancache.New()
	ecos := Ecosystems(nil)
	if len(ecos) != 13 {
		t.Fatalf("expected 13 ecosystems, got %d", len(ecos))
	}
	ctx := context.Background()
	for _, e := range ecos {
		t.Run(e.Name(), func(t *testing.T) {
			a, err := e.Analyze(ctx, mt, sc)
			if err != nil {
				t.Fatalf("Analyze(%s): %v", e.Name(), err)
			}
			if isEmptyAnalysis(a) {
				t.Fatalf("Analyze(%s) returned empty analysis; fixture did not trigger ecosystem", e.Name())
			}
			if a.Roles == nil {
				a.Roles = map[string]model.Role{}
			}
			enc := encodeAnalysis(a)
			dec, err := decodeAnalysis(enc)
			if err != nil {
				t.Fatalf("decodeAnalysis(%s): %v", e.Name(), err)
			}
			if !reflect.DeepEqual(dec, a) {
				t.Fatalf("round-trip mismatch for %s:\ngot:  %#v\nwant: %#v", e.Name(), dec, a)
			}
		})
	}
}

func TestBinarySnapshotCorruptionAndGuards(t *testing.T) {
	sample := &eco.Analysis{
		Projects:   []eco.Project{{Eco: "go", Dir: ".", Name: "example.com/x"}},
		Roles:      map[string]model.Role{"a.go": model.RoleSource, "a_test.go": model.RoleTest},
		Edges:      []model.Edge{{From: "a_test.go", To: "a.go", Kind: model.EdgeImport, Line: 3, Spec: "./a", Provenance: model.ProvScan}},
		Unresolved: []model.Unresolved{{File: "a.go", Spec: "dyn", Class: model.UnresolvedDynamic, Line: 5, ScopeTier: model.TierModule, ScopeDir: ".", TriggerGlobs: []string{"*.go"}, SkipTests: true}},
		Tests:      []model.TestUnit{{Eco: "go", ID: ".", Project: ".", Files: []string{"a_test.go"}, Runner: "go"}},
		Warnings:   []model.Widening{{Tier: model.TierModule, Reason: model.ReasonCaseMismatch, Path: "a.go", Exact: true, Seeds: []string{"a.go"}}},
	}
	valid := encodeAnalysis(sample)

	// 1. Every single byte flip must fail CRC / header checks.
	for i := range valid {
		corrupt := append([]byte(nil), valid...)
		corrupt[i] ^= 0x01
		if _, err := decodeAnalysis(corrupt); err == nil {
			t.Fatalf("byte flip at offset %d unexpectedly succeeded", i)
		}
	}

	// 2. Every truncation must fail cleanly without panicking.
	for n := 0; n < len(valid); n++ {
		if _, err := decodeAnalysis(valid[:n]); err == nil {
			t.Fatalf("truncation to %d bytes unexpectedly succeeded", n)
		}
	}

	// 3. Trailing byte with recomputed CRC must fail (trailing garbage check).
	withExtra := make([]byte, 0, len(valid)+1)
	withExtra = append(withExtra, valid[:len(valid)-4]...)
	withExtra = append(withExtra, 0x00)
	withExtra = binary.LittleEndian.AppendUint32(withExtra, crc32.ChecksumIEEE(withExtra))
	if _, err := decodeAnalysis(withExtra); err == nil {
		t.Fatal("trailing byte unexpectedly succeeded")
	}

	// 4. Unsupported version with valid CRC must return errSnapshotVersion.
	badVer := append([]byte(nil), valid[:len(valid)-4]...)
	badVer[4] = 99
	badVer = binary.LittleEndian.AppendUint32(badVer, crc32.ChecksumIEEE(badVer))
	if _, err := decodeAnalysis(badVer); !errors.Is(err, errSnapshotVersion) {
		t.Fatalf("bad version err = %v, want errSnapshotVersion", err)
	}

	// 5. Malicious huge counts with valid CRC must fail without OOM or panic.
	makePayload := func(body []byte) []byte {
		buf := make([]byte, 0, snapshotHeaderLen+len(body)+snapshotTrailerLen)
		buf = append(buf, snapshotMagic[0], snapshotMagic[1], snapshotMagic[2], snapshotMagic[3], snapshotCodecVersion, 0, 0, 0)
		buf = append(buf, body...)
		buf = binary.LittleEndian.AppendUint32(buf, crc32.ChecksumIEEE(buf))
		return buf
	}
	crafted := [][]byte{
		// Huge string table count
		makePayload(binary.AppendUvarint(nil, 1<<30)),
		// Huge totalBytes
		makePayload(append([]byte{1}, binary.AppendUvarint(nil, 1<<30)...)),
		// Huge Projects count (0 strings, 0 totalBytes, Projects len = 1<<30)
		makePayload(append([]byte{0, 0}, binary.AppendUvarint(nil, 1<<30)...)),
		// Invalid string index (0 strings, 0 totalBytes, 1 project with str idx 99)
		makePayload([]byte{0, 0, 2, 99, 0, 0}),
		// Invalid bool byte (2) inside Unresolved
		makePayload([]byte{0, 0, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 2, 0, 0}),
	}
	for i, c := range crafted {
		if _, err := decodeAnalysis(c); err == nil {
			t.Fatalf("crafted payload #%d unexpectedly succeeded", i)
		}
	}

	// 6. loadAnalysis on a corrupt disk file must return nil (fail-closed re-analyze).
	dir := t.TempDir()
	badFile := filepath.Join(dir, "corrupt.bgs")
	corrupt := append([]byte(nil), valid...)
	corrupt[len(corrupt)-1] ^= 0xff
	if err := os.WriteFile(badFile, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}
	if a := loadAnalysis(badFile); a != nil {
		t.Fatalf("loadAnalysis on corrupt file returned %+v, want nil", a)
	}
}

func TestMemoLegacyGobIgnoredAndPruned(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "analysis")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyGob := filepath.Join(dir, "go-legacy.gob")
	if err := os.WriteFile(legacyGob, []byte("legacy gob bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if a := loadAnalysis(legacyGob); a != nil {
		t.Fatalf("loadAnalysis must reject legacy .gob file, got %+v", a)
	}

	sample := &eco.Analysis{
		Projects: []eco.Project{{Eco: "go", Dir: "."}},
		Roles:    map[string]model.Role{"a.go": model.RoleSource},
	}
	now := time.Now()
	for i, name := range []string{"a.bgs", "b.bgs", "c.bgs"} {
		p := filepath.Join(dir, name)
		if !saveAnalysis(p, sample) {
			t.Fatalf("saveAnalysis(%s) failed", name)
		}
		mt := now.Add(time.Duration(i-10) * time.Minute)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}

	pruneSnapshotsLimit(dir, 2)
	if _, err := os.Stat(legacyGob); !os.IsNotExist(err) {
		t.Errorf("legacy .gob file was not cleaned up by pruneSnapshotsLimit, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.bgs")); !os.IsNotExist(err) {
		t.Errorf("oldest a.bgs should have been evicted, err=%v", err)
	}
	for _, keep := range []string{"b.bgs", "c.bgs"} {
		if _, err := os.Stat(filepath.Join(dir, keep)); err != nil {
			t.Errorf("recent %s was unexpectedly evicted: %v", keep, err)
		}
	}
}

func syntheticLargeAnalysis() *eco.Analysis {
	a := &eco.Analysis{
		Projects: make([]eco.Project, 0, 20),
		Roles:    make(map[string]model.Role, 600),
		Edges:    make([]model.Edge, 0, 1500),
		Tests:    make([]model.TestUnit, 0, 100),
	}
	for p := range 20 {
		dir := fmt.Sprintf("packages/pkg%02d", p)
		a.Projects = append(a.Projects, eco.Project{Eco: "node", Dir: dir, Name: fmt.Sprintf("@mono/pkg%02d", p)})
		for f := range 25 {
			src := fmt.Sprintf("%s/src/file%02d.ts", dir, f)
			a.Roles[src] = model.RoleSource
			next := fmt.Sprintf("%s/src/file%02d.ts", dir, (f+1)%25)
			a.Edges = append(a.Edges,
				model.Edge{From: src, To: next, Kind: model.EdgeImport, Line: 1, Spec: "./file", Provenance: model.ProvScan},
				model.Edge{From: src, To: "packages/pkg00/src/file00.ts", Kind: model.EdgeTypeOnly, Line: 2, Spec: "@mono/pkg00", Provenance: model.ProvScan},
			)
		}
		for tu := range 5 {
			tf := fmt.Sprintf("%s/src/file%02d.test.ts", dir, tu)
			a.Roles[tf] = model.RoleTest
			a.Edges = append(a.Edges, model.Edge{
				From: tf, To: fmt.Sprintf("%s/src/file%02d.ts", dir, tu),
				Kind: model.EdgeImport, Line: 1, Spec: "./file", Provenance: model.ProvScan,
			})
			a.Tests = append(a.Tests, model.TestUnit{
				Eco: "node", ID: tf, Project: dir, Files: []string{tf}, Runner: "vitest",
				Config: dir + "/vitest.config.ts", Dir: dir + "/src",
			})
		}
		a.Unresolved = append(a.Unresolved, model.Unresolved{
			File: dir + "/src/file00.ts", Spec: "./dyn/${name}", Class: model.UnresolvedDynamic,
			Line: 10, ScopeTier: model.TierModule, ScopeDir: dir, Detail: "dynamic import",
			TriggerGlobs: []string{dir + "/src/**/*.ts"},
		})
	}
	return a
}

func BenchmarkBinarySnapshotVsGob(b *testing.B) {
	sample := syntheticLargeAnalysis()

	type gobSnap struct {
		Version  int
		Analysis eco.Analysis
	}

	bgsBytes := encodeAnalysis(sample)
	var gobBuf bytes.Buffer
	if err := gob.NewEncoder(&gobBuf).Encode(gobSnap{Version: 1, Analysis: *sample}); err != nil {
		b.Fatal(err)
	}
	gobBytes := gobBuf.Bytes()

	b.Run("bgs/encode", func(b *testing.B) {
		b.ReportAllocs()
		b.ReportMetric(float64(len(bgsBytes)), "bytes/snap")
		for range b.N {
			out := encodeAnalysis(sample)
			if len(out) == 0 {
				b.Fatal("empty")
			}
		}
	})
	b.Run("gob/encode", func(b *testing.B) {
		b.ReportAllocs()
		b.ReportMetric(float64(len(gobBytes)), "bytes/snap")
		for range b.N {
			var buf bytes.Buffer
			if err := gob.NewEncoder(&buf).Encode(gobSnap{Version: 1, Analysis: *sample}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("bgs/decode", func(b *testing.B) {
		b.ReportAllocs()
		b.ReportMetric(float64(len(bgsBytes)), "bytes/snap")
		for range b.N {
			a, err := decodeAnalysis(bgsBytes)
			if err != nil || len(a.Tests) != len(sample.Tests) {
				b.Fatalf("decode failed: %v", err)
			}
		}
	})
	b.Run("gob/decode", func(b *testing.B) {
		b.ReportAllocs()
		b.ReportMetric(float64(len(gobBytes)), "bytes/snap")
		for range b.N {
			var s gobSnap
			if err := gob.NewDecoder(bytes.NewReader(gobBytes)).Decode(&s); err != nil || len(s.Analysis.Tests) != len(sample.Tests) {
				b.Fatalf("gob decode failed: %v", err)
			}
		}
	})
}
