//go:build unix

package evalkit

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

// A runner whose child outlives it and keeps the output pipes open (os-lib under Mill: the launcher was killed on timeout,
// the JVMs it started were not, and Wait never returned) must still time out promptly: runProc kills the whole group.
func TestRunProcTimeoutKillsDescendants(t *testing.T) {
	t0 := time.Now()
	_, _, to, _ := runProc(context.Background(), t.TempDir(), nil, time.Second, "sh", "-c", "sleep 300 & sleep 300")
	if !to {
		t.Error("the run must count as timed out")
	}
	if d := time.Since(t0); d > 20*time.Second {
		t.Errorf("runProc returned after %v: a descendant holding the pipes was not killed", d)
	}
}

// A command that succeeds but leaves a descendant holding its pipes is a success once the pipe wait is over.
func TestRunProcLeftoverDescendantIsNotAnError(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("no setsid (macOS)")
	}
	old := pipeWaitDelay
	pipeWaitDelay = 2 * time.Second
	t.Cleanup(func() { pipeWaitDelay = old })
	out, _, to, err := runProc(context.Background(), t.TempDir(), nil, 5*time.Minute, "sh", "-c", "echo ok; setsid sleep 600 & exit 0")
	if to || err != nil || out != "ok\n" {
		t.Errorf("got out=%q timedOut=%v err=%v", out, to, err)
	}
}
