//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func autostartSupported() (bool, string) { return true, "" }

func autostartEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	_, _, err = k.GetStringValue("Potluck")
	return err == nil
}

// setAutostart adds or removes Potluck in the person's own list of programs started at
// login (Settings, Apps, Startup shows it too). No administrator needed.
func setAutostart(on bool, dir string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !on {
		if err := k.DeleteValue("Potluck"); err != nil && err != registry.ErrNotExist {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	line := `"` + exe + `"`
	for _, a := range autostartArgs(dir) {
		if strings.ContainsAny(a, " \t\"") {
			// Escape trailing backslashes before the closing quote per Windows argv rules.
			var b strings.Builder
			b.WriteByte('"')
			bs := 0
			for i := 0; i < len(a); i++ {
				switch a[i] {
				case '\\':
					bs++
				case '"':
					for j := 0; j < bs*2+1; j++ {
						b.WriteByte('\\')
					}
					b.WriteByte('"')
					bs = 0
				default:
					for j := 0; j < bs; j++ {
						b.WriteByte('\\')
					}
					bs = 0
					b.WriteByte(a[i])
				}
			}
			for j := 0; j < bs*2; j++ {
				b.WriteByte('\\')
			}
			b.WriteByte('"')
			a = b.String()
		}
		line += " " + a
	}
	return k.SetStringValue("Potluck", line)
}

// autostartRemovable: the program is on a USB stick or another removable drive.
func autostartRemovable(exe string) bool {
	root := filepath.VolumeName(exe) + `\`
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return false
	}
	return windows.GetDriveType(p) == windows.DRIVE_REMOVABLE
}
