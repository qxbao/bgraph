//go:build !unix

package evalkit

import "os/exec"

func setProcGroup(*exec.Cmd) {}

func killGroup(cmd *exec.Cmd) { killTree(cmd) }
