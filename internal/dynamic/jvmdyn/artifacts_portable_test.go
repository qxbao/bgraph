package jvmdyn

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPortableArtifactCanonicalizeAndCrossHostVerify(t *testing.T) {
	// Simulate CI host cache layout.
	ciHome := t.TempDir()
	ciRoots := ArtifactRoots{
		M2:     filepath.Join(ciHome, ".m2", "repository"),
		Gradle: filepath.Join(ciHome, ".gradle"),
		Ivy:    filepath.Join(ciHome, ".ivy2"),
	}
	m2Rel := filepath.Join("org", "junit", "junit-5.10.jar")
	gradleRel := filepath.Join("caches", "modules-2", "files-2.1", "guava.jar")
	ivyRel := filepath.Join("cache", "org.scala", "lib.jar")

	writeJar := func(base, rel, content string) string {
		p := filepath.Join(base, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	ciM2Jar := writeJar(ciRoots.M2, m2Rel, "junit-bytes")
	ciGradleJar := writeJar(ciRoots.Gradle, gradleRel, "guava-bytes")
	ciIvyJar := writeJar(ciRoots.Ivy, ivyRel, "ivy-bytes")

	kM2 := CanonicalizeArtifact(ciM2Jar, ciRoots)
	kGradle := CanonicalizeArtifact(ciGradleJar, ciRoots)
	kIvy := CanonicalizeArtifact(ciIvyJar, ciRoots)

	if kM2 != "m2:org/junit/junit-5.10.jar" {
		t.Fatalf("kM2 = %q", kM2)
	}
	if kGradle != "gradle:caches/modules-2/files-2.1/guava.jar" {
		t.Fatalf("kGradle = %q", kGradle)
	}
	if kIvy != "ivy:cache/org.scala/lib.jar" {
		t.Fatalf("kIvy = %q", kIvy)
	}

	// Build recorded artifact map on CI host.
	arts := map[string]string{}
	for k, p := range map[string]string{kM2: ciM2Jar, kGradle: ciGradleJar, kIvy: ciIvyJar} {
		d, err := ArtifactDigest(p)
		if err != nil {
			t.Fatal(err)
		}
		arts[k] = d
	}

	// Simulate developer laptop with COMPLETELY DIFFERENT cache root prefixes and identical jar bytes.
	devHome := t.TempDir()
	devRoots := ArtifactRoots{
		M2:     filepath.Join(devHome, "custom-m2"),
		Gradle: filepath.Join(devHome, "custom-gradle"),
		Ivy:    filepath.Join(devHome, "custom-ivy"),
	}
	writeJar(devRoots.M2, m2Rel, "junit-bytes")
	writeJar(devRoots.Gradle, gradleRel, "guava-bytes")
	devIvyJar := writeJar(devRoots.Ivy, ivyRel, "ivy-bytes")

	if why := ArtifactsUnchangedWithRoots(arts, devRoots); why != "" {
		t.Fatalf("expected cross-host portable artifacts to verify cleanly, got: %s", why)
	}

	// Fail-closed: mutating one jar on dev host invalidates.
	if err := os.WriteFile(devIvyJar, []byte("tampered-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if why := ArtifactsUnchangedWithRoots(arts, devRoots); !strings.Contains(why, "changed") {
		t.Fatalf("expected changed error, got %q", why)
	}

	// Fail-closed: unknown root refuses portable key.
	if why := ArtifactsUnchangedWithRoots(map[string]string{kM2: arts[kM2]}, ArtifactRoots{}); !strings.Contains(why, "unknown") {
		t.Fatalf("expected unknown root error, got %q", why)
	}

	// Fail-closed: path traversal in portable key is rejected.
	for _, bad := range []string{"m2:../escape.jar", "gradle:/abs.jar", "ivy:", `m2:foo\bar.jar`} {
		if _, err := ResolveArtifact(bad, devRoots); err == nil {
			t.Errorf("ResolveArtifact(%q) succeeded, want fail-closed error", bad)
		}
	}

	// Backwards compatibility: legacy absolute paths outside cache roots stay untouched and verify.
	outside := filepath.Join(t.TempDir(), "vendor.jar")
	if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := CanonicalizeArtifact(outside, ciRoots); got != outside {
		t.Fatalf("expected outside path to stay absolute, got %q", got)
	}
	d, err := ArtifactDigest(outside)
	if err != nil {
		t.Fatal(err)
	}
	if why := ArtifactsUnchangedWithRoots(map[string]string{outside: d}, devRoots); why != "" {
		t.Fatalf("expected legacy absolute path to verify, got %q", why)
	}
}
