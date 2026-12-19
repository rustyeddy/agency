//go:build !unix

package tool

import "os/exec"

// isolate is a no-op where process groups are unavailable: cancellation kills
// only the command itself, and WaitDelay still bounds the wait for its output.
func isolate(*exec.Cmd) {}

func killGroup(*exec.Cmd) {}
