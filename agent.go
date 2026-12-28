package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config is everything a computer remembers between runs.
type Config struct {
	Role   string `json:"role"` // "" (not chosen yet) | main | helper
	Name   string `json:"name"`
	Limits Limits `json:"limits"`
	// helper: the main computer it belongs to
	MainFP   string   `json:"mainFP,omitempty"`
	MainAddr string   `json:"mainAddr,omitempty"`
	MainAlts []string `json:"mainAlts,omitempty"` // its other addresses, tried when the usual one goes quiet
	MainName string   `json:"mainName,omitempty"`
	// main: the helpers it trusts and the secret that USB kits / join links carry
	Trusted     map[string]string `json:"trusted,omitempty"` // fingerprint -> name
	JoinSecret  string            `json:"joinSecret,omitempty"`
	EngineTag   string            `json:"engineTag,omitempty"`
	ShareChat   bool              `json:"shareChat,omitempty"`   // chat page and API reachable from home network and Tailscale, with ShareKey
	ShareKey    string            `json:"shareKey,omitempty"`    // the key other devices and apps use
	Connections []AIConnection    `json:"connections,omitempty"` // the person's other AI setups (connections.go)
	HelperOff   bool              `json:"helperOff,omitempty"`   // do not run the Potluck helper's model
	HeadChoice  string            `json:"headChoice,omitempty"`  // "" = automatic
	LastHead    string            `json:"lastHead,omitempty"`    // the computer the main model last ran on (the helper keeps off it)
	LastModel   *ModelRef         `json:"lastModel,omitempty"`
	// Known remembers where each model that Potluck downloaded came from, by file name, so
	// it can be started again the same way from the chat page.
	Known map[string]ModelRef `json:"known,omitempty"`
	// WorkSeen: the engine's working memory per device, as it reported it after loading,
	// by "file@context size" (planning uses it instead of an estimate from then on).
	WorkSeen map[string]int64 `json:"workSeen,omitempty"`
	// Ceilings: the most a computer may be given for a while after it ran out of memory
	// (hostguard.go), kept here so a restart of Potluck does not forget them.
	Ceilings map[string]memCeiling `json:"ceilings,omitempty"`
	// Profiles: each computer's last benchmark, by computer. Measured: speeds seen on real
	// runs, newest first.
	Profiles map[string]*Profile `json:"profiles,omitempty"`
	Measured []Measured          `json:"measured,omitempty"`
	// Found: model files other apps keep on this computer that Potluck may use, by the name
	// Potluck knows them by. Potluck reads them where they are and never changes them.
	Found     map[string]string `json:"found,omitempty"`
	ModelDirs []string          `json:"modelDirs,omitempty"` // more folders to look in for models
	// EnginePath: "" = use an engine found on this computer when it is new enough and the
	// model runs here alone; "potluck" = always Potluck's own; else that llama-server.
	EnginePath string `json:"enginePath,omitempty"`
	// MagnitudePath: optional explicit path to the Magnitude single-device MoE engine binary.
	MagnitudePath string `json:"magnitudePath,omitempty"`
	// MLXPath: optional explicit path to an Apple Silicon MLX server binary (omlx / mlx_lm.server / mlx-lm).
	MLXPath string `json:"mlxPath,omitempty"`
	// SkyfallPath: optional explicit path to Skyfall.app (or its Skyfall binary) for local macOS computer-use.
	SkyfallPath string `json:"skyfallPath,omitempty"`
	// Crew: the crew members the person started (crew.go), brought back after a restart.
	Crew []CrewSaved `json:"crew,omitempty"`
	// HFKey: the person's own Hugging Face key, for gated models (hfkey.go). Main only.
	HFKey           string `json:"hfKey,omitempty"`
	HFOAuthClientID string `json:"hfOAuthClientID,omitempty"` // optional OAuth app client_id for Sign in with Hugging Face PKCE flow
	Single          bool   `json:"single,omitempty"`          // set up for one computer
	// MaxSteps overrides default task step limit (0 = generous default, <0 = unlimited).
	MaxSteps int `json:"maxSteps,omitempty"`
	// ThinkBudget optionally caps reasoning tokens globally (0 = uncapped up to remaining context).
	ThinkBudget int `json:"thinkBudget,omitempty"`
	// IgnoreThermal allows overriding macOS CPU_Speed_Limit thermal lockouts cluster-wide.
	IgnoreThermal bool `json:"ignoreThermal,omitempty"`
	// IdleUnload: minutes without a request after which the model is let go to free the
	// memory (0 = keep it loaded). It loads again with the next message.
	IdleUnload int `json:"idleUnload,omitempty"`
	// AgentDir: the folder commands from the chat page's agent mode start in.
	AgentDir string `json:"agentDir,omitempty"`
	// Phones: paired iPhones, by id. Each holds a key; only its hash is kept here.
	Phones map[string]PhoneKey `json:"phones,omitempty"`
	Push   *PushConfig         `json:"push,omitempty"` // Apple push key for phone alerts (apns.go)
}

// ConfigStore saves Config to disk on every change.
type ConfigStore struct {
	mu   sync.Mutex
	path string
	c    Config
}

func loadConfig(dir string) *ConfigStore {
	s := &ConfigStore{path: filepath.Join(dir, "config.json")}
	if b, err := os.ReadFile(s.path); err == nil {
		_ = json.Unmarshal(b, &s.c)
	}
	if s.c.Trusted == nil {
		s.c.Trusted = map[string]string{}
	}
	return s
}

// Get returns the settings as they are now. Its maps and lists are shared with every other
// Get, so they must only be read: Update never changes them in place (it works on a fresh
// copy and swaps it in), so a reader can never meet a half-made change.
func (s *ConfigStore) Get() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.c
}

// Update changes the settings and saves them. fn works on a deep copy, so the maps and lists
// that Get handed out before stay as they were (two goroutines touching one map at once is
// a crash Go cannot recover from).
func (s *ConfigStore) Update(fn func(c *Config)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := json.Marshal(s.c)
	if err != nil {
		panic("potluck: settings cannot be copied: " + err.Error()) // every field is plain data
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		panic("potluck: settings cannot be copied: " + err.Error())
	}
	if c.Trusted == nil {
		c.Trusted = map[string]string{}
	}
	fn(&c)
	s.c = c
	if b, err = json.MarshalIndent(s.c, "", "  "); err == nil {
		tmp := s.path + ".tmp"
		if err = os.WriteFile(tmp, b, 0o600); err == nil {
			err = os.Rename(tmp, s.path)
		}
	}
	if err != nil {
		log.Printf("could not save the settings: %v", err)
	}
}

// Agent does the actual work on one computer: installs the engine, downloads, runs it.
// The main computer drives it through Handle, locally or over the network.
type Agent struct {
	dir string
	id  *Identity
	cfg *ConfigStore

	mu        sync.Mutex
	info      NodeInfo
	rtDir     string
	gpuDev    string // the engine's name for this computer's graphics card, "" if none is used
	auxRtDir  string // optional solo/aux engine dir, isolated from pooled cluster rtDir
	auxGPUDev string
	rpc, head *proc
	// headLog / rpcLog: the last head and worker engine logs, kept after a stop so the reason they ended can still be read.
	headLog   string
	rpcLog    string
	guard     *GuardEvent // the guard's last stop (guard.go)
	vision    bool        // the model running here was loaded with its image add-on
	rpcPort   int
	apiPort   int
	seedSrv   *http.Server
	seedPort  int
	seedToken string
	aux       map[string]*auxEngine // extra engines: the helper and crew members (aux.go)
	auxEpoch  uint64                // incremented by stopAllAux so stale starts abort
	procEpoch uint64                // incremented by Stop so concurrent startRPC/startHead/startStream/startMagnitude abort cleanly
	listeners []net.Listener
	jobs      map[string]context.CancelFunc // jobs in progress (jobCtx)
	jobOwner  map[string]string             // whose each job is: "" the main model, "aux:<slot>" an extra engine
	rtMu      sync.Mutex                    // one engine install at a time (ensureRuntime)
	auxStart  sync.Mutex                    // serialize aux slot starts so concurrent requests never leak an engine
	procStart sync.Mutex                    // serialize main head/rpc starts and Stop so engines/listeners never leak
	status    string
	done      int64
	total     int64

	direct    *Direct // this computer's end of direct links to other computers
	streamDir string  // the installed InferSSD package, when there is one
	// streamNoGPU: InferSSD runs without the graphics card (too small for the model).
	streamNoGPU bool
	links       map[string]string // how each helper of the model running here is reached: direct | relay

	lastFound      []FoundModel // the last search for models on this computer
	engineChoice   string       // the engine found on this computer that a model alone uses
	engineChoiceAt time.Time
	localRT        bool // the engine in use is one found on this computer

	// set by whoever owns the agent
	dialTunnel func(to, target string) (net.Conn, error)
	notify     func(method string, data any)
	// introduce asks the main computer to bring this computer and another one together for
	// a direct link; it returns the addresses the other one may be reached at.
	introduce func(to string, port int) ([]string, error)
}

// dialPeer reaches a program on another computer: directly when the two can talk to each
// other, through the main computer otherwise.
func (a *Agent) dialPeer(to, target string) (net.Conn, error) {
	a.mu.Lock()
	intro, dial := a.introduce, a.dialTunnel
	a.mu.Unlock()
	if intro != nil && to != a.id.FP && os.Getenv("POTLUCK_NO_DIRECT") != "1" {
		if c, err := a.direct.Connect(to, target, intro); err == nil {
			a.setLink(to, "direct")
			return c, nil
		}
	}
	if dial == nil {
		return nil, errors.New("tunnel not connected")
	}
	c, err := dial(to, target)
	if err == nil {
		a.setLink(to, "relay")
	}
	return c, err
}

func (a *Agent) setLink(to, kind string) {
	a.mu.Lock()
	if a.links == nil {
		a.links = map[string]string{}
	}
	a.links[to] = kind
	a.mu.Unlock()
}

func newAgent(dir string, id *Identity, cfg *ConfigStore) *Agent {
	a := &Agent{dir: dir, id: id, cfg: cfg}
	a.direct = newDirect(id, a.localPort)
	a.info = staticInfo(dir)
	a.info.ID = id.FP
	go a.guardLoop()
	return a
}

// Info returns a fresh snapshot of this computer.
func (a *Agent) Info() NodeInfo {
	c := a.cfg.Get()
	probeMetal(a.dir, c.EnginePath)
	a.mu.Lock()
	snap := a.info
	if len(a.info.GPUs) > 0 {
		snap.GPUs = append([]GPU(nil), a.info.GPUs...)
	}
	a.mu.Unlock()

	// Run external hardware probes lock-free so guardLoop (1s OOM check) and localPort
	// are never blocked behind slow vm_stat / pmset / nvidia-smi calls.
	snap.refresh(a.dir)
	c = a.cfg.Get()
	if c.Name != "" {
		snap.Name = c.Name
	}
	snap.Limits = c.Limits
	if active, _ := localHoldActive(time.Now()); active {
		snap.Limits.Enabled = false
	}
	snap.MagnitudePath = magnitudeBin(c.MagnitudePath, a.dir)
	snap.MLXPath = mlxBin(c.MLXPath, a.dir)

	a.mu.Lock()
	a.info = snap
	if len(snap.GPUs) > 0 {
		a.info.GPUs = append([]GPU(nil), snap.GPUs...)
	}
	a.mu.Unlock()
	return snap
}

// ProgressNote is sent to the main computer while a long job runs.
type ProgressNote struct {
	Msg   string `json:"msg"`
	Done  int64  `json:"done"`
	Total int64  `json:"total"`
}

func (a *Agent) note(msg string, done, total int64) {
	a.mu.Lock()
	a.status, a.done, a.total = msg, done, total
	n := a.notify
	a.mu.Unlock()
	if n != nil {
		n("progress", ProgressNote{msg, done, total})
	}
}

// jobCtx starts a job (an engine install, a download): a new request for the same thing
// replaces the one in progress, but different jobs run side by side, so the helper's and crew
// members' downloads on this computer don't cancel the main model's or each other's.
// Stop ends them all.
func (a *Agent) jobCtx(key string) context.Context { return a.jobCtxFor(key, "") }

// jobCtxFor starts a job for an owner ("" the main model, "aux:<slot>" an extra engine).
func (a *Agent) jobCtxFor(key, owner string) context.Context {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.jobs == nil {
		a.jobs = map[string]context.CancelFunc{}
		a.jobOwner = map[string]string{}
	}
	if c := a.jobs[key]; c != nil {
		c()
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.jobs[key], a.jobOwner[key] = cancel, owner
	return ctx
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// threadsFor turns the pedal into a number of CPU threads. With all, the base is every
// hardware thread of the processor's fast cores (all of them when the cores are alike);
// otherwise one thread per fast core. The main computer decides which from measurements:
//   - one computer, experts in memory, 4-core 8-thread desktop: 8 threads beat 4 (prompt
//     17.5 vs 12.6 tokens/s, writing 4.5 vs 3.9);
//   - pooled, the card holding the trunk of the head's layers: all threads 3.8 vs 3.3 words/s;
//   - pooled with whole layers on the processor or the disk in play: all threads slower
//     (1.1 to 1.8 against 2.3 to 2.8).
//
// On a 4 fast + 8 slow core laptop the fast cores' 8 threads beat all 12 (14% writing, 24%
// reading), so slow cores are never counted.
func threadsFor(info NodeInfo, all bool) int {
	base := info.Cores
	if info.PerfThreads > 0 {
		// Two kinds of cores: only the fast ones, all their threads or one per core.
		base = info.PerfThreads
		if !all && info.PerfCores > 0 {
			base = info.PerfCores
		}
	} else if all && info.Threads > base {
		base = info.Threads
	}
	t := int(math.Round(float64(base) * float64(info.Limits.Pedal) / 100))
	if t < 1 {
		t = 1
	}
	return t
}

// placementArgs are the engine flags that say where a model's weights and cache go, shared
// by every engine Potluck starts (the main model, the helper's model, crew members), so a
// rule learned for one applies to all.
func placementArgs(ngl int, expertCPU []int, kvKeyQ8, kvValQ8, opOffload bool) []string {
	args := []string{"-ngl", strconv.Itoa(ngl)}
	if kvKeyQ8 || kvValQ8 {
		args = append(args, "-ctk", "q8_0")
	}
	if kvValQ8 {
		// Values in 8 bits need flash attention, which the CUDA, Metal and Vulkan builds turn on
		// by default (-fa auto).
		args = append(args, "-ctv", "q8_0")
	}
	if len(expertCPU) > 0 {
		// Keep these layers' expert weights in memory; the rest of each layer goes to the card.
		// Any ffn_...exps tensor, as isExpertTensor counts them: models fuse them differently
		// (Inkling 2 has ffn_gate_up_exps; a pattern for up/down/gate alone left two thirds of
		// its experts on a 4 GB card, 15 GB in all).
		nums := make([]string, len(expertCPU))
		for i, l := range expertCPU {
			nums[i] = strconv.Itoa(l)
		}
		args = append(args, "-ot", `blk\.(`+strings.Join(nums, "|")+`)\.ffn_[a-z_]*exps=CPU`)
		// And work on them where they are. By default the engine copies experts kept in memory
		// to the card for long prompts ("op offload") and reserves room for that on the card:
		// 14 GB for Inkling 2 at 32k (measured on a 4 GB card). Windows' NVIDIA driver then
		// quietly spills it into system memory, which filled a 30 GB computer and had it
		// reading 6,500 pages a second from disk, the card idle. Short benchmarks hide this
		// (22.8 vs 15.1 tokens/s reading at an 8k depth, where it still fits).
		// Qwen3.6-35B-A3B (small experts) on the same card: 165 vs 44 tokens/s reading, the card
		// 2.2 of 4 GB used (2026-11-28). So it is allowed when the dry run says it fits (fitStart).
		if !opOffload {
			args = append(args, "--no-op-offload")
		}
	}
	return args
}

// Requests the main computer can make.
type (
	FetchModelReq struct {
		URL    string      `json:"url"`
		File   string      `json:"file"`
		Size   int64       `json:"size"`
		SHA256 string      `json:"sha256"`
		Parts  []ModelPart `json:"parts,omitempty"`
		Vision *ModelPart  `json:"vision,omitempty"` // the image add-on, fetched with the model
		For    string      `json:"for,omitempty"`    // as RuntimeSpec.For
		HFKey  string      `json:"hfKey,omitempty"`  // the person's Hugging Face key, for gated models (hfkey.go)
		// Unchecked: the files could not be looked up (ModelRef.Unchecked). Only files already
		// here and verified are used; nothing new is downloaded without its checksum.
		Unchecked  string `json:"unchecked,omitempty"`
		Background bool   `json:"background,omitempty"` // true for non-destructive prefetch: never overwrite node status
	}
	SeedReq struct {
		URL   string     `json:"url"`
		Items []SeedItem `json:"items"`
		HFKey string     `json:"hfKey,omitempty"`
		Peer  string     `json:"peer,omitempty"`  // head node ID when seeding a local-only GGUF file over LAN/cabled peer tunnel
		Token string     `json:"token,omitempty"` // per-start X-Seed-Token authenticating local seed range requests
	}
	StartHeadReq struct {
		KVKeyQ8 bool       `json:"kvKeyQ8,omitempty"` // the cache's keys in 8 bits (-ctk q8_0): the plan needed the room
		KVValQ8 bool       `json:"kvValQ8,omitempty"` // and its values (-ctv q8_0), to make room for op offload
		File    string     `json:"file"`
		Vision  *ModelPart `json:"vision,omitempty"` // the image add-on to fetch (if not here yet) and load
		HFKey   string     `json:"hfKey,omitempty"`  // for fetching the add-on from a gated model
		Workers []string   `json:"workers"`          // node ids, in --rpc order
		NGL     int        `json:"ngl"`
		Split   string     `json:"split"`
		// SplitMode selects llama.cpp -sm ("layer" default, "row" or "tensor" on sub-250us cabled links).
		SplitMode string `json:"splitMode,omitempty"`
		Ctx       int    `json:"ctx"`
		// RPCDevices is how many devices the helpers offer in total (a helper with a
		// graphics card offers two).
		RPCDevices int `json:"rpcDevices"`
		// ExpertCPU lists layers whose expert weights stay in memory while the rest of the
		// layer sits on the graphics card.
		ExpertCPU []int `json:"expertCPU,omitempty"`
		// OpOffload lets the engine copy experts kept in memory to the card to read long
		// prompts (see placementArgs). Set only when the engine's dry run says it fits.
		OpOffload bool `json:"opOffload,omitempty"`
		// MTP: guess words ahead with the model's own predictor (--spec-type draft-mtp).
		MTP bool `json:"mtp,omitempty"`
		// Main only, not sent: what the predictor's layers add on the card and in memory
		// (the engine's dry run leaves them out, see fitStart), and whether the computer's
		// Potluck knows op offload (1.13 and later; an older one would ignore it but still
		// take the larger prompt batch tried with it).
		MTPCardMiB, MTPHostMiB int64 `json:"-"`
		OpOffloadOK            bool  `json:"-"`
		// Stream: run the model with InferSSD, streaming experts from this computer's disk,
		// instead of llama.cpp.
		Stream bool `json:"stream,omitempty"`
		// Magnitude: run an MoE model on this computer alone using the optional Magnitude backend.
		Magnitude bool `json:"magnitude,omitempty"`
		// MLX: run the model on this Apple Silicon Mac alone using the optional MLX backend.
		MLX bool `json:"mlx,omitempty"`
		// DenseBytes is the size of the part of the model every word uses. InferSSD puts it on
		// the graphics card; when the card is too small for it, the card is left out.
		DenseBytes int64 `json:"denseBytes,omitempty"`
		// AllThreads: every hardware thread of the fast cores instead of one per core, where
		// that measured faster (see threadsFor).
		AllThreads bool `json:"allThreads,omitempty"`
		// UBatch: how many prompt words the engine reads at once (-ub); 0 is the engine's
		// default (512). Smaller needs less card memory (see measureHead) and reads a little slower.
		UBatch int `json:"ubatch,omitempty"`
		// VisionCPU keeps the image add-on off the card, which is too small for it and the
		// conversation both.
		VisionCPU bool `json:"visionCPU,omitempty"`
		// OutputCPU keeps the output head (output.weight, 380 MB for Inkling 2) in memory: the
		// fitter's last resort when a small card is just short (seen: Monolith's 4 GB card
		// 183 MB short once the desktop's apps held more of it).
		OutputCPU bool `json:"outputCPU,omitempty"`
		// Sampling: the maker's settings the model file leaves out, as engine flags (sampling.go).
		Sampling []string `json:"sampling,omitempty"`
	}
	AgentStatus struct {
		RPC     bool   `json:"rpc"`
		Head    bool   `json:"head"`
		Ready   bool   `json:"ready"`
		Msg     string `json:"msg"`
		Done    int64  `json:"done"`
		Total   int64  `json:"total"`
		HeadLog   string `json:"headLog,omitempty"`
		WorkerLog string `json:"workerLog,omitempty"`
		FullLog   string `json:"fullLog,omitempty"` // the start of the engine's log: its load report
		// Links says how the model running here reaches each helper: "direct" or "relay".
		Links map[string]string `json:"links,omitempty"`
		// Guard: the last time the guard stopped an engine here to keep this computer from
		// freezing, and why (see guard.go).
		Guard *GuardEvent `json:"guard,omitempty"`
		// Vision: the model running here can see images.
		Vision bool `json:"vision,omitempty"`
	}
)

// Handle runs one request.
func (a *Agent) Handle(method string, raw json.RawMessage) (any, error) {
	return a.HandleContext(context.Background(), method, raw)
}

// HandleContext runs one request with caller cancellation support.
func (a *Agent) HandleContext(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if r, ok, err := a.handleAux(method, raw); ok {
		return r, err
	}
	switch method {
	case "inventory":
		return a.Info(), nil

	case "ping":
		return nil, nil

	case "bench":
		// Measure this computer and keep the result beside its other data.
		a.mu.Lock()
		busy := a.head.Running() || a.rpc.Running()
		a.mu.Unlock()
		if busy {
			return nil, errors.New("this computer is lending to a running model; measure it when the model is stopped")
		}
		p := runBenchmark(a.Info(), a.dir)
		if b, err := json.MarshalIndent(p, "", "  "); err == nil {
			_ = os.WriteFile(filepath.Join(a.dir, "profile.json"), b, 0o644)
		}
		return p, nil

	case "expect":
		// The main computer introduces a computer that will link to this one directly.
		var in struct {
			FP    string   `json:"fp"`
			Addr  string   `json:"addr"`
			Addrs []string `json:"addrs"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		port, err := a.direct.Expect(in.FP, append([]string{in.Addr}, in.Addrs...))
		if err != nil {
			return nil, err
		}
		return map[string]any{"port": port, "addrs": localIPv4s()}, nil

	case "set_limits":
		var in struct {
			Limits Limits `json:"limits"`
			Name   string `json:"name"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		if in.Limits.Pedal < 0 {
			in.Limits.Pedal = 0
		}
		if in.Limits.Pedal > 100 {
			in.Limits.Pedal = 100
		}
		a.cfg.Update(func(c *Config) {
			c.Limits = in.Limits
			if strings.TrimSpace(in.Name) != "" {
				c.Name = strings.TrimSpace(in.Name)
			}
		})
		return a.Info(), nil

	case "ensure_runtime":
		var spec RuntimeSpec
		if err := json.Unmarshal(raw, &spec); err != nil {
			return nil, err
		}
		isAux := strings.HasPrefix(spec.For, "aux:")
		if spec.Solo {
			if le := a.localEngine(); le != "" {
				dir := filepath.Dir(le)
				dev := a.gpuDeviceName(dir)
				a.mu.Lock()
				if isAux {
					a.auxRtDir, a.auxGPUDev = dir, dev
					if a.rtDir == "" {
						a.rtDir, a.gpuDev, a.localRT = dir, dev, true
					}
				} else {
					a.rtDir, a.gpuDev, a.localRT = dir, dev, true
				}
				a.mu.Unlock()
				a.note(fmt.Sprintf("Using the AI engine already on this computer (version %d)", engineBuild(le)), 0, 0)
				return map[string]string{"dir": dir, "gpuDevice": dev, "local": le}, nil
			}
		}
		dir, err := a.ensureRuntime(a.jobCtxFor("runtime:"+spec.For, spec.For), spec, func(s string) { a.note(s, 0, 0) })
		if err != nil {
			return nil, err
		}
		dev := a.gpuDeviceName(dir)
		a.mu.Lock()
		if isAux {
			a.auxRtDir, a.auxGPUDev = dir, dev
			if a.rtDir == "" {
				a.rtDir, a.gpuDev, a.localRT = dir, dev, false
			}
		} else {
			a.rtDir, a.gpuDev, a.localRT = dir, dev, false
		}
		a.mu.Unlock()
		a.pruneEngines(dir)
		a.note("AI engine ready", 0, 0)
		return map[string]string{"dir": dir, "gpuDevice": dev}, nil

	case "discover":
		// Look for models and engines that other apps put on this computer.
		var in struct {
			Deep bool `json:"deep"`
		}
		_ = json.Unmarshal(raw, &in)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		models := a.discoverModels(ctx, in.Deep)
		a.mu.Lock()
		a.lastFound, a.engineChoiceAt = models, time.Time{}
		a.mu.Unlock()
		return map[string]any{"models": models, "engines": a.discoverEngines(ctx), "dirs": a.cfg.Get().ModelDirs}, nil

	case "use_found":
		var in struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		name, err := a.useFound(in.Path)
		if err != nil {
			return nil, err
		}
		return map[string]string{"file": name}, nil

	case "ensure_stream":
		var p StreamPackage
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		dir, err := a.ensureStream(a.jobCtx("stream"), p, func(s string) { a.note(s, 0, 0) })
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		a.streamDir = dir
		a.mu.Unlock()
		a.note("Disk-streaming engine ready", 0, 0)
		return map[string]string{"dir": dir}, nil

	case "ensure_magnitude":
		bin := magnitudeBin(a.cfg.Get().MagnitudePath, a.dir)
		if bin == "" {
			return nil, errors.New("Magnitude is not installed on this computer (install magnitude or set its path in settings)")
		}
		a.note("Magnitude engine ready", 0, 0)
		return map[string]string{"bin": bin}, nil

	case "ensure_mlx":
		bin := mlxBin(a.cfg.Get().MLXPath, a.dir)
		if bin == "" {
			return nil, errors.New("MLX is not installed on this Mac (install omlx or mlx-lm, or set its path in settings)")
		}
		a.note("MLX engine ready", 0, 0)
		return map[string]string{"bin": bin}, nil

	case "start_local_seed":
		var in struct {
			File string `json:"file"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		tok, parts, err := a.startLocalSeed(in.File)
		if err != nil {
			return nil, err
		}
		return map[string]any{"token": tok, "parts": parts}, nil

	case "stop_local_seed":
		a.stopLocalSeed()
		return nil, nil

	case "fetch_model":
		var in FetchModelReq
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		dest := filepath.Join(a.dir, "models", filepath.Base(in.File))
		// One file, or every file of a model that comes in several pieces (the engine finds
		// the others by name once it is given the first).
		parts := in.Parts
		if len(parts) == 0 {
			parts = []ModelPart{{File: in.File, URL: in.URL, Size: in.Size, SHA256: in.SHA256}}
		}
		var allocated int64
		for _, part := range parts {
			pdest := filepath.Join(a.dir, "models", filepath.Base(part.File))
			if st, err := os.Stat(pdest); err == nil {
				allocated += st.Size()
			} else if st, err := os.Stat(pdest + ".part"); err == nil {
				allocated += st.Size()
			}
		}
		needBytes := in.Size - allocated
		if needBytes < 0 {
			needBytes = 0
		}
		if free := diskFree(a.dir); free > 0 && needBytes > 0 && int64(free) < needBytes+(2<<30) {
			return nil, fmt.Errorf("not enough free disk space: the model needs %s more and %s is free", humanBytes(needBytes), humanBytes(int64(free)))
		}
		if in.Unchecked != "" {
			for _, part := range parts {
				if !downloaded(filepath.Join(a.dir, "models", filepath.Base(part.File)), part.Size) {
					return nil, errors.New("could not look up this model's files on Hugging Face (" + in.Unchecked + "), so it cannot be downloaded and checked yet. Try again in a minute")
				}
			}
		}
		jobCtx := a.jobCtxFor("model:"+filepath.Base(in.File), in.For)
		dlCtx, dlCancel := context.WithCancel(withHFKey(jobCtx, in.HFKey))
		defer dlCancel()
		go func() {
			select {
			case <-ctx.Done():
				dlCancel()
			case <-dlCtx.Done():
			}
		}()
		var before int64
		for _, part := range parts {
			err := downloadFile(dlCtx, part.URL, filepath.Join(a.dir, "models", filepath.Base(part.File)), part.Size, part.SHA256, 24, func(d, t int64, s string) {
				if !in.Background {
					a.note("Model file: "+s, before+d, in.Size)
				}
			})
			if err != nil {
				if !in.Background {
					a.note("The model file did not download: "+err.Error(), 0, 0) // not still downloading
				}
				return nil, err
			}
			before += part.Size
		}
		if v := in.Vision; v != nil && v.URL != "" {
			if err := downloadFile(dlCtx, v.URL, filepath.Join(a.dir, "models", filepath.Base(v.File)), v.Size, v.SHA256, 8, func(d, t int64, s string) {
				if !in.Background {
					a.note("Image add-on: "+s, d, t)
				}
			}); err != nil {
				if !in.Background {
					a.note("The image add-on did not download: "+err.Error(), 0, 0)
				}
				return nil, fmt.Errorf("the model's image add-on: %w", err)
			}
		}
		if !in.Background {
			a.note("Model file ready", in.Size, in.Size)
		}
		return map[string]string{"path": dest}, nil

	case "seed":
		var in SeedReq
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		var err error
		if in.Peer != "" {
			err = a.seedFromPeer(a.jobCtx("seed"), in)
		} else {
			err = seedCache(withHFKey(a.jobCtx("seed"), in.HFKey), in.URL, filepath.Join(a.dir, "cache", "rpc"), in.Items, 8, func(d, t int64, s string) {
				a.note("Its share of the model: downloading", d, t)
			})
		}
		if err != nil {
			a.note("Its share of the model did not download: "+err.Error(), 0, 0)
			return nil, err
		}
		a.note("Its share of the model is ready", 0, 0)
		return nil, nil

	case "start_rpc":
		a.clearGuard()
		return a.startRPC()

	case "measure_head":
		var in StartHeadReq
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		return a.measureHeadCtx(ctx, in)

	case "start_head":
		var in StartHeadReq
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		a.clearGuard()
		return a.startHead(in)

	case "status":
		return a.Status(), nil

	case "guard":
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.guard, nil

	case "storage":
		return a.Storage(), nil

	case "found_vision":
		// The image add-on lying next to a model found in another app's folder, if any.
		var in struct {
			File string `json:"file"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		p, size := a.foundVision(filepath.Base(in.File))
		if p == "" {
			return nil, nil
		}
		return ModelPart{File: filepath.Base(p), Size: size}, nil

	case "read_header":
		// A model file that is already on this computer (copied here or downloaded with
		// another program): read its blueprint so it can be planned like any other.
		var in struct {
			File string `json:"file"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		return a.localHeader(filepath.Base(in.File))

	case "hash_model":
		var in struct {
			File string `json:"file"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		sum, err := sha256File(a.modelPath(in.File))
		if err != nil {
			return nil, err
		}
		return map[string]string{"sha256": sum}, nil

	case "delete_model":
		var in struct {
			File string `json:"file"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		a.mu.Lock()
		busy := a.head.Running()
		if !busy {
			for _, e := range a.aux {
				if e != nil && e.proc.Running() && filepath.Base(e.file) == filepath.Base(in.File) {
					busy = true
					break
				}
			}
		}
		a.mu.Unlock()
		if busy {
			return nil, errors.New("stop the running model first")
		}
		if a.isFound(in.File) {
			a.forgetFound(in.File) // another app's file: only take it off the list
			return a.Storage(), nil
		}
		base := filepath.Join(a.dir, "models", filepath.Base(in.File))
		for _, suffix := range []string{"", ".ok", ".part", ".progress"} {
			_ = os.Remove(base + suffix)
		}
		return a.Storage(), nil

	case "delete_slot":
		var in struct {
			File string `json:"file"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		name := filepath.Base(strings.TrimSpace(in.File))
		if name != "" && name != "." && name != ".." && strings.HasSuffix(name, ".bin") {
			_ = os.Remove(filepath.Join(a.dir, "slot-cache", name))
		}
		return nil, nil

	case "prune_cache":
		// This computer is not a helper for the model that is starting: drop any share left
		// from an earlier one.
		a.mu.Lock()
		busy := a.rpc.Running()
		a.mu.Unlock()
		if !busy {
			_ = os.RemoveAll(filepath.Join(a.dir, "cache", "rpc"))
		}
		return nil, nil

	case "clear_cache":
		a.mu.Lock()
		busy := a.rpc.Running() || a.head.Running()
		if !busy {
			for _, e := range a.aux {
				if e != nil && e.proc.Running() {
					busy = true
					break
				}
			}
		}
		a.mu.Unlock()
		if busy {
			return nil, errors.New("stop the running model first")
		}
		_ = os.RemoveAll(filepath.Join(a.dir, "cache"))
		_ = os.RemoveAll(filepath.Join(a.dir, "slot-cache"))
		_ = os.RemoveAll(filepath.Join(a.dir, "tmp"))
		return a.Storage(), nil

	case "stop":
		a.Stop()
		return nil, nil

	case "self_update":
		var in SelfUpdateReq
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, err
			}
		}
		return a.selfUpdate(in)
	}
	return nil, fmt.Errorf("unknown request %q", method)
}

func (a *Agent) startRPC() (any, error) {
	a.procStart.Lock()
	defer a.procStart.Unlock()
	a.mu.Lock()
	epoch := a.procEpoch
	rt, old, gpuDev := a.rtDir, a.rpc, a.gpuDev
	a.mu.Unlock()
	if rt == "" {
		return nil, errors.New("the AI engine is not installed yet")
	}
	old.Stop()
	bin := findBin(rt, "ggml-rpc-server", "rpc-server")
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	info := a.Info()
	threads := threadsFor(info, false)
	_ = os.MkdirAll(filepath.Join(a.dir, "cache", "rpc"), 0o755)
	// Bound to this computer only. Other computers reach it through the encrypted tunnel,
	// because the worker protocol itself has no password.
	args := []string{"-H", "127.0.0.1", "-p", strconv.Itoa(port), "-c", "-t", strconv.Itoa(threads)}
	gpuBuild := strings.Contains(filepath.Base(rt), "cuda") || strings.Contains(filepath.Base(rt), "vulkan")
	switch {
	case gpuDev != "":
		// Offer the graphics card first and this computer's memory second. (By default the
		// engine would offer only the card.) The planner counts on exactly this order.
		args = append(args, "-d", gpuDev+",CPU")
	case gpuBuild:
		args = append(args, "-d", "CPU") // a graphics build, but no card worth using
	}
	a.mu.Lock()
	stale := a.procEpoch != epoch
	a.mu.Unlock()
	if stale {
		return nil, errors.New("stopped")
	}
	p, err := a.startProc("worker", rt, bin, args, true, info.Limits.Pedal < 100)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.procEpoch != epoch {
		a.mu.Unlock()
		p.Stop()
		return nil, errors.New("stopped")
	}
	a.rpc, a.rpcPort, a.rpcLog = p, port, p.logPath
	a.mu.Unlock()
	// Wait until it answers on its port. If it never does (it crashed, or something else took
	// the port in the moment between choosing it and the engine opening it), say so with the
	// engine's own last words instead of reporting a helper that is not there.
	up := false
	for i := 0; i < 50 && !up; i++ {
		if c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 300*time.Millisecond); err == nil {
			time.Sleep(300 * time.Millisecond) // hanging up at once makes the macOS worker quit
			c.Close()
			up = true
			break
		}
		if !p.Running() && i > 5 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !up {
		p.Stop()
		a.mu.Lock()
		if a.rpc == p {
			a.rpc = nil
		}
		a.mu.Unlock()
		return nil, errors.New("the helper engine did not start: " + lastLogLine(tailFile(p.logPath, 4000)))
	}
	a.note("Helper engine running", 0, 0)
	return map[string]int{"port": port, "threads": threads}, nil
}

// headArgs: the head engine's arguments that the server and the engine's dry run
// (measureHead) share, so what is measured is exactly what will be started.
func (a *Agent) headArgs(in StartHeadReq, model, rt, gpuDev string, rpcList []string, threads int) []string {
	if in.Ctx <= 0 {
		in.Ctx = 4096
	}
	args := []string{"-m", model, "-c", strconv.Itoa(in.Ctx), "-np", "1", "-t", strconv.Itoa(threads), "-fit", "off", "-lv", "4"}
	if in.UBatch > 0 {
		args = append(args, "-ub", strconv.Itoa(in.UBatch))
	}
	if in.Split != "" && in.NGL > 0 {
		args = append(args, "-ts", in.Split)
	}
	if (in.SplitMode == "row" || in.SplitMode == "tensor") && len(rpcList) > 0 && in.NGL > 0 {
		args = append(args, "-sm", in.SplitMode)
	}
	args = append(args, placementArgs(in.NGL, in.ExpertCPU, in.KVKeyQ8, in.KVValQ8, in.OpOffload)...)
	if in.OutputCPU && in.NGL > 0 {
		// Each -ot adds a rule and names are matched with regex_search (llama.cpp b12728
		// common/arg.cpp:241, src/llama-model-loader.cpp:1333), hence the anchors.
		args = append(args, "-ot", `^output\.weight$=CPU`)
	}
	args = append(args, safeSampling(in.Sampling)...)
	if in.MTP {
		// The model's own predictor guesses words ahead; a guess costs one more pass of a small
		// layer, unlike guessing from earlier text (see startHead). Qwen3.6 on Monolith
		// (2026-11-28): 22.2 instead of 12.5 words a second where the text follows what came
		// before, 11.7 instead of 12.3 on new text, 42 to 99 in 100 guesses kept.
		args = append(args, "--spec-type", "draft-mtp")
	}
	// The helpers must be named before the device list: the engine only knows the names
	// RPC0, RPC1, ... once it has read --rpc.
	if len(rpcList) > 0 {
		args = append(args, "--rpc", strings.Join(rpcList, ","))
	}
	if gpuDev != "" || strings.Contains(filepath.Base(rt), "cuda") || strings.Contains(filepath.Base(rt), "vulkan") {
		// Name every device to use, in the plan's order: the helpers' devices, then the one
		// local card. Otherwise the engine would also pick up graphics built into the
		// processor or a second card the plan does not know about.
		var devs []string
		for i := 0; i < in.RPCDevices; i++ {
			devs = append(devs, "RPC"+strconv.Itoa(i))
		}
		// The card only when the plan puts layers on it. With none there, the engine would
		// still copy every weight to the card for long prompts and reserve room for that:
		// 14.4 GB on a 4 GB card (Inkling 2 at 32k, measured), which Windows quietly spills
		// into system memory, slowing prompt reading to a crawl.
		if gpuDev != "" && in.NGL > 0 {
			devs = append(devs, gpuDev)
		}
		if len(devs) == 0 {
			devs = []string{"none"}
		}
		args = append(args, "-dev", strings.Join(devs, ","))
	}
	return args
}

func (a *Agent) startHead(in StartHeadReq) (any, error) {
	if in.MLX {
		return a.startMLX(in)
	}
	if in.Magnitude {
		return a.startMagnitude(in)
	}
	if in.Stream {
		return a.startStream(in)
	}
	a.procStart.Lock()
	defer a.procStart.Unlock()
	a.mu.Lock()
	epoch := a.procEpoch
	rt, old, gpuDev := a.rtDir, a.head, a.gpuDev
	oldL := a.listeners
	a.listeners = nil
	a.mu.Unlock()
	if rt == "" {
		return nil, errors.New("the AI engine is not installed yet")
	}
	old.Stop()
	for _, l := range oldL {
		l.Close()
	}
	model := a.modelPath(in.File)
	if _, err := os.Stat(model); err != nil {
		return nil, errors.New("the model file is not on this computer")
	}
	// The image add-on, only when the start names one (so the plan counted it): from the
	// model's repository, or the one next to a model found in another app's folder.
	mmproj := ""
	if in.Vision != nil && in.Vision.URL != "" {
		dst := filepath.Join(a.dir, "models", filepath.Base(in.Vision.File))
		if err := downloadFile(withHFKey(a.jobCtx("vision"), in.HFKey), in.Vision.URL, dst, in.Vision.Size, in.Vision.SHA256, 8, nil); err != nil {
			return nil, fmt.Errorf("the model's image add-on: %w", err)
		}
		mmproj = dst
	} else if in.Vision != nil {
		mmproj, _ = a.foundVision(in.File)
	}
	rpcList, listeners, err := a.rpcTunnels(in.Workers)
	if err != nil {
		return nil, err
	}
	api, err := freePort()
	if err != nil {
		for _, l := range listeners {
			l.Close()
		}
		return nil, err
	}
	info := a.Info()
	if in.NGL > 0 {
		if unsafe, why := metalPressureUnsafe(info); unsafe {
			for _, l := range listeners {
				l.Close()
			}
			return nil, errors.New(why)
		}
	}
	threads := threadsFor(info, in.AllThreads)
	args := a.headArgs(in, model, rt, gpuDev, rpcList, threads)
	// What only the server takes (the engine's dry run, measureHead, refuses these).
	args = append(args, a.headServerArgs(info, model, api, mmproj, in.VisionCPU, len(rpcList))...)
	a.mu.Lock()
	if a.procEpoch != epoch {
		a.mu.Unlock()
		for _, l := range listeners {
			l.Close()
		}
		return nil, errors.New("stopped")
	}
	a.vision = mmproj != ""
	a.mu.Unlock()
	p, err := a.startProc("head", rt, findBin(rt, "llama-server"), args, false, info.Limits.Pedal < 100)
	if err != nil {
		for _, l := range listeners {
			l.Close()
		}
		return nil, err
	}
	a.mu.Lock()
	if a.procEpoch != epoch {
		a.mu.Unlock()
		p.Stop()
		for _, l := range listeners {
			l.Close()
		}
		return nil, errors.New("stopped")
	}
	a.head, a.apiPort, a.listeners, a.headLog = p, api, listeners, p.logPath
	a.mu.Unlock()
	a.note("Loading the model", 0, 0)
	return map[string]int{"port": api, "threads": threads}, nil
}

// startStream runs a model with InferSSD on this computer alone.
func (a *Agent) startStream(in StartHeadReq) (any, error) {
	a.procStart.Lock()
	defer a.procStart.Unlock()
	a.mu.Lock()
	epoch := a.procEpoch
	dir, old, oldL := a.streamDir, a.head, a.listeners
	a.listeners = nil
	a.vision = false
	a.mu.Unlock()
	bin := streamBin(dir)
	if dir == "" || bin == "" {
		return nil, errors.New("the disk-streaming engine is not installed yet")
	}
	old.Stop()
	for _, l := range oldL {
		l.Close()
	}
	model := a.modelPath(in.File)
	if _, err := os.Stat(model); err != nil {
		return nil, errors.New("the model file is not on this computer")
	}
	api, err := freePort()
	if err != nil {
		return nil, err
	}
	info := a.Info()
	if unsafe, why := metalPressureUnsafe(info); unsafe {
		return nil, errors.New(why)
	}
	// The pedal sets how much memory InferSSD's caches may take. The rest of the model stays
	// on the disk and is read as needed.
	cpu, gpu, unified := offer(info, 0)
	budgetBytes := cpu
	if unified && gpu > budgetBytes {
		budgetBytes = gpu
	}
	budget := budgetBytes >> 20
	if budget < 1024 {
		budget = 1024
	}
	// InferSSD keeps the part of the model used for every word on the graphics card and
	// refuses to load when it does not fit (seen with a 4 GB card and a 4 GB part). Then run
	// without the card: processor and memory only.
	noGPU := gpu == 0 || (in.DenseBytes > 0 && gpu < in.DenseBytes+(512<<20))
	a.mu.Lock()
	if a.procEpoch != epoch {
		a.mu.Unlock()
		return nil, errors.New("stopped")
	}
	a.streamNoGPU = noGPU
	a.mu.Unlock()
	a.pruneStreamRuns()
	p, err := a.startProc("head", dir, bin, streamArgs(model, api, in.Ctx, budget, noGPU), false, info.Limits.Pedal < 100)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.procEpoch != epoch {
		a.mu.Unlock()
		p.Stop()
		return nil, errors.New("stopped")
	}
	a.head, a.apiPort, a.links, a.headLog = p, api, nil, p.logPath
	a.mu.Unlock()
	a.note("Loading the model (the first start measures this computer's disk, one to three minutes)", 0, 0)
	return map[string]int{"port": api}, nil
}

// Status reports what is running here.
func (a *Agent) Status() AgentStatus {
	a.mu.Lock()
	s := AgentStatus{RPC: a.rpc.Running(), Head: a.head.Running(), Msg: a.status, Done: a.done, Total: a.total, Guard: a.guard, Vision: a.vision}
	if len(a.links) > 0 {
		s.Links = map[string]string{}
		for k, v := range a.links {
			s.Links[k] = v
		}
	}
	api, head, headLog, rpcLog := a.apiPort, a.head, a.headLog, a.rpcLog
	a.mu.Unlock()
	if s.Head {
		c := http.Client{Timeout: 2 * time.Second}
		if res, err := c.Get("http://127.0.0.1:" + strconv.Itoa(api) + "/health"); err == nil {
			s.Ready = res.StatusCode == 200
			res.Body.Close()
		}
	}
	if headLog != "" {
		s.HeadLog = tailFile(headLog, 6000)
		if s.Ready && head != nil {
			s.FullLog = headFile(headLog, 200000)
		}
	}
	if rpcLog != "" {
		s.WorkerLog = tailFile(rpcLog, 6000)
	}
	return s
}

// Stop ends every engine process and any download in progress.
func (a *Agent) Stop() {
	a.mu.Lock()
	a.procEpoch++
	// The main model's jobs only: crew members', the helper's, and background pre-fetches go on.
	for k, c := range a.jobs {
		owner := a.jobOwner[k]
		if !strings.HasPrefix(owner, "aux:") && !strings.HasPrefix(owner, "prefetch:") {
			c()
			delete(a.jobs, k)
			delete(a.jobOwner, k)
		}
	}
	rpc, head, ls := a.rpc, a.head, a.listeners
	a.rpc, a.head, a.listeners, a.links = nil, nil, nil, nil
	a.apiPort, a.rpcPort = 0, 0
	a.vision = false
	a.status, a.done, a.total = "", 0, 0
	a.mu.Unlock()
	a.stopLocalSeed()
	head.Stop()
	rpc.Stop()
	for _, l := range ls {
		l.Close()
	}
}

// localPort is where a tunnel for the given target ends on this computer.
func (a *Agent) localPort(target string) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch target {
	case "rpc":
		if a.rpc.Running() {
			return a.rpcPort, nil
		}
	case "api":
		if a.head.Running() {
			return a.apiPort, nil
		}
	case "seed":
		if a.seedPort > 0 {
			return a.seedPort, nil
		}
	default:
		if p, ok := a.auxPortLocked(target); ok {
			return p, nil
		}
	}
	return 0, fmt.Errorf("nothing is running for %q here", target)
}

// StorageReport says what Potluck keeps on this computer's disk.
type StorageReport struct {
	Dir    string      `json:"dir"` // put model files here to use them
	Models []ModelFile `json:"models"`
	Cache  int64       `json:"cache"`  // this computer's share of models it helps with
	Engine int64       `json:"engine"` // the AI engine programs
	Free   int64       `json:"free"`
}

// ModelFile is one downloaded model, or one found on this computer (Found: where it is).
type ModelFile struct {
	File      string `json:"file"`
	Size      int64  `json:"size"`
	DoneBytes int64  `json:"doneBytes,omitempty"`
	Resumable bool   `json:"resumable,omitempty"`
	Complete  bool   `json:"complete"`
	Found     string `json:"found,omitempty"`
	// AddOn: not a model but a helper file of one (an image add-on, a draft model): listed
	// for its disk space, never offered to run.
	AddOn bool `json:"addOn,omitempty"`
}

func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, e := d.Info(); e == nil && info.Mode().IsRegular() {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

// Storage lists what is on disk here.
func (a *Agent) Storage() StorageReport {
	cacheSize := dirSize(filepath.Join(a.dir, "cache")) + dirSize(filepath.Join(a.dir, "slot-cache"))
	r := StorageReport{Dir: filepath.Join(a.dir, "models"), Cache: cacheSize, Engine: dirSize(filepath.Join(a.dir, "runtime")), Free: int64(diskFree(a.dir))}
	_ = os.MkdirAll(r.Dir, 0o755)
	ents, _ := os.ReadDir(filepath.Join(a.dir, "models"))
	for _, e := range ents {
		name := e.Name()
		info, err := e.Info()
		if err != nil || e.IsDir() {
			continue
		}
		switch {
		case strings.HasSuffix(name, ".gguf"):
			r.Models = append(r.Models, ModelFile{File: name, Size: info.Size(), Complete: true, AddOn: notAModel.MatchString(name)})
		case strings.HasSuffix(name, ".gguf.part"):
			base := strings.TrimSuffix(name, ".part")
			var doneBytes int64
			const chunk = int64(32 << 20)
			if pb, err := os.ReadFile(filepath.Join(a.dir, "models", base+".progress")); err == nil && len(pb) > 0 {
				for i, ch := range pb {
					if ch == '1' {
						doneBytes += chunkLen(i, chunk, info.Size())
					}
				}
			}
			r.Models = append(r.Models, ModelFile{File: base, Size: info.Size(), DoneBytes: doneBytes})
		}
	}
	// Models other apps keep: listed, not counted as Potluck's own disk use.
	found := a.cfg.Get().Found
	for name, path := range found {
		if otherPart.MatchString(name) && !firstPart.MatchString(name) {
			continue
		}
		var size int64
		if m := firstPart.FindStringSubmatch(name); m != nil {
			for n, p := range found {
				if otherPart.ReplaceAllString(n, "") == otherPart.ReplaceAllString(name, "") {
					if st, err := os.Stat(p); err == nil {
						size += st.Size()
					}
				}
			}
		} else if st, err := os.Stat(path); err == nil {
			size = st.Size()
		} else {
			continue // gone: the other app removed it
		}
		r.Models = append(r.Models, ModelFile{File: name, Size: size, Complete: true, Found: path})
	}
	sort.Slice(r.Models, func(i, j int) bool { return r.Models[i].File < r.Models[j].File })
	return r
}

// pruneEngines removes old llama.cpp engine builds other than the one in use, so old versions
// do not pile up, while preserving companion runtimes (glibc, InferSSD, and Magnitude).
func (a *Agent) pruneEngines(keep string) {
	root := filepath.Join(a.dir, "runtime")
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		name := e.Name()
		low := strings.ToLower(name)
		if !e.IsDir() || name == "glibc" || strings.HasPrefix(low, "inferssd-") || strings.HasPrefix(low, "magnitude") {
			continue
		}
		if p := filepath.Join(root, name); p != keep {
			_ = os.RemoveAll(p)
		}
	}
}

var localSplit = regexp.MustCompile(`-(\d{5})-of-(\d{5})\.gguf$`)

// localPartPaths returns the ordered disk paths for a local single-file or split GGUF model.
func (a *Agent) localPartPaths(file string) ([]string, error) {
	dir := filepath.Join(a.dir, "models")
	names := []string{file}
	if m := localSplit.FindStringSubmatch(file); m != nil {
		n, _ := strconv.Atoi(m[2])
		if n < 1 || n > 256 {
			return nil, fmt.Errorf("invalid split model part count (%d)", n)
		}
		names = nil
		for i := 1; i <= n; i++ {
			names = append(names, localSplit.ReplaceAllString(file, fmt.Sprintf("-%05d-of-%s.gguf", i, m[2])))
		}
	}
	paths := make([]string, 0, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		if a.isFound(name) {
			path = a.modelPath(name)
		}
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("%s is missing from the models folder", name)
		}
		paths = append(paths, path)
	}
	return paths, nil
}

// localHeader reads the blueprint of a model file in this computer's models folder,
// following the other files when the model comes in several pieces.
func (a *Agent) localHeader(file string) (*ModelInfo, error) {
	paths, err := a.localPartPaths(file)
	if err != nil {
		return nil, err
	}
	var infos []*ModelInfo
	for i, path := range paths {
		hint := 0
		if i > 0 {
			hint = infos[0].Layers
		}
		info, err := readHeaderFile(path, hint)
		if err != nil {
			return nil, fmt.Errorf("%s does not look like a model file: %w", filepath.Base(path), err)
		}
		infos = append(infos, info)
	}
	return mergeParts(infos), nil
}

// rpcTunnels opens one local port per helper. The engine connects to these; each connection
// is carried to that helper through the main computer's encrypted link.
func (a *Agent) rpcTunnels(workers []string) ([]string, []net.Listener, error) {
	var rpcList []string
	var listeners []net.Listener
	for _, w := range workers {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			for _, l := range listeners {
				l.Close()
			}
			return nil, nil, err
		}
		listeners = append(listeners, l)
		rpcList = append(rpcList, "127.0.0.1:"+strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
		go func(l net.Listener, w string) {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go func() {
					t, err := a.dialPeer(w, "rpc")
					if err != nil {
						c.Close()
						return
					}
					pipe(c, t)
				}()
			}
		}(l, w)
	}
	return rpcList, listeners, nil
}

// foundVision is the image add-on next to a model found in another app's folder (LM Studio
// and others keep one model per folder, with its add-on beside it). Potluck's own models
// folder holds every downloaded model's add-on side by side, so nothing there is guessed: a
// model Potluck downloaded names its own add-on.
func (a *Agent) foundVision(name string) (string, int64) {
	if !a.isFound(name) {
		return "", 0
	}
	dir := filepath.Dir(a.modelPath(name))
	if dir == filepath.Join(a.dir, "models") {
		return "", 0
	}
	found, _ := filepath.Glob(filepath.Join(dir, "mmproj*.gguf"))
	sort.Strings(found)
	for _, pref := range []string{"f16", "bf16", ""} { // as for downloads: full precision first
		for _, p := range found {
			if strings.HasSuffix(strings.ToLower(p), pref+".gguf") {
				if st, err := os.Stat(p); err == nil {
					return p, st.Size()
				}
			}
		}
	}
	return "", 0
}

// slotCacheDir is where llama-server persists saved KV/prompt slot files on SSD so tasks
// can resume or switch without re-reading the entire prompt history.
func (a *Agent) slotCacheDir() string {
	if a == nil || a.dir == "" {
		return ""
	}
	dir := filepath.Join(a.dir, "slot-cache")
	_ = os.MkdirAll(dir, 0o700)
	return dir
}

// headServerArgs builds the llama-server-only flags appended after headArgs: bind address,
// alias, vision projector, SSD slot cache path, and dynamic prompt-cache RAM sizing.
func (a *Agent) headServerArgs(info NodeInfo, model string, api int, mmproj string, visionCPU bool, rpcCount int) []string {
	args := []string{"--host", "127.0.0.1", "--port", strconv.Itoa(api),
		// Name the model in API answers by its file name, not the full path on this disk.
		"--alias", strings.TrimSuffix(filepath.Base(model), ".gguf")}
	if mmproj != "" {
		args = append(args, "--mmproj", mmproj)
		if visionCPU {
			args = append(args, "--no-mmproj-offload") // the card's room went to the conversation
		}
	}
	if slotDir := a.slotCacheDir(); slotDir != "" {
		args = append(args, "--slot-save-path", slotDir)
	}
	if rpcCount > 0 {
		// With networked helpers, rolling back checkpoints traverses RPC; keep RAM checkpoints off
		// while still allowing explicit SSD slot saves via --slot-save-path.
		args = append(args, "-ctxcp", "0", "-cram", "0")
	} else {
		args = append(args, "-cram", strconv.Itoa(cacheRAMMiBFor(info.RAMTotal, info.RAMAvail)))
		args = append(args, "-ctxcp", strconv.Itoa(ctxCheckpointsFor(info.RAMTotal, info.RAMAvail)))
	}
	return args
}

// cacheRAMMiB scales prompt-cache RAM dynamically with system memory instead of clamping at 2 GiB.
func cacheRAMMiB(ramTotal uint64) int {
	return cacheRAMMiBFor(ramTotal, 0)
}

// cacheRAMMiBFor scales -cram dynamically with available RAM (or total RAM when avail is unknown),
// with a 512 MiB floor and no arbitrary 2 GiB cap so 64–128+ GB machines can cache full prompts.
func cacheRAMMiBFor(ramTotal, ramAvail uint64) int {
	var mib int
	if ramAvail > 0 {
		// Up to an eighth of currently available RAM.
		mib = int((ramAvail / 8) >> 20)
	} else {
		// Fallback when only total RAM is known: an eighth of total RAM.
		mib = int((ramTotal / 8) >> 20)
	}
	return max(512, mib)
}

// ctxCheckpointsFor scales -ctxcp dynamically with available memory instead of fixing at 4.
func ctxCheckpointsFor(ramTotal, ramAvail uint64) int {
	mem := ramAvail
	if mem == 0 {
		mem = ramTotal
	}
	gib := int(mem >> 30)
	return max(4, min(32, gib/4))
}
