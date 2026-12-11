package main

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const macFirewall = "/usr/libexec/ApplicationFirewall/socketfilterfw"

// firewallState says whether this computer's firewall lets other computers reach Potluck:
// "ok", "blocked", "public" (Windows treats the network as public, where Potluck's rule
// does not apply), "command:<what to type>" (a Linux firewall that is on; the page shows
// the command that opens Potluck's ports) or "unknown". Only the main computer needs this;
// helpers connect outwards.
func firewallState() string {
	exe, _ := os.Executable()
	switch runtime.GOOS {
	case "darwin":
		if !strings.Contains(run(3*time.Second, macFirewall, "--getglobalstate"), "enabled") {
			return "ok"
		}
		// The firewall silently drops connections to apps that are not on its allow list
		// (and its own "is this app blocked?" answer says "permitted" for unlisted apps).
		list := run(4*time.Second, macFirewall, "--listapps")
		if i := strings.Index(list, exe); i >= 0 {
			rest := list[i+len(exe):]
			if len(rest) > 80 {
				rest = rest[:80]
			}
			if strings.Contains(rest, "Allow") {
				return "ok"
			}
		}
		return "blocked"
	case "windows":
		// The rule covers home and work networks. On a network Windows calls public, the
		// firewall keeps every other computer out whatever the rule says.
		if windowsPublicNetwork() {
			return "public"
		}
		// Windows blocks incoming connections to a program until a rule allows it. The rule
		// this app adds is named Potluck and covers this exact program file.
		out := run(8*time.Second, "netsh", "advfirewall", "firewall", "show", "rule", "name=Potluck", "verbose")
		if strings.Contains(strings.ToLower(out), strings.ToLower(exe)) {
			return "ok"
		}
		if strings.Contains(run(8*time.Second, "netsh", "advfirewall", "show", "currentprofile", "state"), "ON") {
			return "blocked"
		}
		return "ok"
	case "linux":
		if cmd := linuxFirewallCommand(); cmd != "" {
			return "command:" + cmd
		}
		return "ok"
	}
	return "unknown"
}

var netCat struct {
	mu     sync.Mutex
	at     time.Time
	public bool
}

// windowsPublicNetwork: the network other computers reach this one on (the one holding the
// address the page shows for joining) is marked Public, and the firewall is on for public
// networks. Other adapters (a VPN, WSL, Hyper-V, Docker) often say Public and don't matter.
// Checked at most once a minute (PowerShell is slow to start).
func windowsPublicNetwork() bool {
	netCat.mu.Lock()
	defer netCat.mu.Unlock()
	if time.Since(netCat.at) < time.Minute {
		return netCat.public
	}
	netCat.at = time.Now()
	netCat.public = false
	ips := localIPs()
	if len(ips) == 0 || net.ParseIP(ips[0]) == nil {
		return false
	}
	ps := "$i = (Get-NetIPAddress -IPAddress '" + ips[0] + "' -ErrorAction SilentlyContinue | Select-Object -First 1).InterfaceIndex; " +
		"if ($i) { (Get-NetConnectionProfile -InterfaceIndex $i -ErrorAction SilentlyContinue).NetworkCategory.ToString() }; " +
		"(Get-NetFirewallProfile -Name Public).Enabled.ToString()"
	out := strings.Fields(run(8*time.Second, "powershell", "-NoProfile", "-NonInteractive", "-Command", ps))
	// The first word is the network's category and the last whether the public firewall is on.
	netCat.public = len(out) >= 2 && strings.EqualFold(out[0], "Public") && strings.EqualFold(out[len(out)-1], "True")
	return netCat.public
}

// mainPorts: what other computers reach on the main computer: the join page, the helpers'
// link (and its discovery), paired phones and shared devices.
func mainPorts() (tcp []int, udp []int) {
	return []int{portJoin, portLink, portPhone, portShare}, []int{portLink}
}

// ufwOpens: ufw's saved rules let port in (a rule for it alone, --dport, or in a list,
// --dports, as the command above writes).
func ufwOpens(rules string, port int) bool {
	want := strconv.Itoa(port)
	f := strings.Fields(rules)
	for i := 0; i+1 < len(f); i++ {
		if f[i] != "--dport" && f[i] != "--dports" {
			continue
		}
		for _, p := range strings.Split(f[i+1], ",") {
			if p == want {
				return true
			}
		}
	}
	return false
}

// linuxFirewallCommand: when ufw or firewalld is on and does not already let Potluck in,
// the exact command that does, else "".
func linuxFirewallCommand() string {
	tcp, udp := mainPorts()
	if b, err := os.ReadFile("/etc/ufw/ufw.conf"); err == nil && strings.Contains(strings.ReplaceAll(string(b), " ", ""), "ENABLED=yes") {
		// Its rules can only be read with administrator rights; when they can be read here
		// and already open the helpers' port, nothing to do.
		if r, err := os.ReadFile("/etc/ufw/user.rules"); err == nil && ufwOpens(string(r), portLink) {
			return ""
		}
		var t []string
		for _, p := range tcp {
			t = append(t, strconv.Itoa(p))
		}
		cmd := "sudo ufw allow " + strings.Join(t, ",") + "/tcp"
		for _, p := range udp {
			cmd += " && sudo ufw allow " + strconv.Itoa(p) + "/udp"
		}
		return cmd
	}
	if _, err := exec.LookPath("firewall-cmd"); err == nil && strings.Contains(run(4*time.Second, "firewall-cmd", "--state"), "running") {
		if strings.Contains(run(4*time.Second, "firewall-cmd", "--query-port", strconv.Itoa(portLink)+"/tcp"), "yes") {
			return ""
		}
		cmd := "sudo firewall-cmd --permanent"
		for _, p := range tcp {
			cmd += " --add-port=" + strconv.Itoa(p) + "/tcp"
		}
		for _, p := range udp {
			cmd += " --add-port=" + strconv.Itoa(p) + "/udp"
		}
		return cmd + " && sudo firewall-cmd --reload"
	}
	return ""
}

// allowThroughFirewall asks the operating system, with its own password or permission
// dialog, to let other computers connect to Potluck.
func allowThroughFirewall() error {
	exe, _ := os.Executable()
	switch runtime.GOOS {
	case "darwin":
		q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
		sh := macFirewall + " --add " + q(exe) + " && " + macFirewall + " --unblockapp " + q(exe)
		script := `do shell script "` + strings.ReplaceAll(strings.ReplaceAll(sh, `\`, `\\`), `"`, `\"`) +
			`" with prompt "Potluck needs your permission so your other computers can connect to this one." with administrator privileges`
		out, err := exec.Command("osascript", "-e", script).CombinedOutput()
		if err != nil {
			if strings.Contains(string(out), "-128") {
				return errors.New("you cancelled the password dialog")
			}
			return errors.New("macOS did not allow it: " + strings.TrimSpace(string(out)))
		}
		return nil
	case "windows":
		if windowsPublicNetwork() {
			// The rule can't help on a public network: open the settings where it can be
			// marked private instead.
			if err := exec.Command("explorer.exe", "ms-settings:network").Start(); err != nil {
				return errors.New("open Settings, then Network & internet, and set this network to Private")
			}
			return nil
		}
		// Home and work networks only: on a network Windows calls Public, helpers stay out.
		// Invoke netsh.exe directly via PowerShell without cmd.exe shell parsing so metacharacters
		// in exe cannot inject commands.
		qExe := strings.ReplaceAll(exe, "'", "''")
		ps := `$exe = '` + qExe + `'; ` +
			`$del = @('advfirewall','firewall','delete','rule','name=Potluck'); ` +
			`$add = @('advfirewall','firewall','add','rule','name=Potluck','dir=in','action=allow','enable=yes','profile=private,domain',"program=$exe"); ` +
			`$p1 = Start-Process -FilePath netsh.exe -ArgumentList $del -Verb RunAs -WindowStyle Hidden -Wait -PassThru; ` +
			`$p2 = Start-Process -FilePath netsh.exe -ArgumentList $add -Verb RunAs -WindowStyle Hidden -Wait -PassThru; ` +
			`if ($p2.ExitCode -ne 0) { exit $p2.ExitCode }`
		cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", ps)
		hideWindow(cmd)
		if out, err := cmd.CombinedOutput(); err != nil {
			return errors.New("Windows did not allow it: " + strings.TrimSpace(string(out)))
		}
		return nil
	}
	if runtime.GOOS == "linux" {
		if cmd := linuxFirewallCommand(); cmd != "" {
			return errors.New("open Potluck's ports by typing this in a terminal on this computer: " + cmd)
		}
	}
	tcp, udp := mainPorts()
	return errors.New("on this system, open ports " + strconv.Itoa(tcp[0]) + " and " + strconv.Itoa(tcp[1]) + " (and " + strconv.Itoa(udp[0]) + " for finding each other) in your firewall by hand")
}
