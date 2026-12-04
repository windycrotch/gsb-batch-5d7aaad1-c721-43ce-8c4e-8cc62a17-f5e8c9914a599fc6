//go:build windows

package agentrun

import (
	"os/exec"
	"strconv"
)

func setGroup(*exec.Cmd) {}

// killGroup ends the agent and the commands it started.
func killGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	if exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run() != nil {
		return cmd.Process.Kill()
	}
	return nil
}
