//go:build windows && desktop

// The Windows app: Potluck-windows.exe installs itself for this person (no administrator
// needed), adds Start menu and desktop shortcuts and an entry in Settings > Apps, then runs
// with an icon by the clock and its own window. Built with:  -tags desktop -H windowsgui

package main

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"fyne.io/systray"
	webview2 "github.com/jchv/go-webview2"
	"golang.org/x/sys/windows/registry"
)

//go:embed winres/potluck.ico
var trayIcon []byte

const uninstallKey = `Software\Microsoft\Windows\CurrentVersion\Uninstall\Potluck`

func init() {
	desktopBefore = winBefore
	desktopRun = winRun
	desktopShow = winShowWait
}

func installDir() string {
	return filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Potluck")
}

// winBefore installs or uninstalls when needed. It returns true when this process is done.
func winBefore() bool {
	if len(os.Args) > 1 && os.Args[1] == "uninstall" {
		winUninstall()
		return true
	}
	self, _ := os.Executable()
	self, _ = filepath.EvalSymlinks(self)
	dest := filepath.Join(installDir(), "Potluck.exe")
	if !strings.EqualFold(filepath.Clean(self), filepath.Clean(dest)) && os.Getenv("POTLUCK_NO_INSTALL") == "" {
		if err := winInstall(self, dest); err != nil {
			winMessage("Potluck could not install itself", err.Error()+"\n\nIt will run from where it is instead.")
			return false
		}
		cmd := exec.Command(dest, os.Args[1:]...)
		cmd.Dir = installDir()
		if err := cmd.Start(); err != nil {
			winMessage("Potluck could not start", err.Error())
		}
		return true
	}
	// No console in the Windows app: what Potluck prints goes to its log (rotated at 10 MiB).
	if dir := defaultDataDir(); dir != "" {
		logDir := filepath.Join(dir, "logs")
		_ = os.MkdirAll(logDir, 0o755)
		logPath := filepath.Join(logDir, "potluck-app.log")
		if fi, err := os.Stat(logPath); err == nil && fi.Size() > 10<<20 {
			_ = os.Rename(logPath, logPath+".old")
		}
		if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			os.Stdout, os.Stderr = f, f
		}
	}
	return false
}

func winInstall(self, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	// Ask any running Potluck to shut down cleanly first (yielding engines/helpers) before taskkill.
	if req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(portUI)+"/api/quit", strings.NewReader("{}")); err == nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Potluck", "1")
		c := &http.Client{Timeout: 2 * time.Second}
		if res, err := c.Do(req); err == nil {
			res.Body.Close()
			time.Sleep(1200 * time.Millisecond)
		}
	}
	// An older Potluck may still be running: stop only other Potluck.exe processes
	// (never our own PID) so the file can be replaced cleanly.
	kill := exec.Command("taskkill", "/IM", "Potluck.exe", "/FI", "PID ne "+strconv.Itoa(os.Getpid()), "/F")
	kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = kill.Run()
	time.Sleep(500 * time.Millisecond)
	data, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	tmp := dest + ".new"
	if err := os.WriteFile(tmp, data, 0o755); err != nil {
		return err
	}
	_ = os.Remove(dest)
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	// Shortcuts in the Start menu and on the desktop.
	start := filepath.Join(os.Getenv("APPDATA"), `Microsoft\Windows\Start Menu\Programs\Potluck.lnk`)
	desk := filepath.Join(os.Getenv("USERPROFILE"), `Desktop\Potluck.lnk`)
	for _, l := range []string{start, desk} {
		ps := fmt.Sprintf(`$s=(New-Object -ComObject WScript.Shell).CreateShortcut('%s');$s.TargetPath='%s';$s.WorkingDirectory='%s';$s.IconLocation='%s,0';$s.Description='Private AI on the computers you already own';$s.Save()`,
			psq(l), psq(dest), psq(filepath.Dir(dest)), psq(dest))
		c := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", ps)
		c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		_ = c.Run()
	}
	// An entry in Settings > Apps, so Potluck can be removed like any other app.
	k, _, err := registry.CreateKey(registry.CURRENT_USER, uninstallKey, registry.SET_VALUE)
	if err == nil {
		_ = k.SetStringValue("DisplayName", "Potluck")
		_ = k.SetStringValue("DisplayVersion", version)
		_ = k.SetStringValue("Publisher", "Potluck")
		_ = k.SetStringValue("DisplayIcon", dest)
		_ = k.SetStringValue("InstallLocation", filepath.Dir(dest))
		_ = k.SetStringValue("UninstallString", `"`+dest+`" uninstall`)
		_ = k.SetDWordValue("NoModify", 1)
		_ = k.SetDWordValue("NoRepair", 1)
		k.Close()
	}
	return nil
}

func psq(s string) string { return strings.ReplaceAll(s, "'", "''") }

func winUninstall() {
	if !winAsk("Remove Potluck?", "Potluck and its shortcuts will be removed. Your models and settings stay in "+defaultDataDir()+" until you delete that folder.") {
		return
	}
	_ = os.Remove(filepath.Join(os.Getenv("APPDATA"), `Microsoft\Windows\Start Menu\Programs\Potluck.lnk`))
	_ = os.Remove(filepath.Join(os.Getenv("USERPROFILE"), `Desktop\Potluck.lnk`))
	_ = registry.DeleteKey(registry.CURRENT_USER, uninstallKey)
	_ = setAutostart(false, "") // no start at login for a program that is gone
	inst := installDir()
	if os.Getenv("LOCALAPPDATA") != "" && inst != "" && !strings.ContainsAny(inst, "\"&|<>^%!\r\n") {
		// The program can't delete itself while it runs: a moment after it quits, cmd does it.
		line := `cmd.exe /C ping -n 4 127.0.0.1 >NUL & rmdir /S /Q "` + inst + `"`
		c := exec.Command("cmd.exe")
		// Detached and out of any job, so it outlives this process and whatever started it.
		c.SysProcAttr = &syscall.SysProcAttr{CmdLine: line, HideWindow: true, CreationFlags: 0x01000000 | 0x00000008}
		if c.Start() != nil { // a job that forbids leaving it: start it plainly instead
			c = exec.Command("cmd.exe")
			c.SysProcAttr = &syscall.SysProcAttr{CmdLine: line, HideWindow: true, CreationFlags: 0x00000008}
			_ = c.Start()
		}
	}
	kill := exec.Command("taskkill", "/IM", "Potluck.exe", "/F")
	kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = kill.Start()
}

var (
	winMu   sync.Mutex
	winOpen bool
	winHWND uintptr
)

func winAPIPost(endpoint string) {
	req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(portUI)+endpoint, strings.NewReader("{}"))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Potluck", "1")
	c := &http.Client{Timeout: 4 * time.Second}
	if res, err := c.Do(req); err == nil {
		res.Body.Close()
	}
}

// winRun puts Potluck's icon by the clock and opens its window.
func winRun(ui string) {
	go func() {
		runtime.LockOSThread()
		systray.Run(func() {
			systray.SetIcon(trayIcon)
			systray.SetTooltip("Potluck")
			statusItem := systray.AddMenuItem("Potluck "+version, "Current status")
			statusItem.Disable()
			systray.AddSeparator()
			openChat := systray.AddMenuItem("Open Chat", "Open Potluck Chat")
			open := systray.AddMenuItem("Open Control Panel", "Show the Potluck window")
			sleepModel := systray.AddMenuItem("Sleep Model", "Free memory now; auto-wakes on next message")
			stopModel := systray.AddMenuItem("Stop Model", "Unload the current model")
			sleepModel.Hide()
			stopModel.Hide()
			systray.AddSeparator()
			autoItem := systray.AddMenuItemCheckbox("Start at Login", "Start Potluck when signing in to Windows", autostartEnabled())
			logsItem := systray.AddMenuItem("Open Logs", "Show Potluck log file in Explorer")
			upd := systray.AddMenuItem("Check for updates", "Look for a newer Potluck")
			systray.AddSeparator()
			quit := systray.AddMenuItem("Quit Potluck", "Stop Potluck on this computer")
			go func() { // live 3s status poll for tooltip & model actions
				client := &http.Client{Timeout: 2 * time.Second}
				for {
					req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(portUI)+"/api/state", nil)
					req.Header.Set("X-Potluck", "1")
					if res, err := client.Do(req); err == nil {
						var st struct {
							Main *struct {
								Nodes []struct {
									Online bool `json:"online"`
								} `json:"nodes"`
								Cluster struct {
									Phase string  `json:"phase"`
									TPS   float64 `json:"tps"`
									Model *struct {
										Title string `json:"title"`
										File  string `json:"file"`
									} `json:"model"`
								} `json:"cluster"`
							} `json:"main"`
						}
						_ = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&st)
						res.Body.Close()
						if st.Main != nil {
							online := 0
							for _, n := range st.Main.Nodes {
								if n.Online {
									online++
								}
							}
							cl := st.Main.Cluster
							title := "Idle"
							if cl.Model != nil {
								title = cl.Model.Title
								if title == "" {
									title = cl.Model.File
								}
							}
							summary := fmt.Sprintf("Potluck: %s (%d/%d online)", title, online, len(st.Main.Nodes))
							if cl.Phase == "running" && cl.TPS > 0 {
								summary = fmt.Sprintf("Potluck: %s (%.1f tok/s, %d/%d)", title, cl.TPS, online, len(st.Main.Nodes))
							}
							statusItem.SetTitle(summary)
							systray.SetTooltip(summary)
							if cl.Phase == "running" {
								sleepModel.Show()
								stopModel.Show()
							} else if cl.Phase == "starting" {
								sleepModel.Hide()
								stopModel.Show()
							} else {
								sleepModel.Hide()
								stopModel.Hide()
							}
						}
					}
					time.Sleep(3 * time.Second)
				}
			}()
			go func() { // once soon after starting, then daily
				time.Sleep(30 * time.Second)
				for {
					if v, _, _, err := winLatest(); err == nil && newerVersion(v, version) {
						upd.SetTitle("Update to Potluck " + v)
					}
					time.Sleep(24 * time.Hour)
				}
			}()
			go func() {
				for {
					select {
					case <-upd.ClickedCh:
						go winUpdate(upd)
					case <-openChat.ClickedCh:
						openBrowser("http://127.0.0.1:" + strconv.Itoa(portChat))
					case <-open.ClickedCh:
						winShow(ui)
					case <-sleepModel.ClickedCh:
						go winAPIPost("/api/sleep")
					case <-stopModel.ClickedCh:
						go winAPIPost("/api/stop")
					case <-autoItem.ClickedCh:
						on := !autoItem.Checked()
						if setAutostart(on, "") == nil {
							if on {
								autoItem.Check()
							} else {
								autoItem.Uncheck()
							}
						}
					case <-logsItem.ClickedCh:
						logPath := filepath.Join(defaultDataDir(), "logs", "potluck-app.log")
						_ = exec.Command("explorer.exe", "/select,"+logPath).Start()
					case <-quit.ClickedCh:
						runQuitHook()
						killAllEngines()
						systray.Quit()
						os.Exit(0)
					}
				}
			}()
		}, nil)
	}()
	// Started at login (autostart_windows.go adds --no-browser): just the icon by the clock.
	for _, a := range os.Args[1:] {
		if a == "--no-browser" || a == "-no-browser" {
			return
		}
	}
	time.Sleep(700 * time.Millisecond)
	winShow(ui)
}

// winShowWait opens Potluck's window synchronously (used when a second instance brings up
// the running daemon's panel) and returns when the window closes so no zombie stays behind.
func winShowWait(ui string) {
	runtime.LockOSThread()
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		AutoFocus: true,
		DataPath:  filepath.Join(defaultDataDir(), "window"),
		WindowOptions: webview2.WindowOptions{
			Title: "Potluck", Width: 1180, Height: 820, IconId: 1, Center: true,
		},
	})
	if w == nil {
		openBrowser(ui)
		return
	}
	winMu.Lock()
	winHWND = uintptr(w.Window())
	winMu.Unlock()
	defer func() {
		winMu.Lock()
		winHWND = 0
		winMu.Unlock()
		w.Destroy()
	}()
	w.Navigate(ui)
	w.Run()
}

// winShow opens Potluck's window (one at a time) or brings the existing window to the front.
func winShow(ui string) {
	winMu.Lock()
	if winOpen {
		hwnd := winHWND
		winMu.Unlock()
		if hwnd != 0 {
			showWindow.Call(hwnd, 9) // SW_RESTORE
			setForegroundWindow.Call(hwnd)
		}
		return
	}
	winOpen = true
	winMu.Unlock()
	go func() {
		defer func() { winMu.Lock(); winOpen = false; winMu.Unlock() }()
		winShowWait(ui)
	}()
}

// winLatest finds the newest release's version, Windows app URL, and SHA256SUMS.txt URL.
func winLatest() (string, string, string, error) {
	var rel struct {
		Tag    string `json:"tag_name"`
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := httpGetJSON("https://api.github.com/repos/Fourcher/potluck/releases/latest", &rel); err != nil {
		return "", "", "", err
	}
	want := "Potluck-windows.exe"
	if runtime.GOARCH == "arm64" {
		want = "Potluck-windows-arm.exe"
	}
	var appURL, sumsURL string
	for _, a := range rel.Assets {
		if a.Name == want {
			appURL = a.URL
		} else if a.Name == "SHA256SUMS.txt" {
			sumsURL = a.URL
		}
	}
	if appURL == "" {
		return strings.TrimPrefix(rel.Tag, "v"), "", "", errors.New("this release has no Windows app")
	}
	return strings.TrimPrefix(rel.Tag, "v"), appURL, sumsURL, nil
}

// newerVersion compares dotted versions (1.10.0 > 1.9.2); anything after a dash is ignored.
func newerVersion(a, b string) bool {
	num := func(v string) []int {
		v, _, _ = strings.Cut(v, "-")
		var out []int
		for _, p := range strings.Split(v, ".") {
			n := 0
			fmt.Sscanf(p, "%d", &n)
			out = append(out, n)
		}
		return out
	}
	x, y := num(a), num(b)
	for i := 0; i < len(x) || i < len(y); i++ {
		p, q := 0, 0
		if i < len(x) {
			p = x[i]
		}
		if i < len(y) {
			q = y[i]
		}
		if p != q {
			return p > q
		}
	}
	return false
}

var winUpdating atomic.Bool

// winUpdate downloads the newest Windows app, checks it against the release's checksums and
// starts it; it installs itself over this one and opens again.
func winUpdate(item *systray.MenuItem) {
	if !winUpdating.CompareAndSwap(false, true) {
		return
	}
	defer winUpdating.Store(false)
	item.SetTitle("Checking for updates…")
	v, u, sumsURL, err := winLatest()
	if err != nil {
		item.SetTitle("Check for updates")
		winMessage("Potluck", "Could not check for updates: "+err.Error())
		return
	}
	if !newerVersion(v, version) {
		item.SetTitle("Check for updates")
		winMessage("Potluck", "You have the newest Potluck ("+version+").")
		return
	}
	if sumsURL == "" {
		item.SetTitle("Update to Potluck " + v)
		winMessage("Potluck", "This release is missing its checksums file, so it was not installed.")
		return
	}
	item.SetTitle("Downloading Potluck " + v + "…")
	client := &http.Client{Timeout: 10 * time.Minute}
	res, err := client.Get(u)
	if err != nil || res.StatusCode != http.StatusOK {
		if res != nil {
			res.Body.Close()
		}
		item.SetTitle("Update to Potluck " + v)
		msg := "unexpected response"
		if err != nil {
			msg = err.Error()
		} else {
			msg = res.Status
		}
		winMessage("Potluck", "The download failed: "+msg)
		return
	}
	tmpFile, err := os.CreateTemp("", "Potluck-update-*.exe")
	if err != nil {
		res.Body.Close()
		item.SetTitle("Update to Potluck " + v)
		winMessage("Potluck", "Could not save the update: "+err.Error())
		return
	}
	tmp := tmpFile.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmp)
		}
	}()
	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(tmpFile, h), io.LimitReader(res.Body, 500<<20))
	res.Body.Close()
	closeErr := tmpFile.Close()
	if copyErr != nil || closeErr != nil {
		item.SetTitle("Update to Potluck " + v)
		winMessage("Potluck", "The download failed before finishing.")
		return
	}
	gotHex := hex.EncodeToString(h.Sum(nil))
	sumClient := &http.Client{Timeout: 30 * time.Second}
	sres, err := sumClient.Get(sumsURL)
	ok := false
	if err == nil {
		if sres.StatusCode == http.StatusOK {
			b, rerr := io.ReadAll(io.LimitReader(sres.Body, 1<<20))
			if rerr == nil {
				wantName := path.Base(u)
				if parsed, perr := url.Parse(u); perr == nil && parsed.Path != "" {
					wantName = path.Base(parsed.Path)
				}
				for _, line := range strings.Split(string(b), "\n") {
					f := strings.Fields(line)
					if len(f) == 2 && strings.TrimPrefix(f[1], "*") == wantName && strings.EqualFold(f[0], gotHex) {
						ok = true
						break
					}
				}
			}
		}
		sres.Body.Close()
	}
	if !ok {
		item.SetTitle("Update to Potluck " + v)
		winMessage("Potluck", "The download did not match its checksum, so it was not installed.")
		return
	}
	// The new program installs itself over this one (taskkill in winInstall ends this process).
	if err := exec.Command(tmp).Start(); err != nil {
		item.SetTitle("Update to Potluck " + v)
		winMessage("Potluck", "Could not start the update: "+err.Error())
		return
	}
	keepTmp = true
}

var (
	user32              = syscall.NewLazyDLL("user32.dll")
	messageBox          = user32.NewProc("MessageBoxW")
	showWindow          = user32.NewProc("ShowWindow")
	setForegroundWindow = user32.NewProc("SetForegroundWindow")
)

func winMessage(title, text string) {
	t, _ := syscall.UTF16PtrFromString(title)
	m, _ := syscall.UTF16PtrFromString(text)
	messageBox.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), 0x40)
}

func winAsk(title, text string) bool {
	if os.Getenv("POTLUCK_ASSUME_YES") != "" { // for scripted removal
		return true
	}
	t, _ := syscall.UTF16PtrFromString(title)
	m, _ := syscall.UTF16PtrFromString(text)
	r, _, _ := messageBox.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), 0x24) // yes/no, question
	return r == 6                                                                               // IDYES
}
