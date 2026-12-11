//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
)

// The autostart entry follows the freedesktop rules every Linux desktop reads; it mirrors
// the applications menu entry install.sh writes.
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
	if f := autostartFile(); f != "" {
		if _, err := os.Stat(f); err == nil {
			return true, ""
		}
	}
	if os.Getenv("DISPLAY")+os.Getenv("WAYLAND_DISPLAY")+os.Getenv("XDG_CURRENT_DESKTOP") != "" {
		return true, ""
	}
	return false, "This computer has no desktop, so there is no login to start Potluck at. To have it start with the computer, add it to the computer's startup scripts."
}

func autostartEnabled() bool {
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
