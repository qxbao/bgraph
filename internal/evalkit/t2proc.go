package evalkit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"
)

// runGroup is runProc for runners that spawn child processes: the command runs in its own process group (unix), which is killed as
// a whole on timeout or cancellation, so no child keeps the output pipes open. On Linux the group is also killed when its resident
// memory exceeds memLimitBytes: the run then counts as timed out and err is errMemoryLimit. out holds stdout and stderr
// interleaved, truncated to its last maxOut bytes (also while the command runs).
func runGroup(ctx context.Context, dir string, env []string, timeout time.Duration, name string, args ...string) (out string, timedOut bool, err error) {
	const maxOut = 4 << 20
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	buf := &tailBuffer{max: maxOut}
	cmd.Stdout, cmd.Stderr = buf, buf
	cmd.WaitDelay = pipeWaitDelay
	setProcGroup(cmd)
	if err = cmd.Start(); err != nil {
		return "", false, err
	}
	var memHit atomic.Bool
	limit := memLimitBytes()
	stopWatch := watchGroupMemory(cmd.Process.Pid, limit, func() {
		memHit.Store(true)
		killGroup(cmd)
	})
	defer stopWatch()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case err = <-done:
	case <-t.C:
		timedOut = true
		killGroup(cmd)
		err = <-done
	case <-ctx.Done():
		killGroup(cmd)
		<-done
		return "", false, ctx.Err()
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // the command itself exited successfully; only a leftover descendant held the pipes
	}
	s := buf.String()
	if memHit.Load() {
		fmt.Fprintf(os.Stderr, "bgraph-eval: %s %s in %s: %v (%d MiB)\n", name, strings.Join(args, " "), dir, errMemoryLimit, limit>>20)
		return s + fmt.Sprintf("\nbgraph-eval: %v (%d MiB)", errMemoryLimit, limit>>20), true, errMemoryLimit
	}
	return s, timedOut, err
}

// tailOf returns the last n bytes of s, trimmed.
func tailOf(s string, n int) string {
	if len(s) > n {
		s = s[len(s)-n:]
	}
	return string(bytes.TrimSpace([]byte(s)))
}
