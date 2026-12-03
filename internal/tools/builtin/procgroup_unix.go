//go:build !windows

package builtin

import (
	"os/exec"
	"syscall"
	"time"
)

// procGroup is the command's process group, so stopping "npm run dev" also
// stops the node server behind it.
type procGroup struct{}

func prepareGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func attachGroup(*exec.Cmd) *procGroup { return &procGroup{} }

// kill asks the whole group to stop, then forces it after a grace period.
func (g *procGroup) kill(cmd *exec.Cmd) {
	pgid := cmd.Process.Pid
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		_ = cmd.Process.Kill()
		return
	}
	go func() {
		time.Sleep(3 * time.Second)
		_ = syscall.Kill(-pgid, syscall.SIGKILL) // no-op once the group is gone
	}()
}

func (g *procGroup) release() {}
