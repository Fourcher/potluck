//go:build linux

package main

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"
)

var awake struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	failed time.Time // systemd-inhibit was refused: not tried again for ten minutes
}

// keepAwake on Linux: with systemd, an inhibitor lock keeps the computer from sleeping by
// itself while it is held. Without systemd (Alpine with OpenRC, for one) there is nothing to
// ask, and such computers rarely sleep by themselves anyway.
func keepAwake(on bool) {
	awake.mu.Lock()
	defer awake.mu.Unlock()
	if on == (awake.cmd != nil) {
		return
	}
	if !on {
		c := awake.cmd
		awake.cmd = nil
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL) // the lock and the program holding it
		return
	}
	if time.Since(awake.failed) < 10*time.Minute {
		return
	}
	path, err := exec.LookPath("systemd-inhibit")
	if err != nil {
		awake.failed = time.Now()
		return
	}
	// The lock is held while the program after it runs: one that waits, and ends by itself
	// within half a minute should Potluck end without letting go (a crash, kill -9).
	wait := "while kill -0 " + strconv.Itoa(os.Getpid()) + " 2>/dev/null; do sleep 30; done"
	c := exec.Command(path, "--what=sleep:idle", "--who=Potluck", "--why=Lending this computer to your main computer", "--mode=block", "sh", "-c", wait)
	// The lock ends with Potluck however Potluck ends. Linux ties this to the thread that
	// started it, so that thread stays put until the lock is let go.
	c.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL, Setpgid: true}
	started := make(chan bool)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if c.Start() != nil {
			started <- false
			return
		}
		started <- true
		err := c.Wait()
		awake.mu.Lock()
		if awake.cmd == c {
			awake.cmd = nil
			if err != nil {
				awake.failed = time.Now() // refused (no session yet, or not allowed): wait a while
			}
		}
		awake.mu.Unlock()
	}()
	if <-started {
		awake.cmd = c
	} else {
		awake.failed = time.Now()
	}
}
