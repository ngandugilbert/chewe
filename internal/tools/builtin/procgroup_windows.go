//go:build windows

package builtin

import (
	"os/exec"
	"strconv"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"
)

// procGroup is a job object holding a command and everything it spawns, so
// stopping "npm run dev" also stops the node server behind it.
type procGroup struct {
	mu  sync.Mutex
	job windows.Handle
}

func prepareGroup(cmd *exec.Cmd) {
	// A new process group keeps console Ctrl+C/Ctrl+Break aimed at chewe away
	// from the command; CREATE_NO_WINDOW stops consoles flashing up.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW}
}

// attachGroup puts the started command in a new job object. Children it
// starts later join the job automatically. On failure the group falls back
// to taskkill /T, which follows the parent-child tree.
func attachGroup(cmd *exec.Cmd) *procGroup {
	g := &procGroup{}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return g
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid)) // #nosec G115 -- pids fit in uint32
	if err != nil {
		_ = windows.CloseHandle(job)
		return g
	}
	defer windows.CloseHandle(h)
	if err := windows.AssignProcessToJobObject(job, h); err != nil {
		_ = windows.CloseHandle(job)
		return g
	}
	g.job = job
	return g
}

// kill ends the command and all of its descendants.
func (g *procGroup) kill(cmd *exec.Cmd) {
	g.mu.Lock()
	job := g.job
	g.mu.Unlock()
	if job != 0 && windows.TerminateJobObject(job, 1) == nil {
		return
	}
	// #nosec G204 -- pid is ours
	if err := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run(); err != nil {
		_ = cmd.Process.Kill()
	}
}

// release frees the job handle once the command has exited. Descendants
// still running (something it deliberately launched) are left alone.
func (g *procGroup) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.job != 0 {
		_ = windows.CloseHandle(g.job)
		g.job = 0
	}
}
