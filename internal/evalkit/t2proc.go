package evalkit

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"time"
)

// runGroup is runProc for runners that spawn child processes: the command runs in its own process group (unix), which is killed as
// a whole on timeout or cancellation, so no child keeps the output pipes open. out holds stdout and stderr interleaved, truncated
// to its last maxOut bytes.
func runGroup(ctx context.Context, dir string, env []string, timeout time.Duration, name string, args ...string) (out string, timedOut bool, err error) {
	const maxOut = 4 << 20
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	setProcGroup(cmd)
	if err = cmd.Start(); err != nil {
		return "", false, err
	}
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
	s := buf.String()
	if len(s) > maxOut {
		s = s[len(s)-maxOut:]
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
