//go:build windows

package main

import (
	"log"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func stageReplaceExecutable(exe, staged string) error {
	backup := exe + ".old"
	_ = os.Remove(backup)
	if err := os.Rename(exe, backup); err != nil {
		return err
	}
	if err := os.Rename(staged, exe); err != nil {
		_ = os.Rename(backup, exe)
		return err
	}
	return nil
}

func scheduleRelaunch(exe string) {
	go func() {
		time.Sleep(600 * time.Millisecond)
		cmd := exec.Command(exe, os.Args[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | 0x00000008, // DETACHED_PROCESS
		}
		if err := cmd.Start(); err != nil {
			log.Printf("potluck: relaunch after update failed: %v", err)
		}
		os.Exit(0)
	}()
}
