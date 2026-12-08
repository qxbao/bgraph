//go:build linux

package evalkit

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestRunGroupMemoryLimit re-runs the test binary as a child that touches 256 MiB and then sleeps; with a 64 MiB limit runGroup must
// kill it well before its timeout and report errMemoryLimit as a timed-out run.
func TestRunGroupMemoryLimit(t *testing.T) {
	if os.Getenv("BGRAPH_EVAL_MEMHOG") == "1" {
		hog := make([]byte, 256<<20)
		for i := range hog {
			hog[i] = byte(i)
		}
		time.Sleep(time.Minute)
		os.Exit(int(hog[len(hog)-1]))
	}
	t.Setenv("BGRAPH_EVAL_MEM_LIMIT_MB", "64")
	start := time.Now()
	out, timedOut, err := runGroup(context.Background(), t.TempDir(), []string{"BGRAPH_EVAL_MEMHOG=1"}, 50*time.Second,
		os.Args[0], "-test.run=^TestRunGroupMemoryLimit$")
	if err != errMemoryLimit || !timedOut {
		t.Fatalf("err = %v, timedOut = %v, out = %s", err, timedOut, tailOf(out, 300))
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("killed after %s, want well before the timeout", d)
	}
}
