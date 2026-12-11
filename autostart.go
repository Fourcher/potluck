package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Start at login: a helper is only useful while Potluck runs on it, so after a restart it
// should come back by itself. It is a switch on the helper's page, on the first time a
// computer becomes a helper, and the person can turn it off for good.

// autostartMark is the file in the data folder that says the first-time default was applied
// (or the person chose), so it is never applied again after they turn the switch off.
const autostartMark = "start-at-login.json"

func autostartDecided(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, autostartMark))
	return err == nil
}

func markAutostartDecided(dir string, on bool) {
	b, _ := json.Marshal(map[string]any{"on": on, "when": time.Now()})
	_ = os.WriteFile(filepath.Join(dir, autostartMark), b, 0o644)
}

// applyAutostartDefault turns starting at login on, once, for a new helper.
func applyAutostartDefault(dir string) {
	if autostartDecided(dir) {
		return
	}
	if ok, _ := autostartSupported(); !ok || runsFromTemporaryPlace() {
		return // a USB stick or a download folder: wait until Potluck is properly installed
	}
	if setAutostart(true, dir) == nil {
		markAutostartDecided(dir, true)
	}
}

// runsFromTemporaryPlace: this program is on a USB stick, a temporary folder or a mounted
// drive, where starting it at login would break once that is gone.
func runsFromTemporaryPlace() bool {
	exe, err := os.Executable()
	if err != nil {
		return true
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	low := strings.ToLower(filepath.Clean(exe))
	for _, d := range []string{os.TempDir(), "/tmp", "/var/folders", "/private/var/folders"} {
		if d != "" && strings.HasPrefix(low, strings.ToLower(filepath.Clean(d))+string(filepath.Separator)) {
			return true
		}
	}
	for _, d := range []string{"/media/", "/run/media/", "/mnt/", "/volumes/"} {
		if strings.HasPrefix(low, d) {
			return true
		}
	}
	return autostartRemovable(exe)
}

// autostartArgs: what Potluck is started with at login. No window or browser tab opens.
func autostartArgs(dir string) []string {
	args := []string{"--no-browser"}
	same := filepath.Clean(dir) == filepath.Clean(defaultDataDir())
	if runtime.GOOS == "windows" {
		same = strings.EqualFold(filepath.Clean(dir), filepath.Clean(defaultDataDir()))
	}
	if dir != "" && !same {
		args = append(args, "--data", dir)
	}
	return args
}

// autostartAPI is the start-at-login switch: GET says whether it is on, POST {"on": bool}
// sets it. Registered in api.go as  api("/api/autostart", app.autostartAPI)
func (app *App) autostartAPI(r *http.Request) (any, error) {
	if r.Method == http.MethodPost {
		var in struct {
			On bool `json:"on"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<16)).Decode(&in); err != nil {
			return nil, err
		}
		if err := setAutostart(in.On, app.dir); err != nil {
			return nil, err
		}
		markAutostartDecided(app.dir, in.On) // the person chose: the default never comes back
	}
	ok, note := autostartSupported()
	return map[string]any{"supported": ok, "on": ok && autostartEnabled(), "note": note}, nil
}
