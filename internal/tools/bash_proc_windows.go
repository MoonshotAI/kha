//go:build windows

package tools

import "os/exec"

// configureBashProcess relies on exec.CommandContext's default process
// termination on Windows.
func configureBashProcess(*exec.Cmd) {}
