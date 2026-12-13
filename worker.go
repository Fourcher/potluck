package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// JoinToken is what a USB kit or join link carries: where the main computer is, how to
// recognise it, and a secret that lets this computer in without a click.
type JoinToken struct {
	Addrs  []string `json:"addrs"`
	Port   int      `json:"port"`
	FP     string   `json:"fp"`
	Secret string   `json:"secret"`
	Name   string   `json:"name"`
}

// Helper is a computer that lends its memory and processor to a main computer.
type Helper struct {
	a   *Agent
	id  *Identity
	cfg *ConfigStore

	mu     sync.Mutex
	phase  string // searching | pairing | connected | waiting
	code   string
	note   string
	token  *JoinToken
	manual string // address typed by hand
	peer   *Peer
	quiet  map[string]time.Time // addresses whose link went silent, and when
	// lastErr: why the last try to reach the main computer failed, in plain words, and
	// failSince when the tries started failing (zero while connected). set() leaves them be.
	lastErr   string
	failSince time.Time
}

// HelperState is shown on the helper's own page.
type HelperState struct {
	Phase    string `json:"phase"`
	Code     string `json:"code"`
	Note     string `json:"note"`
	MainName string `json:"mainName"`
	MainAddr string `json:"mainAddr"`
	LastErr  string `json:"lastErr,omitempty"` // why the last try to connect failed
	Hint     string `json:"hint,omitempty"`    // what to check after a few minutes of failing
}

// failHintAfter: the hint is shown once the helper has failed to reach its main computer for this long.
const failHintAfter = 3 * time.Minute

func newHelper(a *Agent, id *Identity, cfg *ConfigStore, token *JoinToken) *Helper {
	return &Helper{a: a, id: id, cfg: cfg, token: token, phase: "searching"}
}

func (w *Helper) State() HelperState {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.cfg.Get()
	st := HelperState{Phase: w.phase, Code: w.code, Note: w.note, MainName: c.MainName, MainAddr: c.MainAddr}
	if w.phase != "connected" && w.phase != "pairing" {
		st.LastErr = w.lastErr
		if !w.failSince.IsZero() && time.Since(w.failSince) > failHintAfter {
			st.Hint = "Still no luck after a few minutes. Check that both computers are on the same Wi-Fi or wired network (a guest network keeps them apart), that no VPN is switched on, and that the main computer is awake with Potluck open."
		}
	}
	return st
}

// failed remembers why reaching addr did not work, for the helper's page.
func (w *Helper) failed(addr string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// With a typed address, that one's error is the one worth showing.
	if w.manual != "" && addr != w.manual {
		return
	}
	w.lastErr = "Could not reach " + addr + ": " + plainJoinErr(err)
	if w.failSince.IsZero() {
		w.failSince = time.Now()
	}
}

// plainJoinErr says in plain words why connecting to the main computer failed.
func plainJoinErr(err error) string {
	if errors.Is(err, errDeclined) {
		return "the main computer declined this computer."
	}
	m := strings.ToLower(err.Error())
	switch {
	case strings.Contains(m, "not the main computer this one is paired with"):
		return err.Error() + "."
	case strings.Contains(m, "connection refused"):
		return "nothing answered there. Is Potluck open on the main computer, and is the address right?"
	case strings.Contains(m, "timeout") || strings.Contains(m, "timed out"):
		return "no answer. The main computer may be asleep, on another network, or behind a firewall."
	case strings.Contains(m, "no route to host") || strings.Contains(m, "unreachable") || strings.Contains(m, "host is down"):
		return "this computer has no way to that address from its network."
	case strings.Contains(m, "no such host") || strings.Contains(m, "server misbehaving"):
		return "that name was not found. Try the number address shown on the main computer."
	case strings.Contains(m, "tls") || strings.Contains(m, "eof") || strings.Contains(m, "reset by peer") || strings.Contains(m, "certificate"):
		return "something answered, but not Potluck's connection point. Use the address shown on the main computer under \"Add a computer\"."
	}
	return "it did not answer as expected."
}

// parseMainAddr turns what a person types for the main computer's address into the
// address helpers connect to. People paste the join page's address (http://192.168.1.20:7715),
// the control panel's or chat's, a bare number or name, sometimes with a path: all of these
// mean that computer, reached on the helpers' port.
func parseMainAddr(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndex(s, "@"); i >= 0 {
		s = s[i+1:]
	}
	if s == "" {
		return ""
	}
	link := strconv.Itoa(portLink)
	if net.ParseIP(s) != nil { // a bare address, IPv6 ones included
		return net.JoinHostPort(s, link)
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		return net.JoinHostPort(s[1:len(s)-1], link)
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return net.JoinHostPort(strings.Trim(s, "[]"), link)
	}
	if host == "" {
		return ""
	}
	p, err := strconv.Atoi(port)
	if err != nil || p <= 0 || p > 65535 || p == portJoin || p == portUI || p == portChat || p == portPhone || p == portShare {
		port = link
	}
	return net.JoinHostPort(host, port)
}

func (w *Helper) set(phase, code, note string) {
	w.mu.Lock()
	w.phase, w.code, w.note = phase, code, note
	w.mu.Unlock()
}

// SetManual lets the person type the main computer's address when discovery cannot find it.
func (w *Helper) SetManual(addr string) {
	addr = parseMainAddr(addr)
	// Typing a different main computer's address means "join that one instead": drop the old
	// pairing, or the helper would keep refusing the new main as "not the one I'm paired with".
	if addr != "" {
		c := w.cfg.Get()
		host, _, _ := net.SplitHostPort(addr)
		known := c.MainFP == ""
		for _, a := range append([]string{c.MainAddr}, c.MainAlts...) {
			if h, _, err := net.SplitHostPort(a); (err == nil && h == host) || a == host {
				known = true
			}
		}
		if !known {
			w.cfg.Update(func(c *Config) { c.MainFP, c.MainAddr, c.MainName, c.MainAlts = "", "", "", nil })
		}
	}
	w.mu.Lock()
	w.manual = addr
	w.lastErr, w.failSince = "", time.Time{}
	w.mu.Unlock()
}

// Forget drops the pairing so this computer can join a different main computer.
func (w *Helper) Forget() {
	w.cfg.Update(func(c *Config) { c.MainFP, c.MainAddr, c.MainName, c.MainAlts = "", "", "", nil })
	w.mu.Lock()
	p := w.peer
	w.token = nil
	w.manual = ""
	w.mu.Unlock()
	if p != nil {
		p.Close()
	}
}

// Run keeps this computer connected to its main computer, forever.
func (w *Helper) Run() {
	go w.stayAwake()
	go applyAutostartDefault(w.a.dir)
	for round := 0; ; round++ {
		// First the places we already know about. Only when none of them answers do we go
		// looking on the network.
		known, wantFP, secret := w.candidates()
		connected := w.try(known, wantFP, secret)
		if !connected {
			found := discover(1500*time.Millisecond, wantFP)
			if len(found) == 0 && round%8 == 0 {
				// Firewalls often drop the answer to a broadcast. Knocking on each address of the
				// local network is an ordinary outgoing connection, which they let through.
				found = scanSubnets()
				time.Sleep(2 * time.Second) // let the network settle after the knocking
			}
			connected = w.try(found, wantFP, secret)
		}
		if !connected {
			w.mu.Lock()
			if w.failSince.IsZero() {
				w.failSince = time.Now()
			}
			w.mu.Unlock()
			if w.cfg.Get().MainFP != "" {
				w.set("waiting", "", "Looking for your main computer. Is Potluck open on it?")
			} else {
				w.set("searching", "", "Looking for a main computer on this network.")
			}
			time.Sleep(2 * time.Second)
		}
	}
}

// try connects to the first address that works and stays until that link ends.
func (w *Helper) try(addrs []string, wantFP, secret string) bool {
	for _, addr := range addrs {
		err := w.session(addr, wantFP, secret)
		if err == nil {
			return true
		}
		fmt.Printf("%s could not join %s: %v\n", time.Now().Format("15:04:05"), addr, err)
		w.failed(addr, err)
		if runtime.GOOS == "darwin" && strings.Contains(err.Error(), "no route to host") {
			// macOS answers "no route to host" when its Local Network privacy rule blocks an app.
			w.set("waiting", "", "macOS is keeping Potluck off your home network. Open System Settings, Privacy & Security, Local Network, and switch on Potluck (or Terminal, if you started it from there).")
			time.Sleep(4 * time.Second)
		}
		if errors.Is(err, errDeclined) {
			w.set("waiting", "", "The main computer declined this computer. Trying again in a moment.")
			time.Sleep(10 * time.Second)
		}
	}
	return false
}

var errDeclined = errors.New("declined")

// candidates lists where the main computer might be, best guess first.
func (w *Helper) candidates() (addrs []string, fp, secret string) {
	c := w.cfg.Get()
	w.mu.Lock()
	tok, manual := w.token, w.manual
	w.mu.Unlock()
	fp = c.MainFP
	if manual != "" {
		addrs = append(addrs, manual)
	}
	if tok != nil && (fp == "" || strings.HasPrefix(fp, tok.FP) || strings.HasPrefix(tok.FP, fp)) {
		if fp == "" {
			fp = tok.FP
		}
		secret = tok.Secret
		for _, a := range tok.Addrs {
			addrs = append(addrs, net.JoinHostPort(a, strconv.Itoa(tok.Port)))
		}
	}
	if c.MainAddr != "" {
		addrs = append(addrs, c.MainAddr)
	}
	addrs = append(addrs, c.MainAlts...)
	seen := map[string]bool{}
	var uniq []string
	for _, a := range addrs {
		if !seen[a] {
			seen[a] = true
			uniq = append(uniq, a)
		}
	}
	// A path that recently went silent goes to the back, so the next one gets a turn.
	w.mu.Lock()
	var good, bad []string
	for _, a := range uniq {
		if t, ok := w.quiet[a]; ok && time.Since(t) < 3*time.Minute {
			bad = append(bad, a)
		} else {
			good = append(good, a)
		}
	}
	w.mu.Unlock()
	return append(good, bad...), fp, secret
}

// discover shouts on the local network and collects main computers that answer.
func discover(wait time.Duration, wantFP string) []string {
	pc, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		return nil
	}
	defer pc.Close()
	msg, _ := json.Marshal(beacon{Potluck: "find"})
	targets := []string{"255.255.255.255"}
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if ip4 := ipn.IP.To4(); ip4 != nil && len(ipn.Mask) == 4 {
					b := make(net.IP, 4)
					for k := 0; k < 4; k++ {
						b[k] = ip4[k] | ^ipn.Mask[k]
					}
					targets = append(targets, b.String())
				}
			}
		}
	}
	for _, t := range targets {
		_, _ = pc.WriteTo(msg, &net.UDPAddr{IP: net.ParseIP(t), Port: portLink})
	}
	_ = pc.SetReadDeadline(time.Now().Add(wait))
	var found []string
	buf := make([]byte, 2048)
	seen := map[string]bool{}
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			return found
		}
		var b beacon
		if json.Unmarshal(buf[:n], &b) != nil || b.Potluck != "here" {
			continue
		}
		if b.Port < 1 || b.Port > 65535 {
			continue
		}
		if wantFP != "" && !strings.HasPrefix(b.FP, wantFP) && !strings.HasPrefix(wantFP, b.FP) {
			continue
		}
		ep := net.JoinHostPort(addr.(*net.UDPAddr).IP.String(), strconv.Itoa(b.Port))
		if !seen[ep] {
			seen[ep] = true
			found = append(found, ep)
		}
	}
}

// scanSubnets looks for a computer listening on the Potluck port on this computer's home
// networks (up to 1022 addresses per network).
func scanSubnets() []string {
	var targets []string
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			ones, bits := ipn.Mask.Size()
			if ip4 == nil || bits != 32 || ones < 22 || ones > 30 || !ip4.IsPrivate() {
				continue
			}
			base := uint32(ip4[0])<<24 | uint32(ip4[1])<<16 | uint32(ip4[2])<<8 | uint32(ip4[3])
			mask := uint32(0xffffffff) << (32 - ones)
			for h := uint32(1); h < ^mask; h++ {
				v := base&mask | h
				if v != base {
					targets = append(targets, net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v)).String())
				}
			}
		}
	}
	var mu sync.Mutex
	var found []string
	sem := make(chan struct{}, 24)
	var wg sync.WaitGroup
	for _, t := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(t string) {
			defer wg.Done()
			defer func() { <-sem }()
			addr := net.JoinHostPort(t, strconv.Itoa(portLink))
			c, err := net.DialTimeout("tcp", addr, 400*time.Millisecond)
			if err != nil {
				return
			}
			c.Close()
			mu.Lock()
			found = append(found, addr)
			mu.Unlock()
		}(t)
	}
	wg.Wait()
	return found
}

func (w *Helper) dial(addr, wantFP string) (*tls.Conn, string, error) {
	d := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 20 * time.Second}
	c, err := tls.DialWithDialer(d, "tcp", addr, w.id.tlsConfig())
	if err != nil {
		return nil, "", err
	}
	fp, err := peerFP(c)
	if err != nil {
		c.Close()
		return nil, "", err
	}
	if wantFP != "" && ((len(wantFP) != 32 && len(wantFP) != 64) || !strings.HasPrefix(fp, wantFP)) {
		c.Close()
		return nil, "", fmt.Errorf("the computer at %s is not the main computer this one is paired with", addr)
	}
	return c, fp, nil
}

// session connects to the main computer at addr and serves it until the link drops.
// It returns nil only after a link that was fully established has ended.
func (w *Helper) session(addr, wantFP, secret string) error {
	c, fp, err := w.dial(addr, wantFP)
	if err != nil {
		return err
	}
	info := w.a.Info()
	if err := writeLine(c, Hello{Kind: "control", Name: info.Name, OS: runtime.GOOS, Secret: secret, Version: version}); err != nil {
		c.Close()
		return err
	}
	var rep HelloReply
	if err := readLine(c, &rep, 20*time.Second); err != nil {
		c.Close()
		return err
	}
	if rep.OK && rep.State == "pending" {
		// Not known yet: both screens show the same code; someone clicks Approve on the main computer.
		w.set("pairing", pairCode(fp, w.id.FP), "Waiting for you to approve this computer on "+nonEmpty(rep.Name, "the main computer")+".")
		if err := readLine(c, &rep, 30*time.Minute); err != nil {
			c.Close()
			return err
		}
	}
	if !rep.OK {
		c.Close()
		if rep.Err == "declined" {
			return errDeclined
		}
		return errors.New(rep.Err)
	}
	w.cfg.Update(func(cf *Config) {
		cf.MainFP, cf.MainAddr, cf.MainName = fp, addr, rep.Name
		if len(rep.Addrs) > 0 {
			cf.MainAlts = rep.Addrs
		}
	})
	peer := newPeer(c)
	// Both sides send keepalives every 12s. If the link goes silent past 45s the path is broken
	// (seen between two Macs on the same Wi-Fi): hang up and try its next address.
	var silent atomic.Bool
	go func() {
		for {
			select {
			case <-peer.closed:
				return
			case <-time.After(5 * time.Second):
				if peer.Quiet() > 45*time.Second {
					silent.Store(true)
					fmt.Printf("%s the link to %s went silent, trying another path\n", time.Now().Format("15:04:05"), addr)
					peer.Close()
					return
				}
			}
		}
	}()
	w.a.mu.Lock()
	w.a.dialTunnel = func(to, target string) (net.Conn, error) {
		t, _, err := w.dial(addr, fp)
		if err != nil {
			return nil, err
		}
		if err := writeLine(t, Hello{Kind: "tunnel", To: to, Target: target}); err != nil {
			t.Close()
			return nil, err
		}
		var r HelloReply
		if err := readLine(t, &r, 20*time.Second); err != nil || !r.OK {
			t.Close()
			return nil, errors.New(nonEmpty(r.Err, "tunnel refused"))
		}
		return t, nil
	}
	w.a.introduce = func(to string, port int) ([]string, error) {
		var res struct {
			Addr  string   `json:"addr"`
			Addrs []string `json:"addrs"`
		}
		if err := peer.Call("introduce", map[string]any{"to": to, "port": port, "addrs": localIPv4s()}, &res, 15*time.Second); err != nil {
			return nil, err
		}
		return append([]string{res.Addr}, res.Addrs...), nil
	}
	w.a.notify = peer.Notify
	w.a.mu.Unlock()
	peer.OnReqCtx = func(ctx context.Context, method string, data json.RawMessage) (any, error) {
		if method == "open_tunnel" {
			var in struct{ Session, Target string }
			if err := json.Unmarshal(data, &in); err != nil {
				return nil, err
			}
			port, err := w.a.localPort(in.Target)
			if err != nil {
				return nil, err
			}
			go func() {
				t, _, err := w.dial(addr, fp)
				if err != nil {
					return
				}
				if writeLine(t, Hello{Kind: "accept", Session: in.Session}) != nil {
					t.Close()
					return
				}
				var r HelloReply
				if err := readLine(t, &r, 20*time.Second); err != nil || !r.OK {
					t.Close()
					return
				}
				local, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 5*time.Second)
				if err != nil {
					t.Close()
					return
				}
				pipe(t, local)
			}()
			return nil, nil
		}
		return w.a.HandleContext(ctx, method, data)
	}
	w.mu.Lock()
	w.peer = peer
	w.lastErr, w.failSince = "", time.Time{}
	w.mu.Unlock()
	w.set("connected", "", "")
	peer.Run()
	w.mu.Lock()
	w.peer = nil
	w.mu.Unlock()
	w.a.mu.Lock()
	w.a.notify = nil
	w.a.mu.Unlock()
	if silent.Load() {
		w.mu.Lock()
		if w.quiet == nil {
			w.quiet = map[string]time.Time{}
		}
		w.quiet[addr] = time.Now()
		w.mu.Unlock()
	}
	// The main computer is gone: stop lending memory so this computer is fully yours again.
	w.a.Stop()
	w.set("waiting", "", "Lost the connection to the main computer. Reconnecting.")
	return nil
}

func nonEmpty(s, alt string) string {
	if strings.TrimSpace(s) == "" {
		return alt
	}
	return s
}

// stayAwake keeps this computer from going to sleep by itself while it does work for the
// main computer: holding part of a model, running an engine, or downloading. The screen may
// still turn off. Checked every 30 seconds.
func (w *Helper) stayAwake() {
	for {
		keepAwake(w.busy())
		time.Sleep(30 * time.Second)
	}
}

// busy says whether this computer is doing work that sleep would break.
func (w *Helper) busy() bool {
	a := w.a
	a.mu.Lock()
	rpc, head := a.rpc, a.head
	downloading := a.total > 0 && a.done < a.total
	var aux []*proc
	for _, e := range a.aux {
		if e != nil {
			aux = append(aux, e.proc)
		}
	}
	a.mu.Unlock()
	if downloading || rpc.Running() || head.Running() {
		return true
	}
	for _, p := range aux {
		if p.Running() {
			return true
		}
	}
	return false
}
