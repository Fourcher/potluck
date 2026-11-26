//go:build !windows && !linux

package main

import (
	"errors"
	"runtime"
)

// On a Mac the Potluck app has its own switch (it uses macOS's own login items).
func autostartSupported() (bool, string) {
	if runtime.GOOS == "darwin" {
		return false, "On a Mac, switch on \"Open Potluck when I log in\" in Potluck's Settings, from its icon in the menu bar."
	}
	return false, ""
}

func autostartEnabled() bool { return false }

func setAutostart(on bool, dir string) error {
	if !on {
		return nil
	}
	return errors.New("starting at login is not available on this system")
}

func autostartRemovable(exe string) bool { return false }
