//go:build !unix

package proc

import "os/exec"

// Isolate is a no-op where process groups are unavailable: cancellation kills
// only the command itself, and WaitDelay still bounds the wait for its output.
func Isolate(*exec.Cmd) {}

func KillGroup(*exec.Cmd) {}
