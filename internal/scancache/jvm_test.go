package scancache

import (
	"reflect"
	"testing"

	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/tree"
)

func TestJVMScanCacheAndLegacyDecode(t *testing.T) {
	// Legacy encoded rows without a JVM trailer must continue to decode cleanly.
	legacy := model.ScanResult{
		Imports: []model.ImportRef{{Spec: "./a", Kind: model.ImportStatic, Line: 3}},
	}
	legacyBlob := encode(legacy)
	gotLegacy, err := decode(legacyBlob)
	if err != nil || gotLegacy.JVM != nil || len(gotLegacy.Imports) != 1 {
		t.Fatalf("legacy decode = %+v, err=%v", gotLegacy, err)
	}

	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	mt := tree.NewMapTree(map[string]string{
		"core/src/main/scala/Core.scala":     "package com.acme.core\nimport com.acme.util._\ncase class Core(v: Int)\n",
		"app/src/test/groovy/AppSpec.groovy": "package com.acme.app\nimport spock.lang.Specification\nclass AppSpec extends Specification { String p = '../data/in.json' }\n",
	})
	rScala, err := c.Scan(mt, "core/src/main/scala/Core.scala")
	if err != nil {
		t.Fatal(err)
	}
	rGroovy, err := c.Scan(mt, "app/src/test/groovy/AppSpec.groovy")
	if err != nil {
		t.Fatal(err)
	}
	c.Flush()
	c.Close()

	c2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()

	rScalaWarm, err := c2.Scan(mt, "core/src/main/scala/Core.scala")
	if err != nil {
		t.Fatal(err)
	}
	rGroovyWarm, err := c2.Scan(mt, "app/src/test/groovy/AppSpec.groovy")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rScalaWarm, rScala) {
		t.Errorf("scala round-trip mismatch:\ngot:  %+v (%+v)\nwant: %+v (%+v)", rScalaWarm, rScalaWarm.JVM, rScala, rScala.JVM)
	}
	if !reflect.DeepEqual(rGroovyWarm, rGroovy) || !rGroovyWarm.JVM.SpockSpec {
		t.Errorf("groovy round-trip mismatch:\ngot:  %+v (%+v)\nwant: %+v (%+v)", rGroovyWarm, rGroovyWarm.JVM, rGroovy, rGroovy.JVM)
	}
	if c2.Hits != 2 || c2.Misses != 0 {
		t.Errorf("expected 2 warm SQLite hits, got hits=%d misses=%d", c2.Hits, c2.Misses)
	}
}

func TestJVMJavaKotlinLiteralsCache(t *testing.T) {
	dir := t.TempDir()
	mt := tree.NewMapTree(map[string]string{
		"mod/src/main/java/Main.java":            `class Main { String s = "../ignored/file.json"; }`,
		"mod/src/test/java/AppTest.java":         `class AppTest { String p = "../shared/fixture.json"; }`,
		"mod/src/androidTest/kotlin/UiTest.kt":   `class UiTest { val p = "../assets/ui.xml" }`,
		"mod/src/test/java/PlainNoLiterals.java": `class PlainNoLiterals { int x = 42; }`,
	})
	if lang("mod/src/main/java/Main.java") != "" {
		t.Fatalf("main Java source must not be scanned by scancache")
	}

	c1, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{
		"mod/src/main/java/Main.java",
		"mod/src/test/java/AppTest.java",
		"mod/src/androidTest/kotlin/UiTest.kt",
		"mod/src/test/java/PlainNoLiterals.java",
	}
	if err := c1.Prefetch(t.Context(), mt, paths, 4); err != nil {
		t.Fatal(err)
	}
	if c1.Misses != 3 {
		t.Fatalf("expected 3 test source misses (main skipped), got %d", c1.Misses)
	}
	if err := c1.Close(); err != nil {
		t.Fatal(err)
	}

	c2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	ct := &countTree{Tree: mt}
	rJava, err := c2.Scan(ct, "mod/src/test/java/AppTest.java")
	if err != nil || rJava.JVM == nil || !reflect.DeepEqual(rJava.JVM.Strings, []string{"../shared/fixture.json"}) {
		t.Fatalf("warm Java scan = (%+v, %v)", rJava, err)
	}
	rKt, err := c2.Scan(ct, "mod/src/androidTest/kotlin/UiTest.kt")
	if err != nil || rKt.JVM == nil || !reflect.DeepEqual(rKt.JVM.Strings, []string{"../assets/ui.xml"}) {
		t.Fatalf("warm Kotlin scan = (%+v, %v)", rKt, err)
	}
	rPlain, err := c2.Scan(ct, "mod/src/test/java/PlainNoLiterals.java")
	if err != nil || rPlain.JVM != nil {
		t.Fatalf("warm plain Java scan = (%+v, %v)", rPlain, err)
	}
	if ct.reads.Load() != 0 || c2.Hits != 3 || c2.Misses != 0 {
		t.Fatalf("expected 0 reads and 3 SQLite hits on warm reopen: reads=%d hits=%d misses=%d", ct.reads.Load(), c2.Hits, c2.Misses)
	}
}
