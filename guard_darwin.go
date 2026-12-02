//go:build darwin

package main

import (
	"fmt"
	"syscall"
)

// memoryCritical: the system's own memory pressure level is "critical" (4). That is the level
// at which macOS starts ending apps; past it the window server can stall.
func memoryCritical() (bool, string) {
	lvl, err := syscall.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err == nil && lvl >= 4 {
		return true, "macOS reports critical memory pressure"
	}
	return false, ""
}

// metalPressureUnsafe checks whether macOS is already under memory pressure before allocating
// a large Metal buffer on Apple Silicon unified memory. Loading into a memory-pressured 16 GB
// Mac caused a Metal OOM watchdog panic on 2026-11-23.
func metalPressureUnsafe(info NodeInfo) (bool, string) {
	g := info.usableGPU()
	if g == nil || !g.Unified || info.Limits.FullMemory {
		return false, ""
	}
	lvl, err := syscall.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err != nil {
		return false, ""
	}
	if lvl >= 4 {
		return true, "macOS is at critical memory pressure; close other apps before loading a model on Metal"
	}
	if lvl >= 2 && info.RAMTotal > 0 && info.RAMAvail < info.RAMTotal/4 {
		return true, fmt.Sprintf("macOS is under memory pressure with only %s of %s free; close other apps before loading on Metal", humanBytes(int64(info.RAMAvail)), humanBytes(int64(info.RAMTotal)))
	}
	return false, ""
}

func lastResort(pid int) {}
