//go:build darwin

package main

import (
	"os"
	"os/exec"
	"strconv"
	"sync"
)

var awake struct {
	mu  sync.Mutex
	cmd *exec.Cmd
}

// keepAwake on a Mac: caffeinate -i keeps the computer from sleeping when idle (the screen
// may still turn off), and -w ends it by itself if Potluck goes away.
func keepAwake(on bool) {
	awake.mu.Lock()
	defer awake.mu.Unlock()
	if on == (awake.cmd != nil) {
		return
	}
	if !on {
		c := awake.cmd
		awake.cmd = nil
		_ = c.Process.Kill() // the goroutine that started it collects it
		return
	}
	c := exec.Command("/usr/bin/caffeinate", "-i", "-w", strconv.Itoa(os.Getpid()))
	if c.Start() != nil {
		return
	}
	awake.cmd = c
	go func() {
		_ = c.Wait()
		awake.mu.Lock()
		if awake.cmd == c { // it ended by itself: start it again on the next check
			awake.cmd = nil
		}
		awake.mu.Unlock()
	}()
}
