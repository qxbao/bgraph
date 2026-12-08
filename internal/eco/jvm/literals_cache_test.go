package jvm

import (
	"context"
	"path"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/tree"
)

type jvmReadCountTree struct {
	tree.Tree
	testSrcReads atomic.Int64
}

func (c *jvmReadCountTree) Read(p string) ([]byte, error) {
	if ext := path.Ext(p); ext == ".java" || ext == ".kt" {
		c.testSrcReads.Add(1)
	}
	return c.Tree.Read(p)
}

func TestJavaKotlinLiteralsCachedDurablyInScancache(t *testing.T) {
	mt := tree.NewMapTree(map[string]string{
		"pom.xml": `<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>com.acme</groupId>
  <artifactId>root</artifactId>
  <version>1.0</version>
  <packaging>pom</packaging>
  <modules>
    <module>core</module>
    <module>app</module>
  </modules>
</project>`,
		"core/pom.xml": `<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>com.acme</groupId>
  <artifactId>core</artifactId>
  <version>1.0</version>
</project>`,
		"core/data/fixture.json": `{"ok":true}`,
		"core/data/kt.xml":       `<ok/>`,
		"app/pom.xml": `<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>com.acme</groupId>
  <artifactId>app</artifactId>
  <version>1.0</version>
</project>`,
		"app/src/main/java/com/acme/Main.java":      `package com.acme; class Main { String s = "../core/data/fixture.json"; }`,
		"app/src/test/java/com/acme/AppTest.java":   `package com.acme; class AppTest { String f = "../core/data/fixture.json"; }`,
		"app/src/test/kotlin/com/acme/AppKtTest.kt": `package com.acme; class AppKtTest { val f = "../core/data/kt.xml" }`,
	})

	dir := t.TempDir()
	// Cold run: populates SQLite scancache with Java/Kotlin test literals.
	sc1, err := scancache.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ct1 := &jvmReadCountTree{Tree: mt}
	a1, err := New(nil).Analyze(context.Background(), ct1, sc1)
	if err != nil {
		t.Fatal(err)
	}
	if err := sc1.Close(); err != nil {
		t.Fatal(err)
	}
	// Main.java must not be read; only the 2 test sources are read on cold run.
	if got := ct1.testSrcReads.Load(); got != 2 {
		t.Fatalf("cold run read %d .java/.kt files, want 2", got)
	}
	hasEdge := func(edges []model.Edge, to string) bool {
		return slices.ContainsFunc(edges, func(e model.Edge) bool {
			return e.From == "<jvm:maven:app>" && e.To == to && e.Kind == model.EdgeInclude
		})
	}
	if !hasEdge(a1.Edges, "core/data/fixture.json") || !hasEdge(a1.Edges, "core/data/kt.xml") {
		t.Fatalf("cold analysis missing expected fixture edges: %+v", a1.Edges)
	}

	// Warm run: brand new Eco + reopened scancache must read 0 .java/.kt files from disk!
	sc2, err := scancache.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer sc2.Close()
	ct2 := &jvmReadCountTree{Tree: mt}
	a2, err := New(nil).Analyze(context.Background(), ct2, sc2)
	if err != nil {
		t.Fatal(err)
	}
	if got := ct2.testSrcReads.Load(); got != 0 {
		t.Fatalf("warm run read %d .java/.kt files from tree, want 0", got)
	}
	if !hasEdge(a2.Edges, "core/data/fixture.json") || !hasEdge(a2.Edges, "core/data/kt.xml") {
		t.Fatalf("warm analysis missing expected fixture edges: %+v", a2.Edges)
	}
}
