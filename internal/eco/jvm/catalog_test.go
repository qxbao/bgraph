package jvm

import (
	"context"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/tree"
)

func classifyCatalogTest(t *testing.T, baseFiles, headFiles map[string]string, changed string) ([]model.Widening, bool) {
	t.Helper()
	bt := tree.NewMapTree(baseFiles)
	ht := tree.NewMapTree(headFiles)
	e := New(nil)
	a, err := e.Analyze(context.Background(), ht, scancache.New())
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	return e.ClassifyChange(changed, bt, ht, a)
}

func cloneMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func TestGradleCatalogNarrowingAndTransitiveAliases(t *testing.T) {
	base := map[string]string{
		"settings.gradle.kts": `rootProject.name = "demo"
include(":core", ":web", ":other")
`,
		"gradle/libs.versions.toml": `[versions]
guava = "32.1.0-jre"
jackson = "2.16.0"
kotlin = "1.9.22"
unused = "1.0.0"

[libraries]
guava = { module = "com.google.guava:guava", version.ref = "guava" }
jackson-core = { module = "com.fasterxml.jackson.core:jackson-core", version.ref = "jackson" }
jackson-databind = { module = "com.fasterxml.jackson.core:jackson-databind", version.ref = "jackson" }

[bundles]
json = ["jackson-core", "jackson-databind"]

[plugins]
kotlin-jvm = { id = "org.jetbrains.kotlin.jvm", version.ref = "kotlin" }
`,
		"core/build.gradle.kts": `plugins { java }
dependencies {
    implementation(libs.guava)
}
`,
		"core/src/main/java/Core.java": `class Core {}`,
		"web/build.gradle.kts": `plugins {
    java
    alias(libs.plugins.kotlin.jvm)
}
dependencies {
    implementation(libs.bundles.json)
}
`,
		"web/src/main/java/Web.java": `class Web {}`,
		"other/build.gradle.kts": `plugins { java }
dependencies {
    implementation("org.slf4j:slf4j-api:${libs.versions.unused.get()}")
}
`,
		"other/src/main/java/Other.java": `class Other {}`,
	}

	t.Run("library version.ref bump narrows to single subproject", func(t *testing.T) {
		head := cloneMap(base)
		head["gradle/libs.versions.toml"] = strings.Replace(base["gradle/libs.versions.toml"], `guava = "32.1.0-jre"`, `guava = "33.0.0-jre"`, 1)
		ws, ok := classifyCatalogTest(t, base, head, "gradle/libs.versions.toml")
		if !ok {
			t.Fatalf("expected catalog to be claimed")
		}
		if len(ws) != 1 || ws[0].Scope != "core" || !ws[0].Exact || ws[0].Tier != model.TierModule {
			t.Fatalf("got widenings %+v, want exact module widening on core", ws)
		}
		wantSeed := Node(UnitID(RunnerGradle, ".", ":core"))
		if len(ws[0].Seeds) != 1 || ws[0].Seeds[0] != wantSeed {
			t.Fatalf("Seeds = %v, want [%s]", ws[0].Seeds, wantSeed)
		}
	})

	t.Run("bundle member version.ref bump narrows to bundle consumer", func(t *testing.T) {
		head := cloneMap(base)
		head["gradle/libs.versions.toml"] = strings.Replace(base["gradle/libs.versions.toml"], `jackson = "2.16.0"`, `jackson = "2.17.0"`, 1)
		ws, ok := classifyCatalogTest(t, base, head, "gradle/libs.versions.toml")
		if !ok || len(ws) != 1 || ws[0].Scope != "web" || !ws[0].Exact {
			t.Fatalf("got widenings %+v, want exact widening on web", ws)
		}
	})

	t.Run("plugin version.ref bump narrows to plugin consumer", func(t *testing.T) {
		head := cloneMap(base)
		head["gradle/libs.versions.toml"] = strings.Replace(base["gradle/libs.versions.toml"], `kotlin = "1.9.22"`, `kotlin = "2.0.0"`, 1)
		ws, ok := classifyCatalogTest(t, base, head, "gradle/libs.versions.toml")
		if !ok || len(ws) != 1 || ws[0].Scope != "web" || !ws[0].Exact {
			t.Fatalf("got widenings %+v, want exact widening on web", ws)
		}
	})

	t.Run("interpolated libs.versions ref narrows to consumer", func(t *testing.T) {
		head := cloneMap(base)
		head["gradle/libs.versions.toml"] = strings.Replace(base["gradle/libs.versions.toml"], `unused = "1.0.0"`, `unused = "1.0.1"`, 1)
		ws, ok := classifyCatalogTest(t, base, head, "gradle/libs.versions.toml")
		if !ok || len(ws) != 1 || ws[0].Scope != "other" || !ws[0].Exact {
			t.Fatalf("got widenings %+v, want exact widening on other", ws)
		}
	})

	t.Run("comment only edit selects nothing", func(t *testing.T) {
		head := cloneMap(base)
		head["gradle/libs.versions.toml"] = "# bumped comment\n" + base["gradle/libs.versions.toml"]
		ws, ok := classifyCatalogTest(t, base, head, "gradle/libs.versions.toml")
		if !ok || len(ws) != 0 {
			t.Fatalf("got (%+v, %v), want (nil, true)", ws, ok)
		}
	})

	t.Run("unused alias edit selects nothing", func(t *testing.T) {
		head := cloneMap(base)
		head["gradle/libs.versions.toml"] = base["gradle/libs.versions.toml"] + "\n[libraries]\nnever-used = \"a:b:1.0\"\n"
		// Add never-used in base with 1.0 and bump to 2.0 in head.
		b2 := cloneMap(base)
		b2["gradle/libs.versions.toml"] = strings.Replace(base["gradle/libs.versions.toml"], "[bundles]", "never-used = \"a:b:1.0\"\n\n[bundles]", 1)
		head["gradle/libs.versions.toml"] = strings.Replace(base["gradle/libs.versions.toml"], "[bundles]", "never-used = \"a:b:2.0\"\n\n[bundles]", 1)
		ws, ok := classifyCatalogTest(t, b2, head, "gradle/libs.versions.toml")
		if !ok || len(ws) != 0 {
			t.Fatalf("got (%+v, %v), want (nil, true)", ws, ok)
		}
	})
}

func TestGradleCatalogCustomCatalogName(t *testing.T) {
	base := map[string]string{
		"settings.gradle.kts": `rootProject.name = "demo"
dependencyResolutionManagement {
    versionCatalogs {
        create("testLibs") {
            from(files("gradle/test.versions.toml"))
        }
    }
}
include(":a", ":b")
`,
		"gradle/test.versions.toml": `[libraries]
junit = "org.junit.jupiter:junit-jupiter:5.10.0"
`,
		"a/build.gradle.kts":     `plugins { java }; dependencies { testImplementation(testLibs.junit) }`,
		"a/src/main/java/A.java": `class A {}`,
		"b/build.gradle.kts":     `plugins { java }`,
		"b/src/main/java/B.java": `class B {}`,
	}
	head := cloneMap(base)
	head["gradle/test.versions.toml"] = `[libraries]
junit = "org.junit.jupiter:junit-jupiter:5.10.2"
`
	ws, ok := classifyCatalogTest(t, base, head, "gradle/test.versions.toml")
	if !ok || len(ws) != 1 || ws[0].Scope != "a" || !ws[0].Exact {
		t.Fatalf("custom catalog: got (%+v, %v), want exact widening on a", ws, ok)
	}
}

func TestGradleCatalogFailClosedBoundaries(t *testing.T) {
	base := map[string]string{
		"settings.gradle.kts": `rootProject.name = "demo"
include(":core", ":other")
`,
		"gradle/libs.versions.toml": `[libraries]
guava = "com.google.guava:guava:32.1.0-jre"
`,
		"core/build.gradle.kts":          `plugins { java }; dependencies { implementation(libs.guava) }`,
		"core/src/main/java/Core.java":   `class Core {}`,
		"other/build.gradle.kts":         `plugins { java }`,
		"other/src/main/java/Other.java": `class Other {}`,
	}
	bump := func(b map[string]string) map[string]string {
		h := cloneMap(b)
		h["gradle/libs.versions.toml"] = `[libraries]
guava = "com.google.guava:guava:33.0.0-jre"
`
		return h
	}
	wantFull := func(t *testing.T, ws []model.Widening, ok bool) {
		t.Helper()
		if !ok || len(ws) != 1 || ws[0].Tier != model.TierFull || ws[0].Reason != model.ReasonGlobalInput {
			t.Fatalf("expected fail-closed TierFull global_input, got (%+v, %v)", ws, ok)
		}
	}

	t.Run("buildSrc convention plugin reference", func(t *testing.T) {
		b := cloneMap(base)
		b["buildSrc/src/main/kotlin/conventions.gradle.kts"] = `dependencies { implementation(libs.guava) }`
		ws, ok := classifyCatalogTest(t, b, bump(b), "gradle/libs.versions.toml")
		wantFull(t, ws, ok)
	})

	t.Run("versionCatalogs.named lookup", func(t *testing.T) {
		b := cloneMap(base)
		b["other/build.gradle.kts"] = `val cat = extensions.getByType<VersionCatalogsExtension>().named("libs")`
		ws, ok := classifyCatalogTest(t, b, bump(b), "gradle/libs.versions.toml")
		wantFull(t, ws, ok)
	})

	t.Run("dynamic findLibrary", func(t *testing.T) {
		b := cloneMap(base)
		b["other/build.gradle.kts"] = `val name = "guava"; dependencies { implementation(libs.findLibrary(name).get()) }`
		ws, ok := classifyCatalogTest(t, b, bump(b), "gradle/libs.versions.toml")
		wantFull(t, ws, ok)
	})

	t.Run("bare libs reference", func(t *testing.T) {
		b := cloneMap(base)
		b["other/build.gradle.kts"] = `configureDeps(libs)`
		ws, ok := classifyCatalogTest(t, b, bump(b), "gradle/libs.versions.toml")
		wantFull(t, ws, ok)
	})

	t.Run("getter call libs.getVersions()", func(t *testing.T) {
		b := cloneMap(base)
		b["other/build.gradle.kts"] = `val v = libs.getVersions()`
		ws, ok := classifyCatalogTest(t, b, bump(b), "gradle/libs.versions.toml")
		wantFull(t, ws, ok)
	})

	t.Run("malformed TOML fails closed", func(t *testing.T) {
		h := cloneMap(base)
		h["gradle/libs.versions.toml"] = `[libraries`
		ws, ok := classifyCatalogTest(t, base, h, "gradle/libs.versions.toml")
		wantFull(t, ws, ok)
	})

	t.Run("metadata change fails closed", func(t *testing.T) {
		h := cloneMap(base)
		h["gradle/libs.versions.toml"] = "[metadata]\nformat.version = \"1.1\"\n" + base["gradle/libs.versions.toml"]
		ws, ok := classifyCatalogTest(t, base, h, "gradle/libs.versions.toml")
		wantFull(t, ws, ok)
	})
}
