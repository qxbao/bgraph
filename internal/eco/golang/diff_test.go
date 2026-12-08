package golang

import (
	"fmt"
	"reflect"
	"testing"
)

func TestMyersDiffLines(t *testing.T) {
	t.Run("identical", func(t *testing.T) {
		a := []string{"a", "b", "c"}
		hunks, exact := myersDiffLines(a, a)
		if !exact || len(hunks) != 0 {
			t.Fatalf("got hunks=%+v exact=%v, want empty exact", hunks, exact)
		}
	})

	t.Run("single replacement", func(t *testing.T) {
		hunks, exact := myersDiffLines([]string{"a", "b", "c"}, []string{"a", "B", "c"})
		want := []diffHunk{{1, 2, 1, 2}}
		if !exact || !reflect.DeepEqual(hunks, want) {
			t.Fatalf("got hunks=%+v exact=%v, want %+v", hunks, exact, want)
		}
	})

	t.Run("pure insertion and deletion", func(t *testing.T) {
		hunks, exact := myersDiffLines([]string{"a", "b", "c", "d"}, []string{"a", "x", "b", "d"})
		want := []diffHunk{{1, 1, 1, 2}, {2, 3, 3, 3}}
		if !exact || !reflect.DeepEqual(hunks, want) {
			t.Fatalf("got hunks=%+v exact=%v, want %+v", hunks, exact, want)
		}
	})

	t.Run("exceeding maxMyersDist fails closed with exact=false", func(t *testing.T) {
		a := make([]string, 600)
		b := make([]string, 600)
		for i := range a {
			a[i] = fmt.Sprintf("a%d", i)
			b[i] = fmt.Sprintf("b%d", i)
		}
		hunks, exact := myersDiffLines(a, b)
		if exact || len(hunks) != 1 || hunks[0] != (diffHunk{0, 600, 0, 600}) {
			t.Fatalf("got hunks=%+v exact=%v, want whole non-exact hunk", hunks, exact)
		}
	})
}
