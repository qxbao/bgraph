package jvm

import (
	"reflect"
	"testing"
)

func TestIsTestSourcePath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"src/main/java/com/acme/App.java", false},
		{"app/src/main/kotlin/com/acme/Main.kt", false},
		{"App.java", false},
		{"Main.kt", false},
		{"src/test/java/com/acme/AppTest.java", true},
		{"app/src/test/kotlin/com/acme/AppTest.kt", true},
		{"app/src/androidTest/kotlin/UiTest.kt", true},
		{"app/src/commonTest/kotlin/CommonTest.kt", true},
		{"app/src/jvmTest/kotlin/JvmTest.kt", true},
		{"app/src/testFixtures/java/Fixtures.java", true},
		{"app/src/it/java/SmokeIT.java", true},
		{"test/FooTest.java", true},
		{"mod/test/FooTest.kt", true},
		{"mod/it/FooIT.java", true},
		{"src/test/resources/data.json", false},
		{"src/test/scala/Spec.scala", false},
	}
	for _, tc := range cases {
		if got := IsTestSourcePath(tc.path); got != tc.want {
			t.Errorf("IsTestSourcePath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestScanPathLiterals(t *testing.T) {
	src := `// "../ignored/a"
/* '../ignored/b' */
class T {
	String a = "../shared/fixture.json";
	String b = "plain";
	String c = "dir\\sub.txt";
}
`
	res := ScanPathLiterals([]byte(src))
	want := []string{"../shared/fixture.json", `dir\\sub.txt`}
	if res.JVM == nil || !reflect.DeepEqual(res.JVM.Strings, want) {
		t.Fatalf("ScanPathLiterals = %+v, want %q", res.JVM, want)
	}
	empty := ScanPathLiterals([]byte(`class Empty { String s = "no-slash"; }`))
	if empty.JVM != nil {
		t.Fatalf("expected nil JVM for source without path literals, got %+v", empty.JVM)
	}
}
