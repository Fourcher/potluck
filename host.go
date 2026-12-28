package main

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	portUI    = 7716 // this computer only: the control panel
	portLink  = 7717 // helpers connect here (encrypted), and discovery (UDP)
	portJoin  = 7715 // "add a computer" web page for the local network
	portChat  = 7720 // this computer only: chat page and OpenAI-compatible API of the running model
	portPhone = 7721 // paired phones (encrypted, with a key per phone); only while one is paired
	portShare = 7722 // other devices and apps, with the share key; only while sharing is on
)

// engineTag is the llama.cpp release every computer installs. b12728 (2026-11-25) over b12608:
// Inkling 2's tokenizer fixed (ignore_merges: code such as "kwargs" was split into the wrong
// pieces), its tool-call parser rewritten, NVFP4 files run with their scales, prompt reading
// faster, DSpark drafts supported. Measured on LLMOS: same writing speed (5.9 words/s).
const engineTag = "b12728"

// engineDigests are the SHA-256 sums of the engine files Potluck installs, for engineTag.
// Each was checked on 2026-11-26 against llama.cpp's signed build record (GitHub artifact
// attestation from its own release-publish workflow, `gh attestation verify --repo
// ggml-org/llama.cpp`), so they are the files llama.cpp's own build made. Kept here, a file
// changed on GitHub later is refused rather than trusted because GitHub lists its new sum.
// Update them with engineTag.
var engineDigests = map[string]string{
	"llama-b12728-bin-macos-arm64.tar.gz":       "001140842db7fa5253e57f891c14db5377937faf07d955a2646b471df0e7d9bd",
	"llama-b12728-bin-macos-x64.tar.gz":         "817b0faa91432ff32ccd6895a7b11a19f0d6ee57d3800c75e93c7d78265c1a9d",
	"llama-b12728-bin-ubuntu-arm64.tar.gz":      "fd00c6490374e11509e22feebfeb3e576662736a18c1ce56b190e388c2e7b003",
	"llama-b12728-bin-ubuntu-x64.tar.gz":        "7c8d787ff15384423d6742a42fad8e7e453d61b94a9c4cd85296e800d538b178",
	"llama-b12728-bin-ubuntu-vulkan-x64.tar.gz": "99b1a7a54829fa53964c5db6ab34c5f9a7734fb8029506e55bf3d04e24ba4979",
	"llama-b12728-bin-win-cpu-arm64.zip":        "c4babfa1a8ba38b7a86f3719c7254cf15b918eca81179b1a0c76a23779d3985a",
	"llama-b12728-bin-win-cpu-x64.zip":          "a8ace09d44bb10e2617268c55c3f2db0e0adeedd9c1ba722969920665a3ae698",
	"llama-b12728-bin-win-vulkan-x64.zip":       "d95e91824e3efc5a0de2746ba09a99700e9b81e741573e0b7ffbe404e500257d",
	"llama-b12728-bin-win-cuda-12.4-x64.zip":    "85b6e332ed7b40fd7a240ac7f32c4f1a29e9ddf6b52853925a215fda23ef24b3",
	"cudart-llama-bin-win-cuda-12.4-x64.zip":    "8c79a9b226de4b3cacfd1f83d24f962d0773be79f1e7b75c6af4ded7e32ae1d6",
}

// For trying a build next to a Potluck that is already running: POTLUCK_PORT_OFFSET=100
// moves every port up by 100. Computers only find each other with the same offset.
func init() {
	if n, err := strconv.Atoi(os.Getenv("POTLUCK_PORT_OFFSET")); err == nil && n > 0 && n < 20000 {
		portUI, portLink, portJoin, portChat, portPhone, portShare = portUI+n, portLink+n, portJoin+n, portChat+n, portPhone+n, portShare+n
	}
}

// Node is one computer as the main computer sees it.
type Node struct {
	Info      NodeInfo `json:"info"`
	Online    bool     `json:"online"`
	IsMain    bool     `json:"isMain"`
	Status    string   `json:"status"`
	Done      int64    `json:"done"`
	Total     int64    `json:"total"`
	Role      string   `json:"role"` // head | worker | "" while a model runs
	Held      int64    `json:"held"` // bytes of the running model on this computer
	Offer     int64    `json:"offer"`
	Active    bool     `json:"active"`   // allowed to work right now (switch + schedule)
	NoGPU     bool     `json:"noGPU"`    // its engine found no graphics card it can use after all
	Prepared  bool     `json:"prepared"` // its engine is installed and has said which card it can use (prepareNode)
	preparing bool
	// PrepareErr: why getting its engine ready failed last time; tried again after a wait
	// that grows with each failure (each try may download the engine again).
	PrepareErr string `json:"prepareErr,omitempty"`
	prepFails  int
	prepNext   time.Time
	LastSeen   time.Time `json:"lastSeen"`
	// LinkMs is the average round trip to this computer over the last couple of minutes,
	// jitter included. 0 until measured. LinkUs stores microsecond precision for link-tier checks.
	LinkMs        float64 `json:"linkMs"`
	LinkUs        int64   `json:"linkUs,omitempty"`
	LinkTier      string  `json:"linkTier,omitempty"` // cabled | lan | wifi | tailscale | wan
	MemGBs        float64 `json:"memGBs,omitempty"`   // measured memory read bandwidth from Profile
	LinkMode      string  `json:"linkMode,omitempty"` // direct | relay
	DisconnectWhy string  `json:"disconnectWhy,omitempty"`
	rtts          []float64
	peer          *Peer
	refreshing    bool
}

// Pending is a computer that asked to join and waits for a click.
type Pending struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	OS     string `json:"os"`
	Addr   string `json:"addr"`
	Code   string `json:"code"`
	decide chan bool
}

// Step is one line of the start-up checklist.
type Step struct {
	Text  string `json:"text"`
	State string `json:"state"` // todo | doing | done | failed
}

type RuntimeSummary struct {
	Ctx       int    `json:"ctx,omitempty"`
	KVKeyQ8   bool   `json:"kvKeyQ8,omitempty"`
	KVValQ8   bool   `json:"kvValQ8,omitempty"`
	OpOffload bool   `json:"opOffload,omitempty"`
	MTP       bool   `json:"mtp,omitempty"`
	Vision    bool   `json:"vision,omitempty"`
	Stream    bool   `json:"stream,omitempty"`
	Magnitude bool   `json:"magnitude,omitempty"`
	MLX       bool   `json:"mlx,omitempty"`
	SplitMode string `json:"splitMode,omitempty"`
}

// ClusterState is the running (or starting) model.
type ClusterState struct {
	Phase   string          `json:"phase"` // idle | starting | running | stopping | error
	Model   *ModelRef       `json:"model"`
	Steps   []Step          `json:"steps"`
	Plan    *Plan           `json:"plan"`
	Runtime *RuntimeSummary `json:"runtime,omitempty"`
	Error   string          `json:"error"`
	Head    string          `json:"head"`
	Since   time.Time       `json:"since"`
	TPS     float64         `json:"tps"`
	PTPS    float64         `json:"ptps"`
	Testing bool            `json:"testing"`
	Reply   string          `json:"reply"`
}

// Host is the main computer.
type Host struct {
	a   *Agent
	id  *Identity
	cfg *ConfigStore

	// Locks, in the only order they may be taken: h.mu, then h.helperMu (the planner holds
	// h.mu and reads the helper's reservation). Never take h.mu while holding helperMu, never
	// take the agent's a.mu while holding either, and never make a network call (h.call, a
	// tunnel) while holding any of them. TestLockOrder exercises the paths that share them.
	mu             sync.Mutex
	nodes          map[string]*Node
	sessOnce       sync.Once
	sess           *sessionStore        // agent sessions (sessions.go)
	pushErr        string               // the last problem sending a phone alert
	pushTestAnswer string               // what the phone answered to the last test alert
	vision         bool                 // the running model can see images
	waking         bool                 // a resting model is being loaded again (wake)
	guardWhy       string               // why the guard stopped the model, shown instead of "stopped"
	guardSeen      map[string]time.Time // each computer's last guard event acted on
	pending        map[string]*Pending
	tunnels        map[string]chan net.Conn
	cluster        ClusterState
	cancel         context.CancelFunc
	releaseTag     string
	release        map[string]Asset // engine release assets by name

	chatSrv  *http.Server
	lastCtx  int
	lastSolo string
	lastInfo *ModelInfo
	paused   *ModelRef // a model waiting for enough computers to be available again
	// pausedInfo, pausedCtx: that model's own blueprint and size, for deciding when it fits
	// again (lastInfo and lastCtx belong to whatever ran since).
	pausedInfo *ModelInfo
	pausedCtx  int
	pauseWhy   string
	// retry: a model the watcher restarted whose start failed for a passing reason (seen: the
	// main computer's name lookups failing for a minute, which left a 12-hour task run with no
	// model). It is tried again, waiting longer each time, until it runs or someone starts or
	// stops a model. The guard's out-of-memory stops are never retried.
	retry     *ModelRef
	retryCtx  int
	retryAt   time.Time
	retryWait time.Duration
	// infoCache: each model's blueprint as first read, by address and checksum, so a restart
	// does not need the internet.
	infoCache map[string]ModelInfo
	dlMu      sync.Mutex
	downloads map[string]*DownloadJob
	stale     bool // limits changed on a computer that is part of the running model

	lastUse    time.Time // the last request to the model
	asleep     *ModelRef // let go after being unused for a while; the next request loads it
	asleepCtx  int
	asleepSolo string

	chatAPI    http.Handler // the chat address's handler, which phones reach through phoneHandler
	pairSecret string       // the one-time secret in the pairing code that is showing
	pairUntil  time.Time
	phoneSeen  map[string]time.Time
	phoneMu    sync.Mutex
	phoneSrvs  map[string]*http.Server // by address
	helperMu   sync.Mutex
	helper     helperState            // the Potluck helper (helper.go)
	helperGen  int                    // which setup run is current; bumped by stop and restart
	crew       map[string]*CrewMember // extra models on other computers (crew.go), under mu
	// startGen numbers each start (and each stop); a start's progress and cleanup only touch
	// the cluster while its number is current. startDone closes when that start's work ends.
	inflight  atomic.Int64 // model requests being answered or waiting their turn (chat.go)
	mqueue    *modelQueue  // FIFO queue for main model requests (queue.go), under mu
	startGen  int
	startDone chan struct{}
	yielded   bool // set by Yield() so crewKeep/helperLoop stay off until explicitly resumed
	shareMu   sync.Mutex
	shareSrvs map[string]*http.Server // by address
}

func newHost(a *Agent, id *Identity, cfg *ConfigStore) *Host {
	h := &Host{a: a, id: id, cfg: cfg, nodes: map[string]*Node{}, pending: map[string]*Pending{}, tunnels: map[string]chan net.Conn{}}
	h.cluster.Phase = "idle"
	cfg.Update(func(c *Config) {
		if c.JoinSecret == "" {
			c.JoinSecret = randomHex(16)
		}
		// The engine version follows the program: a new Potluck brings the engine it was
		// tested with (b12728 for Inkling 2 models), and every computer installs the same one.
		c.EngineTag = engineTag
	})
	setHFKey(cfg.Get().HFKey)
	setThinkBackstop(cfg.Get().ThinkBudget)
	self := &Node{Info: a.Info(), Online: true, IsMain: true}
	h.nodes[id.FP] = self
	a.dialTunnel = h.openTunnel
	a.introduce = func(to string, port int) ([]string, error) { return h.introduce(id.FP, to, port, localIPv4s()) }
	a.notify = func(method string, data any) {
		if p, ok := data.(ProgressNote); ok {
			h.setProgress(id.FP, p)
		}
	}
	return h
}

func (h *Host) setProgress(id string, p ProgressNote) {
	h.mu.Lock()
	if n := h.nodes[id]; n != nil {
		n.Status, n.Done, n.Total = p.Msg, p.Done, p.Total
	}
	h.mu.Unlock()
}

// Run starts the network side of the main computer.
func (h *Host) Run() error {
	ln, err := tls.Listen("tcp", ":"+strconv.Itoa(portLink), h.id.tlsConfig())
	if err != nil {
		return fmt.Errorf("could not open port %d: %w", portLink, err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go h.serveConn(c.(*tls.Conn))
		}
	}()
	go h.discoveryLoop()
	go h.inventoryLoop()
	go h.serveJoinPage()
	go h.watchLoop()
	go h.guardWatch()
	go h.idleLoop()
	h.applyShare()
	go h.phoneLoop()
	go h.shareLoop()
	go h.helperLoop()
	go h.crewWatch()
	go h.crewKeep()
	go h.sessionStore().resumeInterrupted() // tasks cut off by a restart carry on
	go h.sessionStore().scheduleLoop()      // scheduled tasks (schedules.go)
	return nil
}

func (h *Host) trusted(fp string) bool {
	_, ok := h.cfg.Get().Trusted[fp]
	return ok
}

func (h *Host) serveConn(c *tls.Conn) {
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	if err := c.Handshake(); err != nil {
		c.Close()
		return
	}
	fp, err := peerFP(c)
	if err != nil {
		c.Close()
		return
	}
	var hello Hello
	if err := readLine(c, &hello, 15*time.Second); err != nil {
		c.Close()
		return
	}
	_ = c.SetDeadline(time.Time{})
	switch hello.Kind {
	case "control":
		h.serveControl(c, fp, hello)
	case "tunnel":
		if !h.trusted(fp) {
			_ = writeLine(c, HelloReply{Err: "not paired"})
			c.Close()
			return
		}
		t, err := h.openTunnel(hello.To, hello.Target)
		if err != nil {
			_ = writeLine(c, HelloReply{Err: err.Error()})
			c.Close()
			return
		}
		if writeLine(c, HelloReply{OK: true}) != nil {
			c.Close()
			t.Close()
			return
		}
		pipe(c, t)
	case "accept":
		if !h.trusted(fp) {
			c.Close()
			return
		}
		h.mu.Lock()
		ch := h.tunnels[hello.Session]
		delete(h.tunnels, hello.Session)
		h.mu.Unlock()
		if ch == nil || writeLine(c, HelloReply{OK: true}) != nil {
			c.Close()
			return
		}
		select {
		case ch <- c:
		case <-time.After(5 * time.Second):
			c.Close()
		}
	default:
		c.Close()
	}
}

func (h *Host) serveControl(c *tls.Conn, fp string, hello Hello) {
	cfg := h.cfg.Get()
	name := strings.TrimSpace(hello.Name)
	if name == "" {
		name = "Computer " + fp[:4]
	}
	ok := h.trusted(fp)
	if !ok && hello.Secret != "" && cfg.JoinSecret != "" && subtle.ConstantTimeCompare([]byte(hello.Secret), []byte(cfg.JoinSecret)) == 1 {
		ok = true // came with a USB kit or join link made on this computer
	}
	if !ok {
		// Unknown computer on the network: show it in the control panel and wait for a click.
		p := &Pending{ID: fp, Name: name, OS: hello.OS, Addr: c.RemoteAddr().String(), Code: pairCode(h.id.FP, fp), decide: make(chan bool, 1)}
		h.mu.Lock()
		if old := h.pending[fp]; old != nil {
			select { // never wait while holding the lock: an answer may already be queued
			case old.decide <- false:
			default:
			}
		}
		h.pending[fp] = p
		h.mu.Unlock()
		if writeLine(c, HelloReply{OK: true, State: "pending", Code: p.Code, Name: cfg.Name}) != nil {
			h.mu.Lock()
			if h.pending[fp] == p {
				delete(h.pending, fp)
			}
			h.mu.Unlock()
			c.Close()
			return
		}
		// Wait for the click. (No reading from the connection meanwhile: a read that times out
		// can leave an encrypted connection unusable.) If the other computer gives up and asks
		// again, its new request replaces this one.
		var yes bool
		select {
		case yes = <-p.decide:
		case <-time.After(20 * time.Minute):
		}
		h.mu.Lock()
		if h.pending[fp] == p {
			delete(h.pending, fp)
		}
		h.mu.Unlock()
		if !yes {
			_ = writeLine(c, HelloReply{Err: "declined"})
			c.Close()
			return
		}
	}
	h.cfg.Update(func(c *Config) { c.Trusted[fp] = name })
	var addrs []string
	for _, ip := range localIPs() {
		addrs = append(addrs, net.JoinHostPort(ip, strconv.Itoa(portLink)))
	}
	if writeLine(c, HelloReply{OK: true, State: "paired", Name: h.selfName(), Addrs: addrs}) != nil {
		c.Close()
		return
	}
	peer := newPeer(c)
	peer.OnEvt = func(method string, data json.RawMessage) {
		if method == "progress" {
			var p ProgressNote
			if json.Unmarshal(data, &p) == nil {
				h.setProgress(fp, p)
			}
		}
	}
	peer.OnReq = func(method string, data json.RawMessage) (any, error) {
		if method == "introduce" {
			var in struct {
				To    string   `json:"to"`
				Port  int      `json:"port"`
				Addrs []string `json:"addrs"`
			}
			if err := json.Unmarshal(data, &in); err != nil {
				return nil, err
			}
			addrs, err := h.introduce(fp, in.To, in.Port, in.Addrs)
			if err != nil {
				return nil, err
			}
			return map[string]any{"addr": addrs[0], "addrs": addrs[1:]}, nil
		}
		return nil, errors.New("unknown request")
	}
	h.mu.Lock()
	n := h.nodes[fp]
	if n == nil {
		n = &Node{}
		h.nodes[fp] = n
	}
	if n.peer != nil {
		n.peer.Close()
	}
	n.peer, n.Online, n.LastSeen = peer, true, time.Now()
	n.NoGPU, n.rtts, n.LinkMs, n.LinkUs, n.LinkTier, n.LinkMode, n.DisconnectWhy = false, nil, 0, 0, "", "", ""
	if n.Info.ID == "" {
		n.Info = NodeInfo{ID: fp, Name: name, OS: hello.OS, Version: hello.Version}
	} else if hello.Version != "" {
		n.Info.Version = hello.Version
	}
	h.mu.Unlock()
	go h.refreshNode(fp)
	peer.Run()
	h.mu.Lock()
	if n.peer == peer {
		n.peer, n.Online = nil, false
		n.Status = ""
		n.LinkMode = ""
		if time.Since(n.LastSeen) > 40*time.Second {
			n.DisconnectWhy = "link went silent (network drop or machine asleep)"
		} else {
			n.DisconnectWhy = "connection closed"
		}
	}
	h.mu.Unlock()
}

func (h *Host) selfName() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.nodes[h.id.FP].Info.Name
}

// call runs a request on a node: directly for this computer, over the link for helpers.
func (h *Host) call(id, method string, in, out any, timeout time.Duration) error {
	return h.callCtx(context.Background(), id, method, in, out, timeout)
}

func (h *Host) callCtx(ctx context.Context, id, method string, in, out any, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	n := h.nodes[id]
	var peer *Peer
	var name string
	if n != nil {
		peer = n.peer
		name = n.Info.Name
	}
	h.mu.Unlock()
	if n == nil {
		return errors.New("unknown computer")
	}
	if id == h.id.FP {
		var raw json.RawMessage
		if in != nil {
			raw, _ = json.Marshal(in)
		}
		res, err := h.a.HandleContext(ctx, method, raw)
		if err != nil {
			return err
		}
		if out != nil && res != nil {
			b, _ := json.Marshal(res)
			return json.Unmarshal(b, out)
		}
		return nil
	}
	if peer == nil {
		return fmt.Errorf("%s is not connected", name)
	}
	return peer.CallContext(ctx, method, in, out, timeout)
}

func (h *Host) refreshNode(id string) {
	h.mu.Lock()
	n := h.nodes[id]
	if n == nil || n.refreshing {
		h.mu.Unlock()
		return
	}
	n.refreshing = true
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		if n := h.nodes[id]; n != nil {
			n.refreshing = false
		}
		h.mu.Unlock()
	}()
	if id != h.id.FP {
		// Time a request that costs the helper nothing: that is the connection alone.
		t := time.Now()
		if h.call(id, "ping", nil, nil, 5*time.Second) == nil {
			us := time.Since(t).Microseconds()
			ms := float64(us) / 1000
			cabledIPs := localCabledIPs()
			h.mu.Lock()
			if n := h.nodes[id]; n != nil {
				n.rtts = append(n.rtts, ms)
				if len(n.rtts) > 20 {
					n.rtts = n.rtts[len(n.rtts)-20:]
				}
				var sum float64
				for _, v := range n.rtts {
					sum += v
				}
				n.LinkMs = sum / float64(len(n.rtts))
				n.LinkUs = int64(math.Round(n.LinkMs * 1000))
				remoteAddr, localHost := "", ""
				if n.peer != nil && n.peer.c != nil {
					remoteAddr = n.peer.c.RemoteAddr().String()
					localHost = addrHost(n.peer.c.LocalAddr())
				}
				n.LinkTier = classifyLinkTier(n.LinkUs, cabledIPs[localHost], remoteAddr)
			}
			h.mu.Unlock()
		}
	}
	var info NodeInfo
	if err := h.call(id, "inventory", nil, &info, 15*time.Second); err != nil {
		// This doubles as the heartbeat. A helper that has said nothing for a while is cut
		// loose so it can come back over another path.
		h.mu.Lock()
		var peer *Peer
		if n := h.nodes[id]; n != nil {
			peer = n.peer
		}
		h.mu.Unlock()
		if peer != nil && peer.Quiet() > 45*time.Second {
			peer.Close()
		}
		return
	}
	h.mu.Lock()
	prep := false
	if n := h.nodes[id]; n != nil {
		info.ID = id
		n.Info, n.LastSeen = info, time.Now()
		if !n.Prepared && !n.preparing && n.Online && info.Limits.ActiveNow(time.Now()) && time.Now().After(n.prepNext) {
			n.preparing, prep = true, true
		}
	}
	h.mu.Unlock()
	if prep {
		go h.prepareNode(id)
	}
}

// prepareNode installs the AI engine on a computer that lends, as soon as it does, and learns
// whether the engine can use its graphics card. Plans then count the card only if it works,
// instead of finding out halfway through starting a model and planning again; and the first
// start is quicker.
func (h *Host) prepareNode(id string) {
	defer func() {
		h.mu.Lock()
		if n := h.nodes[id]; n != nil {
			n.preparing = false
		}
		h.mu.Unlock()
	}()
	h.mu.Lock()
	n := h.nodes[id]
	if n == nil {
		h.mu.Unlock()
		return
	}
	ni := n.Info
	single := h.cfg != nil && h.cfg.Get().Single
	h.mu.Unlock()
	failed := func(err error) {
		h.mu.Lock()
		if n := h.nodes[id]; n != nil {
			n.PrepareErr = err.Error()
			n.prepFails++
			n.prepNext = time.Now().Add(min(time.Minute<<min(n.prepFails-1, 6), time.Hour))
		}
		h.mu.Unlock()
	}
	spec, err := h.runtimeSpec(ni, true)
	if err != nil {
		failed(err)
		return
	}
	spec.Solo, spec.For = single, "aux:prepare" // alone: an engine already on the computer will do
	var res struct {
		GPUDevice string `json:"gpuDevice"`
	}
	if err := h.call(id, "ensure_runtime", spec, &res, 2*time.Hour); err != nil {
		failed(err)
		return
	}
	h.mu.Lock()
	if n := h.nodes[id]; n != nil {
		n.Prepared = true
		n.NoGPU = twoDev(ni) && res.GPUDevice == ""
		n.PrepareErr, n.prepFails, n.prepNext = "", 0, time.Time{}
	}
	h.mu.Unlock()
}

func (h *Host) inventoryLoop() {
	for {
		h.mu.Lock()
		var ids []string
		for id, n := range h.nodes {
			if n.Online {
				ids = append(ids, id)
			}
		}
		running := h.cluster.Phase == "running"
		h.mu.Unlock()
		for _, id := range ids {
			go h.refreshNode(id)
		}
		// While a model runs, every check reads each computer's hardware (nvidia-smi and the
		// like) on processors busy writing the answer: half a minute is fresh enough then.
		if running {
			time.Sleep(30 * time.Second)
		} else {
			time.Sleep(6 * time.Second)
		}
	}
}

// openTunnel returns a byte stream to a program on another computer ("rpc" = its helper
// engine, "api" = the model's chat/API port on the head).
func (h *Host) openTunnel(to, target string) (net.Conn, error) {
	if to == h.id.FP {
		port, err := h.a.localPort(target)
		if err != nil {
			return nil, err
		}
		return net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 5*time.Second)
	}
	session := randomHex(12)
	ch := make(chan net.Conn)
	h.mu.Lock()
	h.tunnels[session] = ch
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.tunnels, session); h.mu.Unlock() }()
	if err := h.call(to, "open_tunnel", map[string]string{"session": session, "target": target}, nil, 15*time.Second); err != nil {
		return nil, err
	}
	select {
	case c := <-ch:
		return c, nil
	case <-time.After(15 * time.Second):
		return nil, errors.New("the other computer did not connect back")
	}
}

// introduce brings two paired computers together for a direct link. "from" will connect
// from the given UDP port; the answer lists the addresses "to" can be reached at. Each side
// learns the other's addresses and fingerprint only through its own trusted link to this
// computer. Both the address each one is seen at from here and the addresses it reports
// itself are passed on: two computers may reach this one over different networks.
func (h *Host) introduce(from, to string, port int, fromOwn []string) ([]string, error) {
	if from == to || port <= 0 || port > 65535 {
		return nil, errors.New("bad introduction")
	}
	h.mu.Lock()
	var fromPeer, toPeer *Peer
	if n := h.nodes[from]; n != nil {
		fromPeer = n.peer
	}
	if n := h.nodes[to]; n != nil {
		toPeer = n.peer
	}
	h.mu.Unlock()
	me := h.id.FP
	var fromIP, toIP string
	switch {
	case from == me && toPeer != nil:
		fromIP, toIP = addrHost(toPeer.c.LocalAddr()), addrHost(toPeer.c.RemoteAddr())
	case to == me && fromPeer != nil:
		fromIP, toIP = addrHost(fromPeer.c.RemoteAddr()), addrHost(fromPeer.c.LocalAddr())
	case fromPeer != nil && toPeer != nil:
		fromIP, toIP = addrHost(fromPeer.c.RemoteAddr()), addrHost(toPeer.c.RemoteAddr())
	default:
		return nil, errors.New("that computer is not connected")
	}
	withPort := func(first string, more []string, p int) []string {
		out := []string{net.JoinHostPort(first, strconv.Itoa(p))}
		for _, ip := range more {
			if len(out) < 12 && net.ParseIP(ip) != nil && ip != first {
				out = append(out, net.JoinHostPort(ip, strconv.Itoa(p)))
			}
		}
		return out
	}
	fromAddrs := withPort(fromIP, fromOwn, port)
	var res struct {
		Port  int      `json:"port"`
		Addrs []string `json:"addrs"`
	}
	in := map[string]any{"fp": from, "addr": fromAddrs[0], "addrs": fromAddrs[1:]}
	if err := h.call(to, "expect", in, &res, 10*time.Second); err != nil {
		return nil, err
	}
	if res.Port <= 0 {
		return nil, errors.New("no port")
	}
	return withPort(toIP, res.Addrs, res.Port), nil
}

// ---------- discovery ----------

type beacon struct {
	Potluck string `json:"potluck"` // find | here
	Name    string `json:"name,omitempty"`
	FP      string `json:"fp,omitempty"`
	Port    int    `json:"port,omitempty"`
}

// discoveryLoop answers helpers that shout "is there a main computer here?" on the local network.
func (h *Host) discoveryLoop() {
	pc, err := net.ListenPacket("udp4", ":"+strconv.Itoa(portLink))
	if err != nil {
		return
	}
	buf := make([]byte, 2048)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		var b beacon
		if json.Unmarshal(buf[:n], &b) != nil || b.Potluck != "find" {
			continue
		}
		out, _ := json.Marshal(beacon{Potluck: "here", Name: h.selfName(), FP: h.id.FP, Port: portLink})
		_, _ = pc.WriteTo(out, addr)
	}
}

func localIPs() []string {
	var out []string
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if ip4 := ipn.IP.To4(); ip4 != nil && !ip4.IsLinkLocalUnicast() {
					out = append(out, ip4.String())
				}
			}
		}
	}
	// Home network addresses first, VPN-style ones (100.x) last.
	sort.SliceStable(out, func(i, j int) bool { return rankIP(out[i]) < rankIP(out[j]) })
	return out
}

func rankIP(ip string) int {
	switch {
	case strings.HasPrefix(ip, "192.168."), strings.HasPrefix(ip, "10."):
		return 0
	case strings.HasPrefix(ip, "172."):
		return 1
	}
	return 2
}

// ---------- chat / API proxy ----------

// applyShare (re)starts the chat page and OpenAI-compatible API of the running model. It is
// reachable from this computer only, unless sharing with the local network is switched on.
// The API has no password, so sharing is a deliberate switch.
func (h *Host) applyShare() {
	target, _ := url.Parse("http://model.invalid")
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.Transport = &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			h.mu.Lock()
			head, phase := h.cluster.Head, h.cluster.Phase
			h.mu.Unlock()
			if phase != "running" || head == "" {
				return nil, errors.New("no model is running")
			}
			return h.openTunnel(head, "api")
		},
		MaxIdleConns:    4,
		IdleConnTimeout: 30 * time.Second,
	}
	rp.FlushInterval = -1
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		writeOpenAIError(w, http.StatusBadGateway, "Potluck: "+err.Error()+". Start a model first.", "server_error", "model_unreachable")
	}
	// The chat address is for this computer only; other devices use the share address
	// (netapi.go), on home-network and Tailscale addresses, with the key.
	addr := "127.0.0.1:" + strconv.Itoa(portChat)
	h.mu.Lock()
	old := h.chatSrv
	handler := h.chatHandler(rp)
	srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 120 * time.Second}
	h.chatSrv, h.chatAPI = srv, handler
	h.mu.Unlock()
	go h.applyNetShare()
	go func() {
		if old != nil {
			_ = old.Close()
			time.Sleep(300 * time.Millisecond)
		}
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("chat server on %s stopped: %v", addr, err)
		}
	}()
}

// ---------- keeping the running model in line with pedals and hours ----------

// watchLoop checks, a few times a minute, that every computer holding part of the running
// model is still allowed to. When one leaves (its hours ended, it was switched off, or it
// disconnected) the model is laid out again over the computers that remain; if it no longer
// fits it waits and comes back by itself when enough of them return.
func (h *Host) watchLoop() {
	for {
		time.Sleep(20 * time.Second)
		now := time.Now()
		h.mu.Lock()
		phase, model, ctxSize, info := h.cluster.Phase, h.cluster.Model, h.lastCtx, h.lastInfo
		paused, pInfo, pCtx := h.paused, h.pausedInfo, h.pausedCtx
		if phase == "running" {
			h.retry, h.retryWait = nil, 0
		}
		retry, retryCtx := h.retry, h.retryCtx
		retryNow := retry != nil && phase == "error" && h.guardWhy == "" && !now.Before(h.retryAt) &&
			!lastingFailure(h.cluster.Error)
		var gone []string
		if phase == "running" {
			for _, n := range h.nodes {
				if n.Role != "" && (!n.Online || !n.Info.Limits.ActiveNow(now)) {
					gone = append(gone, n.Info.Name)
				}
			}
		}
		h.mu.Unlock()
		switch {
		// Checked with the same plan start makes (a model file on one computer runs there).
		case len(gone) > 0 && model != nil:
			why := strings.Join(gone, " and ") + " stopped lending"
			h.Stop()
			if info != nil && h.planFor(info, h.soloChoice(), model.Node).Fits {
				h.autoStart(*model, ctxSize)
			} else {
				h.mu.Lock()
				h.paused, h.pauseWhy = model, why+". The model no longer fits on the computers that are left; it will start again by itself when they are back."
				h.pausedInfo, h.pausedCtx = info, ctxSize
				h.mu.Unlock()
			}
		case paused != nil && phase == "idle" && pInfo != nil:
			if h.planFor(pInfo, h.soloChoice(), paused.Node).Fits {
				h.autoStart(*paused, pCtx)
			}
		case retryNow:
			h.autoStart(*retry, retryCtx)
		}
	}
}

// autoStart is a start the watcher makes on its own: if it fails for a passing reason it is
// tried again by itself, after 30 seconds, then twice as long each time, up to 10 minutes.
func (h *Host) autoStart(m ModelRef, ctxSize int) {
	h.mu.Lock()
	wait := h.retryWait // Start resets it (a person's start begins afresh); the watcher's own carry on
	h.mu.Unlock()
	if h.Start(m, ctxSize, h.soloChoice()) != nil { // clears any earlier retry
		return // refused (another start is under way, say): nothing of the watcher's to retry
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.retryWait = min(max(wait*2, 30*time.Second), 10*time.Minute)
	h.retry, h.retryCtx, h.retryAt = &m, ctxSize, time.Now().Add(h.retryWait)
}

// lastingFailure says whether a start failed for a reason that trying again will not change:
// the model does not fit (in memory, or at all), or Metal / GPU memory was exhausted, so
// restarting would only risk freezing the desktop or re-measuring every ten minutes.
func lastingFailure(err string) bool {
	e := strings.ToLower(err)
	return strings.Contains(e, "memory") || strings.Contains(e, "does not fit") ||
		strings.Contains(e, "kiogpu") || strings.Contains(e, "metal")
}

func (h *Host) soloChoice() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastSolo
}

// Storage asks every connected computer what Potluck keeps on its disk.
func (h *Host) Storage() map[string]StorageReport {
	h.mu.Lock()
	var ids []string
	for id, n := range h.nodes {
		if n.Online {
			ids = append(ids, id)
		}
	}
	h.mu.Unlock()
	out := map[string]StorageReport{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			var r StorageReport
			if h.call(id, "storage", nil, &r, 20*time.Second) == nil {
				mu.Lock()
				out[id] = r
				mu.Unlock()
			}
		}(id)
	}
	wg.Wait()
	known := h.cfg.Get().Known
	if len(known) > 0 {
		for id, rep := range out {
			changed := false
			for i := range rep.Models {
				if !rep.Models[i].Complete {
					if m, ok := known[rep.Models[i].File]; ok && (m.URL != "" || m.Repo != "") {
						rep.Models[i].Resumable = true
						changed = true
					}
				}
			}
			if changed {
				out[id] = rep
			}
		}
	}
	return out
}

// ---------- engine release lookup ----------

func (h *Host) engineAssets(tag string) (map[string]Asset, error) {
	h.mu.Lock()
	if h.release != nil && h.releaseTag == tag {
		defer h.mu.Unlock()
		return h.release, nil
	}
	h.mu.Unlock()
	cache := filepath.Join(h.a.dir, "engine-"+tag+".json")
	var rel struct {
		Assets []struct {
			Name   string `json:"name"`
			URL    string `json:"browser_download_url"`
			Digest string `json:"digest"`
			Size   int64  `json:"size"`
		} `json:"assets"`
	}
	if b, err := os.ReadFile(cache); err == nil {
		_ = json.Unmarshal(b, &rel)
	}
	if len(rel.Assets) == 0 {
		if err := httpGetJSON("https://api.github.com/repos/ggml-org/llama.cpp/releases/tags/"+tag, &rel); err != nil {
			return nil, fmt.Errorf("could not look up the AI engine release: %w", err)
		}
		if b, err := json.Marshal(rel); err == nil {
			_ = os.WriteFile(cache, b, 0o644)
		}
	}
	m := map[string]Asset{}
	for _, a := range rel.Assets {
		sum := strings.TrimPrefix(a.Digest, "sha256:")
		if want, ok := engineDigests[a.Name]; ok && tag == engineTag && sum != want {
			// The file on GitHub is not the one this Potluck was made and checked with.
			_ = os.Remove(cache)
			return nil, fmt.Errorf("the AI engine file %s on GitHub has changed since this version of Potluck was made, so it is not used. Update Potluck", a.Name)
		}
		m[a.Name] = Asset{Name: a.Name, URL: a.URL, SHA256: sum, Size: a.Size}
	}
	h.mu.Lock()
	h.release = m
	h.releaseTag = tag
	h.mu.Unlock()
	return m, nil
}

// gpuBackend says which engine build drives a computer's graphics card: "cuda" (NVIDIA on
// Windows), "vulkan" (AMD and Intel cards, and NVIDIA on Linux), "metal" (Apple Silicon) or ""
// for none. POTLUCK_FORCE_VULKAN=1 on the main computer swaps cuda for vulkan, for testing.
func gpuBackend(info NodeInfo) string {
	g := info.usableGPU()
	if g == nil {
		return ""
	}
	if g.Backend == "cuda" && os.Getenv("POTLUCK_FORCE_VULKAN") == "1" {
		return "vulkan"
	}
	return g.Backend
}

// twoDev says whether a computer, as a helper, offers its graphics card and its memory as
// two separate pools.
func twoDev(info NodeInfo) bool {
	b := gpuBackend(info)
	return b == "cuda" || b == "vulkan"
}

// runtimeSpec picks the engine build for a computer.
func (h *Host) runtimeSpec(info NodeInfo, isHead bool) (RuntimeSpec, error) {
	tag := h.cfg.Get().EngineTag
	assets, err := h.engineAssets(tag)
	if err != nil {
		return RuntimeSpec{}, err
	}
	var variant string
	var names []string
	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[info.Arch]
	switch info.OS {
	case "windows":
		switch backend := gpuBackend(info); {
		case backend == "cuda" && arch == "x64":
			variant = "win-cuda-12.4-x64"
			names = []string{"llama-" + tag + "-bin-win-cuda-12.4-x64.zip", "cudart-llama-bin-win-cuda-12.4-x64.zip"}
		case backend == "vulkan" && arch == "x64":
			variant = "win-vulkan-x64"
			names = []string{"llama-" + tag + "-bin-win-vulkan-x64.zip"}
		default:
			variant = "win-cpu-" + arch
			names = []string{"llama-" + tag + "-bin-win-cpu-" + arch + ".zip"}
		}
	case "darwin":
		variant = "macos-" + arch
		names = []string{"llama-" + tag + "-bin-macos-" + arch + ".tar.gz"}
	case "linux":
		variant = "ubuntu-" + arch
		if gpuBackend(info) == "vulkan" && arch == "x64" {
			variant = "ubuntu-vulkan-x64"
		}
		names = []string{"llama-" + tag + "-bin-" + variant + ".tar.gz"}
	}
	if arch == "" || variant == "" {
		return RuntimeSpec{}, fmt.Errorf("%s (%s/%s) is not supported yet", info.Name, info.OS, info.Arch)
	}
	spec := RuntimeSpec{Tag: tag, Variant: variant}
	for _, n := range names {
		a, ok := assets[n]
		if !ok {
			return RuntimeSpec{}, fmt.Errorf("the AI engine release has no file %s", n)
		}
		spec.Assets = append(spec.Assets, a)
	}
	return spec, nil
}

// ---------- planning ----------

// offer is how much memory a computer lends, after its pedal and safety reserve.
// By default the reserve is an eighth of RAM (clamped to 1.5–3 GiB), or overridden per node
// via Limits.ReserveMiB / Limits.FullMemory (relying on the active guard.go watchdog).
func offer(info NodeInfo, held int64) (cpu, gpu int64, unified bool) {
	var reserve int64
	switch {
	case info.Limits.FullMemory || info.Limits.ReserveMiB < 0:
		reserve = 0
	case info.Limits.ReserveMiB > 0:
		reserve = int64(info.Limits.ReserveMiB) << 20
	default:
		reserve = min(max(int64(info.RAMTotal/8), 1536<<20), 3<<30)
	}
	avail := int64(info.RAMAvail) + held
	if avail > int64(info.RAMTotal) {
		avail = int64(info.RAMTotal)
	}
	usable := avail - reserve
	if usable < 0 {
		usable = 0
	}
	pedal := int64(info.Limits.Pedal)
	cpu = usable * pedal / 100
	if g := info.usableGPU(); g != nil {
		if g.Unified {
			// Everything planned here goes on the graphics chip, which macOS lets hold only
			// part of the RAM (metal.go; VRAMTotal is that limit). Keep 1 GiB headroom below
			// Metal's ceiling so WindowServer is not starved on 16 GB Apple Silicon Macs.
			margin := int64(1024 << 20)
			if info.Limits.FullMemory {
				margin = 0
			}
			if lim := int64(g.VRAMTotal) - margin; g.VRAMTotal > 0 && cpu > lim {
				cpu = max(lim, 0)
			}
			return 0, cpu, true
		}
		vmargin := int64(500 << 20)
		if info.Limits.FullMemory {
			vmargin = 0
		}
		v := int64(g.VRAMFree) - vmargin
		if v > 0 {
			gpu = v * pedal / 100
		}
	}
	return cpu, gpu, false
}

// roomForOne: on a computer used by itself, count the memory other apps can give up, not
// only what is idle this second. On Apple Silicon unified memory, be conservative so an
// already memory-pressured 16 GB Mac is never pushed into a Metal OOM panic.
func roomForOne(info NodeInfo) NodeInfo {
	if g := info.usableGPU(); g != nil && g.Unified {
		// Under heavy memory pressure (<25% free), allow only modest reclaim instead of
		// pretending 80% of RAM is available for Metal wired allocations.
		if info.RAMAvail < info.RAMTotal/4 {
			room := info.RAMAvail + info.RAMTotal/6
			if capLimit := info.RAMTotal * 60 / 100; room > capLimit {
				room = capLimit
			}
			if info.RAMAvail < room {
				info.RAMAvail = room
			}
			return info
		}
		room := info.RAMTotal * 65 / 100
		if lim := metalLimit(info.RAMTotal); lim > 1024<<20 && room > lim-(1024<<20) {
			room = lim - (1024 << 20)
		}
		if info.RAMAvail < room {
			info.RAMAvail = room
		}
		return info
	}
	if room := info.RAMTotal * 80 / 100; info.RAMAvail < room {
		info.RAMAvail = room
	}
	return info
}

// planNodes lists the computers that may work right now, with what each offers.
func (h *Host) planNodes() []PlanNode {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	loaded := h.cluster.Phase == "running"
	single := h.cfg != nil && h.cfg.Get().Single
	ignoreThermal := h.cfg != nil && h.cfg.Get().IgnoreThermal
	activeCount := 0
	for _, n := range h.nodes {
		if n.Online && n.Info.Limits.ActiveNow(now) {
			activeCount++
		}
	}
	var out []PlanNode
	for id, n := range h.nodes {
		throttledSkip := !ignoreThermal && activeCount > 1 && n.Info.throttled() != ""
		n.Active = n.Online && n.Info.Limits.ActiveNow(now) && !throttledSkip
		held := n.Held
		if !loaded {
			held = 0 // nothing is in memory yet while a model is still starting
		}
		info := n.Info
		if single && id == h.id.FP {
			info = roomForOne(info)
		}
		cpu, gpu, uni := offer(info, held)
		cpu, gpu = h.capByCeiling(id, cpu, gpu)
		// The helper's and crew members' memory is not on offer to the main model.
		if r := h.helperReserveLocked(id) + h.crewReserveLocked(id); r > 0 {
			if r > cpu {
				gpu = max(0, gpu-(r-cpu))
			}
			cpu = max(0, cpu-r)
		}
		n.Offer = cpu + gpu
		if !n.Active {
			n.Offer = 0
			continue
		}
		pn := PlanNode{ID: id, Name: n.Info.Name, CPUBytes: cpu, GPUBytes: gpu, Unified: uni, Cores: n.Info.Cores,
			TwoDev: twoDev(n.Info), HasGPU: n.Info.usableGPU() != nil, RAMTotal: int64(n.Info.RAMTotal), LinkMs: n.LinkMs,
			LinkUs: n.LinkUs, Cabled: n.LinkTier == "cabled",
			DiskFree: int64(n.Info.DiskFree)}
		if h.cfg != nil {
			if prof := h.cfg.Get().Profiles[id]; prof != nil && !prof.Stale(n.Info) && prof.MemGBs > 0 {
				pn.MemGBs = prof.MemGBs
				n.MemGBs = prof.MemGBs
			}
		}
		pn.StreamVariant, pn.StreamWhy = streamVariant(n.Info)
		pn.MagnitudeOK = n.Info.MagnitudePath != ""
		if !pn.MagnitudeOK {
			pn.MagnitudeWhy = "not installed (install magnitude or set its path in settings)"
		}
		pn.MLXOK = n.Info.MLXPath != ""
		if !pn.MLXOK {
			pn.MLXWhy = "not installed (install mlx-lm or omlx on Apple Silicon)"
		}
		if n.NoGPU && !uni {
			pn.GPUBytes, pn.TwoDev, pn.HasGPU = 0, false, false
		}
		out = append(out, pn)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// modelInfo reads a model's blueprint: from its download address, or from the computer that
// already has the file.
func (h *Host) modelInfo(ctx context.Context, m *ModelRef) (*ModelInfo, error) {
	if m.Source != "local" {
		key := m.URL + "|" + m.SHA256 + "|" + strconv.Itoa(len(m.Parts))
		h.mu.Lock()
		c, ok := h.infoCache[key]
		h.mu.Unlock()
		if ok {
			return &c, nil // a copy: start adds this run's sizes to what it is given
		}
		info, err := fetchModelHeaders(ctx, m)
		if err != nil {
			return nil, err
		}
		h.mu.Lock()
		if h.infoCache == nil {
			h.infoCache = map[string]ModelInfo{}
		}
		h.infoCache[key] = *info
		h.mu.Unlock()
		return info, nil
	}
	var info ModelInfo
	if err := h.call(m.Node, "read_header", map[string]string{"file": m.File}, &info, 2*time.Minute); err != nil {
		return nil, err
	}
	m.Size = info.FileSize
	return &info, nil
}

// plan lays a model out: pooled across the computers, or on one computer alone (solo) with
// its disk standing in for the memory it lacks.
func (h *Host) plan(info *ModelInfo, solo string) *Plan { return h.planFor(info, solo, "") }

// planFor is plan with the head fixed: a model file that is already on a computer has to
// run from that computer.
// autoCtx picks the conversation memory when the person has not chosen one: 32k tokens
// (room for an agent task's tools, files and history) when that fits without the disk, less
// only when it does not, and more when the plan stays exactly as it is (same placement on the
// same computers, so no speed is lost), up to what the model was trained for.
func (h *Host) autoCtx(info *ModelInfo, file, solo, head string) int {
	const floor = 32768
	try := func(c int) *Plan {
		m := *info
		m.PlanCtx = c
		m.WorkSeen = h.cfg.Get().WorkSeen[workKey(file, c)]
		return h.planFor(&m, solo, head)
	}
	good := func(p *Plan) bool { return p.Fits && p.Overflow == 0 }
	limit := info.CtxTrain
	if limit <= 0 {
		limit = floor
	}
	best, bestPlan := 0, (*Plan)(nil)
	for _, c := range []int{floor, 16384, 8192} {
		if c > limit {
			continue
		}
		if p := try(c); good(p) {
			best, bestPlan = c, p
			break
		}
	}
	if best == 0 {
		return min(8192, limit) // nothing fits well; the plan at the usual size says why
	}
	if best < floor {
		return best
	}
	for c := floor * 2; c <= limit; c *= 2 {
		p := try(c)
		if !good(p) || !samePlacement(p, bestPlan) {
			break
		}
		best = c
	}
	return best
}

// samePlacement: the two plans put the same layers on the same devices in the same way.
func samePlacement(a, b *Plan) bool {
	return a.Head == b.Head && a.NGL == b.NGL && a.KVKeyQ8 == b.KVKeyQ8 && a.CardTrunk == b.CardTrunk &&
		slices.Equal(a.WorkerOrder, b.WorkerOrder) && slices.Equal(a.DevLayers, b.DevLayers) && slices.Equal(a.ExpertCPU, b.ExpertCPU)
}

func (h *Host) planFor(info *ModelInfo, solo, head string) *Plan {
	p := h.planForKV(info, solo, head)
	// Too big as it is: try again with the conversation memory's keys stored in 8 bits
	// (about a quarter less memory, close to no loss in quality, and it works on every
	// device, unlike 8-bit values, which need flash attention).
	if !p.Fits && !info.KVKeyQ8 && !p.Stream && !p.Magnitude && !p.MLX && info.ContextTotal(max(info.PlanCtx, 1)) > 0 {
		sq := *info
		sq.KVKeyQ8 = true
		if q := h.planForKV(&sq, solo, head); q.Fits {
			q.KVKeyQ8 = true
			return q
		}
	}
	return p
}

func (h *Host) planForKV(info *ModelInfo, solo, head string) *Plan {
	nodes := h.planNodes()
	if solo == "" {
		if head == "" {
			head = h.cfg.Get().HeadChoice
		} else {
			found := false
			for _, n := range nodes {
				found = found || n.ID == head
			}
			if !found {
				return &Plan{Reason: "The computer that holds this model file is not available right now."}
			}
		}
		return planLayout(info, nodes, head)
	}
	if id, ok := streamChoice(solo); ok {
		if head != "" && head != id {
			return &Plan{Reason: "The model file is on another computer; it can only be streamed from the computer that holds it."}
		}
		for _, n := range nodes {
			if n.ID == id {
				return planStream(info, n, head == id)
			}
		}
		return &Plan{Reason: "That computer is not available right now."}
	}
	if id, ok := magnitudeChoice(solo); ok {
		if head != "" && head != id {
			return &Plan{Reason: "The model file is on another computer; Magnitude can only run on the computer that holds it."}
		}
		for _, n := range nodes {
			if n.ID == id {
				return planMagnitude(info, n, head == id)
			}
		}
		return &Plan{Reason: "That computer is not available right now."}
	}
	if id, ok := mlxChoice(solo); ok {
		if head != "" && head != id {
			return &Plan{Reason: "The model file is on another computer; MLX can only run on the computer that holds it."}
		}
		for _, n := range nodes {
			if n.ID == id {
				return planMLX(info, n, head == id)
			}
		}
		return &Plan{Reason: "That computer is not available right now."}
	}
	for _, n := range nodes {
		if n.ID == solo {
			return planSolo(info, n)
		}
	}
	return &Plan{Reason: "That computer is not available right now."}
}

// bestSolo finds the computer that could run a model alone with the least help from its
// disk. only, when set, limits the search to that computer.
func (h *Host) bestSolo(info *ModelInfo, only string) *Plan {
	var best *Plan
	for _, n := range h.planNodes() {
		if only != "" && n.ID != only {
			continue
		}
		if p := planSolo(info, n); p.Fits && (best == nil || p.Overflow < best.Overflow) {
			best = p
		}
	}
	return best
}

// ---------- starting and stopping a model ----------

func (h *Host) step(text string) func(err error) {
	h.mu.Lock()
	gen := h.startGen
	h.cluster.Steps = append(h.cluster.Steps, Step{Text: text, State: "doing"})
	i := len(h.cluster.Steps) - 1
	h.mu.Unlock()
	return func(err error) {
		h.mu.Lock()
		if h.startGen == gen && i < len(h.cluster.Steps) {
			if err != nil {
				h.cluster.Steps[i].State = "failed"
			} else {
				h.cluster.Steps[i].State = "done"
			}
		}
		h.mu.Unlock()
	}
}

// Start plans and launches a model across the computers. It returns at once; progress is in
// the cluster state.
func (h *Host) Start(model ModelRef, ctxSize int, solo string) error {
	h.mu.Lock()
	if h.cluster.Phase == "starting" || h.cluster.Phase == "stopping" {
		h.mu.Unlock()
		return errors.New("busy: wait for the current start or stop to finish")
	}
	// Claim the start before letting go of the lock, so a second start (a click, the
	// watcher, a phone) is turned away instead of running alongside this one.
	running := h.cluster.Phase == "running"
	h.retry, h.retryWait = nil, 0 // what runs now was chosen; the watcher sets it again for its own restarts
	if h.cancel != nil {
		h.cancel()
	}
	// This start's number and its cancel are set now, before the old model is stopped: a
	// Stop meanwhile cancels this start and moves the number on, and this start sees that
	// below instead of loading after the person said stop.
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.startGen++ // whatever an earlier start still does no longer touches the cluster
	gen := h.startGen
	prev := h.startDone
	finished := make(chan struct{})
	h.startDone = finished
	h.yielded = false
	h.paused, h.pausedInfo, h.pauseWhy = nil, nil, "" // what runs now was chosen: no old model comes back
	h.cluster = ClusterState{Phase: "starting", Model: &model, Since: time.Now()}
	h.guardWhy = ""
	h.lastCtx, h.lastSolo, h.stale = ctxSize, solo, false
	h.asleep, h.lastUse = nil, time.Now()
	h.mu.Unlock()
	h.cfg.Update(func(c *Config) { c.LastModel = &model })
	go func() {
		defer close(finished)
		waitStart(prev)
		// Stop any old model and wait until its engines have exited, then read every computer's
		// free memory afresh: planning on the last report would count the old model as still
		// there. Also when nothing is known to run: an engine from before this Potluck restarted
		// can still be there. Helpers' engines are left alone.
		h.stopAll()
		if h.a != nil && h.a.dir != "" {
			h.sessionStore().clearLastSlot()
		}
		if running {
			h.mu.Lock()
			h.vision = false
			h.mu.Unlock()
		}
		h.mu.Lock()
		if h.startGen != gen {
			h.mu.Unlock()
			cancel()
			return
		}
		h.cluster = ClusterState{Phase: "starting", Model: &model, Since: time.Now()}
		h.mu.Unlock()
		err := h.start(ctx, model, ctxSize, solo)
		h.mu.Lock()
		if h.startGen != gen {
			h.mu.Unlock() // stopped or replaced meanwhile: whoever did that owns the cluster now
			return
		}
		if err == nil {
			h.cluster.Phase = "running"
			head := h.cluster.Head
			h.mu.Unlock()
			h.cfg.Update(func(c *Config) { c.LastHead = head })
			return
		}
		// Clean up while still busy, so no new start runs into this one's stopAll.
		h.cluster.Phase, h.cluster.Error = "stopping", err.Error()
		if h.guardWhy != "" {
			h.cluster.Error = h.guardWhy // the guard stopped it: say that, not "stopped"
		}
		for i := range h.cluster.Steps {
			if h.cluster.Steps[i].State == "doing" {
				h.cluster.Steps[i].State = "failed"
			}
		}
		h.mu.Unlock()
		h.stopAll()
		h.mu.Lock()
		if h.startGen == gen {
			h.cluster.Phase = "error"
		}
		h.mu.Unlock()
	}()
	return nil
}

// waitStart waits for an earlier start's work to end (it was cancelled), so it cannot write
// over a new start or stop its engines. A start stuck in a slow call is given two minutes;
// after that its writes are ignored anyway (startGen).
func waitStart(done chan struct{}) {
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(2 * time.Minute):
	}
}

func (h *Host) start(ctx context.Context, model ModelRef, ctxSize int, solo string) error {
	local := model.Source == "local"
	done := h.step("Reading the model's blueprint")
	if err := resolveModel(ctx, &model); err != nil {
		done(err)
		return err
	}
	// A model found in another app's folder may have its image add-on beside it: name it in
	// the start so the plan counts its memory (the engine only loads what the start names).
	if local && model.Vision == nil {
		var v *ModelPart
		if h.call(model.Node, "found_vision", map[string]string{"file": model.File}, &v, 20*time.Second) == nil && v != nil && v.Size > 0 {
			model.Vision = v
		}
	}
	h.mu.Lock()
	h.cluster.Model = &model // now with its title, size and checksum filled in
	h.mu.Unlock()
	h.cfg.Update(func(c *Config) {
		c.LastModel = &model
		if !local && model.File != "" {
			if c.Known == nil {
				c.Known = map[string]ModelRef{}
			}
			c.Known[model.File] = model
		}
	})
	info, err := h.modelInfo(ctx, &model)
	done(err)
	if err != nil {
		return fmt.Errorf("could not read the model: %w", err)
	}
	if model.Vision != nil {
		info.OtherBytes += model.Vision.Size // the image add-on is held by the computer running the model
	}
	auto := ctxSize <= 0
	if auto {
		ctxSize = h.autoCtx(info, model.File, solo, model.Node)
	}
	h.mu.Lock()
	h.lastCtx = ctxSize
	info.PlanCtx = ctxSize // plans count the context cache for this size
	info.WorkSeen = h.cfg.Get().WorkSeen[workKey(model.File, ctxSize)]
	h.lastInfo = info
	h.mu.Unlock()

	type part struct {
		id     string
		isHead bool
	}
	var plan *Plan
	var parts []part
	// Plan, install the engine, and check what each engine can really use. If a computer's
	// graphics card turns out not to be usable, plan once more without it.
	for attempt := 0; ; attempt++ {
		done = h.step("Working out which computer holds which part")
		plan = h.planFor(info, solo, model.Node)
		h.mu.Lock()
		h.cluster.Plan, h.cluster.Head = plan, plan.Head
		h.mu.Unlock()
		if !plan.Fits {
			done(errors.New(plan.Reason))
			return errors.New(plan.Reason)
		}
		done(nil)

		// Everyone that takes part, head first.
		parts = []part{{id: plan.Head, isHead: true}}
		for _, w := range plan.WorkerOrder {
			parts = append(parts, part{id: w})
		}
		helper := map[string]bool{}
		for _, w := range plan.WorkerOrder {
			helper[w] = true
		}
		h.mu.Lock()
		var idle []string
		for id, n := range h.nodes {
			n.Role, n.Held = "", 0
			for _, s := range plan.Shares {
				if s.ID == id && (s.CPULayers+s.GPULayers > 0 || s.Role == "head") {
					n.Role, n.Held = s.Role, s.Bytes
				}
			}
			if n.Online && !helper[id] {
				idle = append(idle, id)
			}
		}
		h.mu.Unlock()
		// Computers that are not helpers this time do not need a share from an earlier model.
		for _, id := range idle {
			go func(id string) { _ = h.call(id, "prune_cache", nil, nil, 30*time.Second) }(id)
		}

		alone := len(parts) == 1
		if alone {
			done = h.step("Getting the AI engine ready")
		} else {
			done = h.step("Installing the AI engine on each computer")
		}
		var replan sync.Map
		if err := parallelDo(ctx, parts, func(pctx context.Context, p part) error {
			h.mu.Lock()
			n := h.nodes[p.id]
			if n == nil {
				h.mu.Unlock()
				return errors.New("that computer was removed while starting")
			}
			ni, noGPU := n.Info, n.NoGPU
			if len(ni.GPUs) > 0 {
				ni.GPUs = slices.Clone(ni.GPUs)
			}
			h.mu.Unlock()
			if noGPU {
				for i := range ni.GPUs {
					ni.GPUs[i].Usable = false // install the plain build
				}
			}
			if plan.MLX {
				return h.callCtx(pctx, p.id, "ensure_mlx", nil, nil, time.Minute)
			}
			if plan.Magnitude {
				return h.callCtx(pctx, p.id, "ensure_magnitude", nil, nil, time.Minute)
			}
			if plan.Stream {
				variant, why := streamVariant(ni)
				if variant == "" {
					return errors.New(ni.Name + ": streaming from disk is " + why)
				}
				pkg, err := h.streamPackage(variant)
				if err != nil {
					return err
				}
				return h.callCtx(pctx, p.id, "ensure_stream", pkg, nil, 2*time.Hour)
			}
			spec, err := h.runtimeSpec(ni, p.isHead)
			if err != nil {
				return err
			}
			spec.Solo = p.isHead && len(plan.WorkerOrder) == 0
			var res struct {
				GPUDevice string `json:"gpuDevice"`
			}
			if err := h.callCtx(pctx, p.id, "ensure_runtime", spec, &res, 2*time.Hour); err != nil {
				return err
			}
			if twoDev(ni) && res.GPUDevice == "" {
				replan.Store(p.id, true) // the engine found no card it can use
			}
			return nil
		}); err != nil {
			done(err)
			return err
		}
		done(nil)
		changed := false
		replan.Range(func(k, _ any) bool {
			h.mu.Lock()
			if n := h.nodes[k.(string)]; n != nil && !n.NoGPU {
				n.NoGPU, changed = true, true
			}
			h.mu.Unlock()
			return true
		})
		if !changed || attempt >= 2 {
			break
		}
	}

	text := "Downloading the model (each computer fetches its own share)"
	switch {
	case local && len(plan.WorkerOrder) == 0:
		text = "Finding the model file"
	case local:
		text = "Seeding the helpers from the head over your network"
	case len(parts) == 1:
		text = "Downloading the model"
	}
	done = h.step(text)
	var localSeedToken string
	if local && len(plan.WorkerOrder) > 0 {
		var seedInfo struct {
			Token string `json:"token"`
			Parts int    `json:"parts"`
		}
		if err := h.callCtx(ctx, plan.Head, "start_local_seed", map[string]string{"file": model.File}, &seedInfo, 30*time.Second); err == nil {
			localSeedToken = seedInfo.Token
			defer func() {
				_ = h.call(plan.Head, "stop_local_seed", nil, nil, 15*time.Second)
			}()
		}
	}
	split := parseSplit(plan.TensorSplit)
	if err := parallelDo(ctx, parts, func(pctx context.Context, p part) error {
		if p.isHead {
			if local {
				return nil // the file is already there
			}
			err := h.callCtx(pctx, p.id, "fetch_model", FetchModelReq{URL: model.URL, File: model.File, Size: model.Size, SHA256: model.SHA256, Parts: model.Parts, Vision: model.Vision, HFKey: currentHFKey(), Unchecked: model.Unchecked}, nil, 24*time.Hour)
			if err != nil && strings.Contains(err.Error(), "download is damaged") && model.Repo != "" {
				forgetTree(model.Repo) // it may have been uploaded again: look its checksum up afresh
			}
			return err
		}
		var res struct {
			Port int `json:"port"`
		}
		if err := h.callCtx(pctx, p.id, "start_rpc", nil, &res, time.Minute); err != nil {
			return err
		}
		if local && localSeedToken == "" {
			return nil // head could not open local seed range server: fall back to RPC push
		}
		var items []SeedItem
		for _, t := range info.Tensors {
			layer := t.Layer
			if layer < 0 {
				if t.Name != "output.weight" {
					continue
				}
				layer = info.EngineLayers()
			}
			if !t.OK || t.Size <= rpcHashThreshold {
				continue
			}
			if dev := deviceOfLayer(layer, info.EngineLayers(), plan.NGL, split); dev >= 0 && dev < len(plan.DevOwner) && plan.DevOwner[dev] == p.id {
				it := SeedItem{Off: t.Off, Size: t.Size}
				if local {
					it.URL = fmt.Sprintf("/part/%d", t.Part)
					it.Key = fmt.Sprintf("local:%s:%s:%d#%d+%d", plan.Head, model.File, t.Part, t.Off, t.Size)
				} else if t.Part < len(model.Parts) {
					it.URL = model.Parts[t.Part].URL
				}
				items = append(items, it)
			}
		}
		var sreq SeedReq
		if local {
			sreq = SeedReq{Peer: plan.Head, Token: localSeedToken, Items: items}
		} else {
			sreq = SeedReq{URL: model.URL, Items: items, HFKey: currentHFKey()}
		}
		if err := h.callCtx(pctx, p.id, "seed", sreq, nil, 24*time.Hour); err != nil {
			if pctx.Err() != nil {
				return pctx.Err()
			}
			// Not fatal: the head can still push this share over the local network.
			h.setProgress(p.id, ProgressNote{Msg: "Will receive its share from the head instead (" + err.Error() + ")"})
		}
		return nil
	}); err != nil {
		done(err)
		return err
	}
	done(nil)
	if ctx.Err() != nil {
		return errors.New("stopped")
	}

	// Devices the helpers offer, in order; the head's own card (if any) is the last entry
	// of the plan's device list and is not one of them.
	rpcDevs, helperLayers := 0, 0
	for i, owner := range plan.DevOwner {
		if owner != plan.Head {
			rpcDevs++
			helperLayers += plan.DevLayers[i]
		}
	}
	ngl := plan.NGL
	if ngl > info.EngineLayers() {
		// Every layer on graphics chips: say "all" rather than a count. Some models run part
		// of their layers more than once (Inkling 2 repeats 12 of its 24 three times), and the
		// engine counts each pass as a layer, so a count from the file left half of Inkling
		// on the processor (2 words per second instead of 18.5, measured on the Mac mini).
		ngl = 999
	}
	// The largest graphics memory among the computers in the plan (see the working-memory
	// note after loading).
	var cardMax int64
	h.mu.Lock()
	for _, id := range append([]string{plan.Head}, plan.WorkerOrder...) {
		if n := h.nodes[id]; n != nil {
			for _, g := range n.Info.GPUs {
				if !g.Unified && int64(g.VRAMTotal) > cardMax {
					cardMax = int64(g.VRAMTotal)
				}
			}
		}
	}
	h.mu.Unlock()
	req := StartHeadReq{File: model.File, Vision: model.Vision, HFKey: currentHFKey(), Workers: plan.WorkerOrder, NGL: ngl, Split: plan.TensorSplit, SplitMode: plan.SplitMode, Ctx: ctxSize, RPCDevices: rpcDevs, Stream: plan.Stream, Magnitude: plan.Magnitude, MLX: plan.MLX, DenseBytes: info.denseBytes(), KVKeyQ8: plan.KVKeyQ8,
		ExpertCPU: plan.ExpertCPU, Sampling: samplingArgs(info), MTP: info.MTP && !plan.Stream && !plan.Magnitude && !plan.MLX,
		// Every hardware thread except where it measured slower: the disk in play, or pooled with
		// whole layers on the head's processor (see threadsFor).
		AllThreads: plan.Overflow == 0 && !(!plan.Solo && len(plan.Shares) > 0 && plan.Shares[0].CPULayers > 0)}
	if req.MTP && info.NextN > 0 && !plan.Stream && !plan.Magnitude && !plan.MLX {
		// The predictor's layers (the file's last NextN): their experts stay in memory like the
		// others' when the plan keeps experts there, and the rest goes where the layers go.
		for l := max(0, info.Layers-info.NextN); l < info.Layers && l < len(info.LayerBytes); l++ {
			eb := info.expertBytes(l)
			trunk := info.LayerBytes[l] - eb
			if eb > 0 && len(req.ExpertCPU) > 0 {
				if !slices.Contains(req.ExpertCPU, l) {
					req.ExpertCPU = append(slices.Clone(req.ExpertCPU), l)
				}
				req.MTPHostMiB += eb >> 20
			} else if ngl > 0 {
				req.MTPCardMiB += eb >> 20
			} else {
				req.MTPHostMiB += eb >> 20
			}
			if ngl > 0 {
				req.MTPCardMiB += trunk >> 20
			} else {
				req.MTPHostMiB += trunk >> 20
			}
		}
	}
	h.mu.Lock()
	if n := h.nodes[plan.Head]; n != nil {
		req.OpOffloadOK = versionAtLeast(n.Info.Version, "1.13.0")
	}
	h.mu.Unlock()
	// Check the start against the engine's own report of what it will allocate on each device
	// (this computer's cards, and each helper's share through its engine), and shrink the
	// prompt batch or the conversation memory until it truly fits.
	if !plan.Stream && !plan.Magnitude && !plan.MLX && (ngl > 0 || len(plan.WorkerOrder) > 0) {
		if len(plan.WorkerOrder) == 0 {
			done = h.step("Checking that it fits on the graphics card")
		} else {
			done = h.step("Checking that it fits on each computer")
		}
		budget := map[string]int64{}
		for _, pn := range h.planNodes() {
			budget[pn.ID] = (pn.CPUBytes + pn.GPUBytes) >> 20
			if pn.ID == plan.Head && plan.Overflow == 0 {
				if pn.Unified {
					budget[unifiedBudget] = pn.GPUBytes >> 20
				} else {
					budget[hostBudget] = pn.CPUBytes >> 20
				}
			}
		}
		var visionMiB int64
		if model.Vision != nil {
			visionMiB = (model.Vision.Size + model.Vision.Size/4) >> 20 // its weights and the room to work on an image
		}
		var allExperts []int
		for l := 0; l < info.Layers; l++ {
			if info.expertBytes(l) > 0 {
				allExperts = append(allExperts, l)
			}
		}
		f := fitStartCtx(ctx, h.measureOnCtx, plan.Head, req, auto, visionMiB, allExperts, budget)
		if ctx.Err() != nil {
			done(errors.New("stopped"))
			return errors.New("stopped")
		}
		req.Ctx, req.UBatch, req.VisionCPU, req.ExpertCPU, req.OutputCPU, req.OpOffload, req.KVValQ8 = f.Ctx, f.UBatch, f.VisionCPU, f.ExpertCPU, f.OutputCPU, f.OpOffload, f.KVValQ8
		if f.Ctx != ctxSize {
			ctxSize = f.Ctx
			h.mu.Lock()
			h.lastCtx = ctxSize
			info.PlanCtx = ctxSize
			h.mu.Unlock()
		}
		h.setProgress(plan.Head, ProgressNote{Msg: f.Note})
		if f.Measured && f.Short > 0 && f.HostShort {
			err := fmt.Errorf("it does not fit in %s's memory: the AI engine needs %s more than Potluck lends there (it keeps an eighth of the memory, at most 3 GB, free for the system). Choose a smaller version of the model or add a computer", h.nodeName(plan.Head), humanBytes(f.Short<<20))
			done(err)
			return err
		}
		if f.Measured && f.Short > 0 {
			err := fmt.Errorf("it does not fit: the AI engine needs %s more than there is at the smallest size tried. Choose a smaller conversation size (or Auto), a smaller version of the model, or add a computer", humanBytes(f.Short<<20))
			done(err)
			return err
		}
		done(nil)
	}
	if len(plan.WorkerOrder) == 0 {
		done = h.step("Loading the model")
	} else {
		done = h.step("Loading the model across the computers")
	}
	if err := h.call(plan.Head, "start_head", req, nil, time.Minute); err != nil {
		done(err)
		return err
	}
	h.mu.Lock()
	h.cluster.Runtime = &RuntimeSummary{
		Ctx:       req.Ctx,
		KVKeyQ8:   req.KVKeyQ8,
		KVValQ8:   req.KVValQ8,
		OpOffload: req.OpOffload,
		MTP:       req.MTP,
		Vision:    req.Vision != nil,
		Stream:    req.Stream,
		Magnitude: req.Magnitude,
		MLX:       req.MLX,
		SplitMode: req.SplitMode,
	}
	h.mu.Unlock()
	deadline := time.Now().Add(3 * time.Hour)
	var offlineSince time.Time
	for {
		if ctx.Err() != nil {
			return errors.New("stopped")
		}
		var st AgentStatus
		if err := h.call(plan.Head, "status", nil, &st, 20*time.Second); err == nil {
			offlineSince = time.Time{}
			if st.Ready {
				// Trust, but verify: the engine's own report must show the helpers holding
				// something when the plan gave them layers.
				h.mu.Lock()
				h.vision = st.Vision
				h.mu.Unlock()
				// Learn the engine's working memory, but only from a load that used graphics
				// chips (the only kind the figure is charged to) and only a figure that fits on
				// the largest of them: a bigger one means the system spilled it into ordinary
				// memory, a sign of a wrong plan rather than something to plan around.
				if w := workReported(st.FullLog); w > 0 && ngl > 0 && (cardMax == 0 || w <= cardMax) {
					h.cfg.Update(func(c *Config) {
						if c.WorkSeen == nil {
							c.WorkSeen = map[string]int64{}
						}
						c.WorkSeen[workKey(model.File, ctxSize)] = w
					})
				}
				if helperLayers > 0 && st.HeadLog != "" && !engineUsedHelpers(st.FullLog) {
					err := errors.New("the AI engine loaded the model without the helpers, which does not match the plan. Please report this; the technical details below show what it did")
					done(err)
					return err
				}
				break
			}
			if !st.Head {
				why := lastLogLine(st.HeadLog)
				if st.Guard == nil {
					// The guard reads an ended engine's log within a second: give it that.
					time.Sleep(2 * time.Second)
					_ = h.call(plan.Head, "status", nil, &st, 20*time.Second)
				}
				if st.Guard != nil && h.newGuardEvent(plan.Head, st.Guard) {
					// It ran out of memory while loading (the event is this start's: the head
					// cleared its guard when asked to start). Say so, and give it less next time.
					h.learnCeiling(plan.Head, st.Guard, plan)
					h.mu.Lock()
					err := errors.New(h.guardWhy)
					h.mu.Unlock()
					done(err)
					return err
				}
				err := errors.New("the AI engine stopped while loading: " + why)
				done(err)
				return err
			}
		} else {
			if offlineSince.IsZero() {
				offlineSince = time.Now()
			} else if time.Since(offlineSince) > 60*time.Second {
				err := fmt.Errorf("lost contact with %s while loading: %w", h.nodeName(plan.Head), err)
				done(err)
				return err
			}
		}
		if time.Now().After(deadline) {
			err := errors.New("loading took too long")
			done(err)
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
	done(nil)
	var st AgentStatus
	_ = h.call(plan.Head, "status", nil, &st, 20*time.Second)
	for _, p := range parts {
		msg := "Holding its part of the model"
		mode := ""
		switch {
		case p.isHead:
			msg = "Running the model"
		case st.Links[p.id] == "direct":
			msg += " (linked straight to " + h.nodeName(plan.Head) + ")"
			mode = "direct"
		case st.Links[p.id] == "relay" && plan.Head != h.id.FP:
			msg += " (reached through this computer: a direct link could not be made)"
			mode = "relay"
		case st.Links[p.id] == "relay":
			mode = "relay"
		}
		h.mu.Lock()
		if n := h.nodes[p.id]; n != nil {
			n.LinkMode = mode
		}
		h.mu.Unlock()
		h.setProgress(p.id, ProgressNote{Msg: msg})
	}
	return nil
}

func (h *Host) nodeName(id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := h.nodes[id]; n != nil {
		return n.Info.Name
	}
	return "the head"
}

var rpcBuffer = regexp.MustCompile(`RPC\d+\[[^\]]*\] model buffer size =\s+([\d.]+) MiB`)

// engineUsedHelpers reads the engine's load report and says whether any helper device holds
// part of the model.
func engineUsedHelpers(log string) bool {
	for _, m := range rpcBuffer.FindAllStringSubmatch(log, -1) {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil && v > 1 {
			return true
		}
	}
	return !strings.Contains(log, "model buffer size") // no report at all: cannot tell, do not block
}

var logNoise = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+ \w `)

func lastLogLine(log string) string {
	// The engine often prints its error and then a few lines while it shuts down: look for
	// the error first, and only without one take the last line.
	lines := strings.Split(strings.TrimSpace(log), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if strings.Contains(strings.ToLower(l), "error") || strings.Contains(l, " E ") {
			return logNoise.ReplaceAllString(l, "")
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return logNoise.ReplaceAllString(l, "")
		}
	}
	return "no details in the log"
}

// parallelDo runs fn for every item at once, cancelling sibling work immediately on the first error.
func parallelDo[T any](ctx context.Context, items []T, fn func(context.Context, T) error) error {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, len(items))
	for _, it := range items {
		go func(it T) { errs <- fn(pctx, it) }(it)
	}
	var first error
	for range items {
		if err := <-errs; err != nil && first == nil {
			first = err
			cancel()
		}
	}
	return first
}

// Stop ends the running model everywhere.
func (h *Host) Stop() {
	h.mu.Lock()
	if h.cancel != nil {
		h.cancel()
		h.cancel = nil
	}
	h.paused, h.pausedInfo, h.pauseWhy = nil, nil, "" // a stop also ends a pause
	h.retry, h.retryWait = nil, 0
	if h.cluster.Phase == "idle" {
		h.mu.Unlock()
		return
	}
	h.startGen++
	gen := h.startGen
	prev := h.startDone
	h.cluster.Phase = "stopping"
	h.mu.Unlock()
	// Tell the computers first: "stop" also cancels a download or an engine install the start
	// is waiting on, which a cancelled start cannot interrupt by itself (its calls run to
	// their own end). Then wait for the start to finish, and stop whatever it started meanwhile.
	h.stopAll()
	waitStart(prev)
	h.stopAll()
	h.mu.Lock()
	if h.startGen != gen {
		h.mu.Unlock() // a new start began meanwhile: it owns the cluster now
		return
	}
	h.cluster = ClusterState{Phase: "idle"}
	h.vision = false
	h.mu.Unlock()
	if h.a != nil && h.a.dir != "" {
		h.sessionStore().clearLastSlot()
	}
}

func (h *Host) stopAll() {
	h.mu.Lock()
	var ids []string
	for id, n := range h.nodes {
		if n.Online {
			ids = append(ids, id)
		}
		n.Role, n.Held, n.Status, n.Done, n.Total = "", 0, "", 0, 0
	}
	h.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			// "stop" answers once the engines have exited; the inventory after it is fresh.
			if err := h.call(id, "stop", nil, nil, 60*time.Second); err != nil {
				// Its engine may still hold memory there: say so on its card.
				h.mu.Lock()
				if n := h.nodes[id]; n != nil {
					n.Status = "Could not stop its AI engine: " + err.Error()
				}
				h.mu.Unlock()
				return
			}
			h.refreshNode(id)
		}(id)
	}
	wg.Wait()
}

// Test sends one short question to the running model and records the speed.
// layoutName describes how a model ran, for the list of measured speeds.
func layoutName(p *Plan) string {
	var names []string
	for _, s := range p.Shares {
		if s.CPULayers+s.GPULayers > 0 || s.Role == "head" {
			names = append(names, s.Name)
		}
	}
	if len(names) == 0 {
		return "this computer"
	}
	switch {
	case p.Magnitude:
		return names[0] + ", with Magnitude"
	case p.Stream:
		return names[0] + ", streaming from disk"
	case len(names) == 1:
		return names[0] + " alone"
	}
	return "pooled: " + strings.Join(names, ", ")
}

// Benchmark measures one computer and saves its profile.
func (h *Host) Benchmark(id string) (*Profile, error) {
	h.mu.Lock()
	n := h.nodes[id]
	busy := n != nil && n.Role != "" && h.cluster.Phase != "idle"
	name := ""
	if n != nil {
		name = n.Info.Name
	}
	h.mu.Unlock()
	if n == nil {
		return nil, errors.New("unknown computer")
	}
	if busy {
		return nil, errors.New(name + " is lending to the running model; stop it first, so the measurement is fair")
	}
	var p Profile
	if err := h.call(id, "bench", nil, &p, 2*time.Minute); err != nil {
		return nil, err
	}
	h.cfg.Update(func(c *Config) {
		if c.Profiles == nil {
			c.Profiles = map[string]*Profile{}
		}
		c.Profiles[id] = &p
	})
	return &p, nil
}

func (h *Host) Test() error {
	h.mu.Lock()
	if h.cluster.Phase != "running" {
		h.mu.Unlock()
		return errors.New("no model is running")
	}
	if h.cluster.Testing {
		h.mu.Unlock()
		return errors.New("a speed test is already running")
	}
	h.cluster.Testing = true
	gen := h.startGen
	h.mu.Unlock()
	go func() {
		body := `{"messages":[{"role":"user","content":"In two sentences, what is distributed inference?"}],"max_tokens":96}`
		c := http.Client{Timeout: 30 * time.Minute}
		res, err := c.Post("http://127.0.0.1:"+strconv.Itoa(portChat)+"/v1/chat/completions", "application/json", strings.NewReader(body))
		var out struct {
			Choices []struct {
				Message struct {
					Content   string `json:"content"`
					Reasoning string `json:"reasoning_content"`
				} `json:"message"`
			} `json:"choices"`
			Timings struct {
				Predicted float64 `json:"predicted_per_second"`
				Prompt    float64 `json:"prompt_per_second"`
			} `json:"timings"`
		}
		if err == nil {
			err = json.NewDecoder(res.Body).Decode(&out)
			res.Body.Close()
		}
		h.mu.Lock()
		if h.startGen != gen {
			h.mu.Unlock()
			return
		}
		h.cluster.Testing = false
		if err == nil {
			h.cluster.TPS, h.cluster.PTPS = out.Timings.Predicted, out.Timings.Prompt
			if m := h.cluster.Model; m != nil && h.cluster.Plan != nil && out.Timings.Predicted > 0 {
				rec := Measured{File: m.File, Layout: layoutName(h.cluster.Plan), Gen: round1(out.Timings.Predicted), Prompt: round1(out.Timings.Prompt), When: time.Now()}
				go h.cfg.Update(func(c *Config) {
					c.Measured = append([]Measured{rec}, c.Measured...)
					if len(c.Measured) > 50 {
						c.Measured = c.Measured[:50]
					}
				})
			}
			if len(out.Choices) > 0 {
				h.cluster.Reply = strings.TrimSpace(out.Choices[0].Message.Content)
				if h.cluster.Reply == "" {
					h.cluster.Reply = strings.TrimSpace(out.Choices[0].Message.Reasoning)
				}
			}
		} else {
			h.cluster.Reply = "Speed test failed: " + err.Error()
		}
		h.mu.Unlock()
	}()
	return nil
}

// workKey names a remembered working-memory figure: per model file and context size, for a
// load that uses graphics chips. (Figures from before 1.12 had no "@card" and were dropped:
// some came from loads with no layers on the card, which reserve far more.)
func workKey(file string, ctx int) string {
	return file + "@" + strconv.Itoa(ctx) + "@card"
}

var workLine = regexp.MustCompile(`(\S+) compute buffer size =\s+([\d.]+) MiB`)

// workReported is the largest working memory the engine reserved on one device (graphics cards
// and helpers; the processor's own and pinned host RAM buffers like CUDA_Host are excluded),
// from its load report.
func workReported(log string) int64 {
	var most float64
	for _, m := range workLine.FindAllStringSubmatch(log, -1) {
		if m[1] == "CPU" || strings.HasSuffix(m[1], "_Host") {
			continue
		}
		if v, err := strconv.ParseFloat(m[2], 64); err == nil && v > most {
			most = v
		}
	}
	return int64(most * (1 << 20))
}
