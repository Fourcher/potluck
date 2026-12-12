//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func systemdUserAvailable() bool {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	return exec.Command("systemctl", "--user", "show-environment").Run() == nil
}

func systemdUnitFile() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "systemd", "user", "potluck.service")
}

// The autostart entry uses systemd --user when available (working on both headless servers
// and desktops) and falls back to freedesktop XDG autostart on non-systemd desktops.
func autostartFile() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "autostart", "potluck.desktop")
}

func autostartSupported() (bool, string) {
	if systemdUserAvailable() {
		return true, ""
	}
	if f := autostartFile(); f != "" {
		if _, err := os.Stat(f); err == nil {
			return true, ""
		}
	}
	if os.Getenv("DISPLAY")+os.Getenv("WAYLAND_DISPLAY")+os.Getenv("XDG_CURRENT_DESKTOP") != "" {
		return true, ""
	}
	return false, "This computer has no desktop or systemd user manager. Add Potluck to your init system (e.g. OpenRC) to start it on boot."
}

func autostartEnabled() bool {
	if systemdUserAvailable() {
		if out, err := exec.Command("systemctl", "--user", "is-enabled", "potluck.service").Output(); err == nil {
			if strings.TrimSpace(string(out)) == "enabled" {
				return true
			}
		}
	}
	b, err := os.ReadFile(autostartFile())
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		l := strings.TrimSpace(line)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			continue
		}
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.ToLower(strings.TrimSpace(v))
		if (k == "hidden" && v == "true") || (k == "x-gnome-autostart-enabled" && v == "false") {
			return false
		}
	}
	return true
}

func setAutostart(on bool, dir string) error {
	if systemdUserAvailable() {
		unit := systemdUnitFile()
		if !on {
			_ = exec.Command("systemctl", "--user", "disable", "potluck.service").Run()
			_ = os.Remove(unit)
			_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
			_ = os.Remove(autostartFile())
			return nil
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if p, err := filepath.EvalSymlinks(exe); err == nil {
			exe = p
		}
		line := desktopQuote(exe)
		for _, a := range autostartArgs(dir) {
			line += " " + desktopQuote(a)
		}
		if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
			return err
		}
		body := "[Unit]\nDescription=Potluck distributed AI\nAfter=network-online.target\n\n[Service]\nExecStart=" + line + "\nRestart=on-failure\nRestartSec=5\n\n[Install]\nWantedBy=default.target\n"
		if err := os.WriteFile(unit, []byte(body), 0o644); err != nil {
			return err
		}
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		if err := exec.Command("systemctl", "--user", "enable", "potluck.service").Run(); err != nil {
			return err
		}
		return nil
	}
	f := autostartFile()
	if f == "" {
		return os.ErrNotExist
	}
	if !on {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	line := desktopQuote(exe)
	for _, a := range autostartArgs(dir) {
		line += " " + desktopQuote(a)
	}
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return err
	}
	return os.WriteFile(f, []byte(`[Desktop Entry]
Type=Application
Name=Potluck
Comment=Private AI on the computers you already own
Exec=`+line+`
Terminal=false
X-GNOME-Autostart-enabled=true
`), 0o644)
}

// desktopQuote quotes one argument of a desktop entry's Exec line.
func desktopQuote(s string) string {
	s = strings.NewReplacer("\r", "", "\n", "").Replace(s)
	if s != "" && !strings.ContainsAny(s, " \t\n\"'\\$`<>~|&;*?#()%=") {
		return s
	}
	r := strings.NewReplacer(`\`, `\\\\`, `"`, `\\"`, "`", "\\`", `$`, `\\$`, `%`, `%%`)
	return `"` + r.Replace(s) + `"`
}

func autostartRemovable(exe string) bool { return false }
