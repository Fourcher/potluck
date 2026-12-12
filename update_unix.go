//go:build !windows

package main

import (
	"log"
	"os"
	"syscall"
	"time"
)

func stageReplaceExecutable(exe, staged string) error {
	if err := os.Chmod(staged, 0o755); err != nil {
		return err
	}
	return os.Rename(staged, exe)
}

func scheduleRelaunch(exe string) {
	go func() {
		time.Sleep(600 * time.Millisecond)
		if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
			log.Printf("potluck: relaunch after update failed: %v", err)
			os.Exit(0)
		}
	}()
}
