//go:build !windows

package main

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

func sysMem() (total, avail uint64, ok bool) { return 0, 0, false }

func diskFree(path string) uint64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil || st.Bavail <= 0 || st.Bsize <= 0 {
		return 0
	}
	return uint64(st.Bavail) * uint64(st.Bsize)
}

func lowerPriority(pid int) { _ = syscall.Setpriority(syscall.PRIO_PROCESS, pid, 10) }

func hideWindow(cmd *exec.Cmd) {}

// killTree stops a program and the programs it started. InferSSD's launcher starts the
// server as a child; the engine's other programs have none, so this is harmless for them.
func killTree(pid int) {
	if pgid, err := syscall.Getpgid(pid); err == nil && pgid == pid {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	_ = exec.Command("pkill", "-KILL", "-P", strconv.Itoa(pid)).Run()
}

// ownGroup starts a program in a process group of its own, so killTree stops everything it
// started too.
func ownGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

// execSelf replaces this process with a new run of Potluck (same process, so the Mac app
// keeps watching it).
func execSelf(exe string, args []string) {
	_ = syscall.Exec(exe, append([]string{exe}, args...), os.Environ())
}

// procPath is the program a running process was started from ("" if unknown).
func procPath(pid int) string {
	if p, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe"); err == nil {
		return strings.TrimSuffix(p, " (deleted)")
	}
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
