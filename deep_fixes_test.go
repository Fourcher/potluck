package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCardTrunkCountsPerLayerKVCache(t *testing.T) {
	// 24-layer MoE model where each layer has a 50 MiB trunk, 400 MiB experts, and 80 MiB KV at 32k.
	const mib = int64(1) << 20
	m := &ModelInfo{
		Layers:      24,
		OtherBytes:  512 * mib,
		OutputBytes: 256 * mib,
		LayerBytes:  slices.Repeat([]int64{450 * mib}, 24),
		ExpertBytes: slices.Repeat([]int64{400 * mib}, 24),
		KVHeads:     []int{8},
		KeyLen:      128,
		ValLen:      128,
	}
	head := PlanNode{ID: "mono", Name: "Monolith", CPUBytes: 24 << 30, GPUBytes: 2048 * mib, HasGPU: true}

	m.PlanCtx = 4096
	small := planTrunk(m, head)
	m.PlanCtx = 65536
	large := planTrunk(m, head)

	if large.card >= small.card {
		t.Fatalf("card-trunk ignored KV cache growth: 4k fit %d layers, 64k fit %d layers", small.card, large.card)
	}
	// Verify card trunk + KV of chosen layers never exceeds card budget.
	kv := m.ContextBytes(65536)
	var usedCard int64 = trunkOverhead + m.OutputBytes
	for l := m.Layers - large.card; l < m.Layers; l++ {
		usedCard += m.trunkBytes(l) + kv[l]
	}
	if usedCard > head.GPUBytes {
		t.Fatalf("card-trunk overcommitted card: used %d MiB > %d MiB", usedCard>>20, head.GPUBytes>>20)
	}
}

func TestFitStartEnforcesUnifiedMemoryBudget(t *testing.T) {
	// Simulate an Apple Silicon 16 GB Mac where Metal reports 12124 MiB "free" even though
	// Potluck's real offered unified budget is only 7500 MiB.
	measure := func(node string, r StartHeadReq) (MeasureRes, error) {
		ctxMiB := int64(r.Ctx) / 16
		return MeasureRes{
			Devices: []DevMem{{Name: "MTL0 (Apple M4)", Total: 12124, Free: 12124, Self: 6000 + ctxMiB}},
			Host:    DevMem{Name: "Host", Self: 200},
		}, nil
	}
	req := StartHeadReq{Ctx: 32768, NGL: 999}
	// At 32k: 6000 + 2048 + 200 + 768 = 9016 > 7500 (too big)
	// At 16k: 6000 + 1024 + 200 + 768 = 7992 > 7500 (too big)
	// At 8k:  6000 + 512 + 200 + 768  = 7480 <= 7500 (fits!)
	got := fitStart(measure, "mac", req, true, 0, nil, map[string]int64{unifiedBudget: 7500})
	if !got.Measured || got.Short > 0 || got.Ctx != 8192 {
		t.Fatalf("expected unified budget to shrink context to 8192, got %+v", got)
	}

	// Under tight unified budget (6500 MiB), nothing fits and start must be refused.
	refused := fitStart(measure, "mac", req, true, 0, nil, map[string]int64{unifiedBudget: 6500})
	if !refused.Measured || refused.Short <= 0 {
		t.Fatalf("expected tight unified budget to refuse start, got %+v", refused)
	}
}

func TestRoomForOneUnifiedMemoryProtection(t *testing.T) {
	const gib = uint64(1) << 30
	// Simulate 16 GB Mac mini at 22% free RAM (the exact state of the Nov 23 GPU panic).
	mac := NodeInfo{
		RAMTotal: 16 * gib,
		RAMAvail: 16 * gib * 22 / 100, // ~3.5 GiB
		Limits:   Limits{Pedal: 100, Enabled: true},
		GPUs:     []GPU{{Unified: true, Usable: true, Backend: "metal", VRAMTotal: 12124 << 20, VRAMFree: 12124 << 20}},
	}
	adj := roomForOne(mac)
	if adj.RAMAvail > 10*gib {
		t.Fatalf("roomForOne over-inflated pressured 16 GB Mac RAMAvail to %s", humanBytes(int64(adj.RAMAvail)))
	}
	_, gpu, uni := offer(adj, 0)
	if !uni || gpu > 7<<30 {
		t.Fatalf("pressured 16 GB Mac offered %s to Metal (unsafe)", humanBytes(gpu))
	}

	// Even on a clean 16 GB Mac with 10 GiB free, unified offer stays safely under Metal limit - 1 GiB.
	clean := mac
	clean.RAMAvail = 14 * gib
	_, gpuClean, _ := offer(clean, 0)
	if gpuClean > (12124<<20)-(1024<<20) {
		t.Fatalf("clean 16 GB Mac offered %s, exceeding Metal limit - 1 GiB headroom", humanBytes(gpuClean))
	}
}

func TestWorkReportedSkipsPinnedHostBuffers(t *testing.T) {
	log := strings.Join([]string{
		"sched_reserve:      CUDA0 compute buffer size =  1420.50 MiB",
		"sched_reserve:  CUDA_Host compute buffer size = 15234.00 MiB",
		"sched_reserve: Vulkan_Host compute buffer size = 12000.00 MiB",
		"sched_reserve:        CPU compute buffer size =   250.00 MiB",
	}, "\n")
	got := workReported(log)
	want := int64(1420.50 * (1 << 20))
	if got != want {
		t.Fatalf("workReported = %d (%d MiB), want %d (%d MiB)", got, got>>20, want, want>>20)
	}
}

func TestTierReposHardwareSelection(t *testing.T) {
	const gib = int64(1) << 30
	picks := []CatalogPick{
		{Repo: "unsloth/Qwen3.6-35B-A3B-MTP-GGUF"},
		{Repo: "AtomicChat/Inkling-2-Mini-Uncensored-GGUF"},
		{Repo: "unsloth/gemma-4-12B-it-GGUF"},
		{Repo: "unsloth/Qwen3-8B-GGUF"},
		{Repo: "unsloth/Qwen3-4B-Instruct-2507-GGUF"},
		{Repo: "unsloth/Qwen3-30B-A3B-Instruct-2507-GGUF"},
	}

	// 1. 8 GB laptop (~5.5 GiB offered): must try 4B/8B small models first so it never dead-ends.
	laptop8 := tierRepos(5*gib, 5*gib, 1, picks[0].Repo, picks)
	if !strings.Contains(strings.ToLower(laptop8[0]), "4b") {
		t.Fatalf("8 GB tier first pick = %q, want 4B small model", laptop8[0])
	}

	// 2. 16 GB single laptop (~11 GiB offered): Inkling/12B/8B ahead of 35B.
	laptop16 := tierRepos(11*gib, 11*gib, 1, picks[0].Repo, picks)
	idxInk := slices.Index(laptop16, "AtomicChat/Inkling-2-Mini-Uncensored-GGUF")
	idx35B := slices.Index(laptop16, "unsloth/Qwen3.6-35B-A3B-MTP-GGUF")
	if idxInk < 0 || idx35B < 0 || idxInk > idx35B {
		t.Fatalf("16 GB single tier order wrong: %v", laptop16)
	}

	// 3. Pooled multi-node cluster (two 12 GiB nodes = 24 GiB total): non-looped Qwen3.6 ahead of Inkling.
	pooled := tierRepos(12*gib, 24*gib, 2, picks[0].Repo, picks)
	idxQwen := slices.Index(pooled, "unsloth/Qwen3.6-35B-A3B-MTP-GGUF")
	idxInkPool := slices.Index(pooled, "AtomicChat/Inkling-2-Mini-Uncensored-GGUF")
	if idxQwen != 0 || idxInkPool < idxQwen {
		t.Fatalf("pooled cluster tier should prefer non-looped MoE over Inkling: %v", pooled)
	}

	// 4. Workstation (>=24 GiB on one machine): catalog order preserved (Qwen3.6-35B-A3B-MTP first).
	workstation := tierRepos(26*gib, 26*gib, 1, picks[0].Repo, picks)
	if workstation[0] != "unsloth/Qwen3.6-35B-A3B-MTP-GGUF" {
		t.Fatalf("workstation tier first pick = %q, want Qwen3.6 MTP", workstation[0])
	}
}

func TestModelQueueFIFOAndCancel(t *testing.T) {
	q := &modelQueue{}
	rel1, w1, err := q.Acquire(context.Background(), "task")
	if err != nil || w1 != 0 {
		t.Fatalf("first acquire: waited=%v err=%v", w1, err)
	}

	order := make([]string, 0, 2)
	var mu sync.Mutex

	// Start waiter #2 (will be cancelled while waiting) and waiter #3 (must proceed when #1 releases).
	ctx2, cancel2 := context.WithCancel(context.Background())
	err2Ch := make(chan error, 1)
	go func() {
		_, _, err := q.Acquire(ctx2, "chat")
		err2Ch <- err
	}()
	// Wait until #2 is queued.
	for q.Snapshot().Waiting < 1 {
		time.Sleep(5 * time.Millisecond)
	}

	done3 := make(chan struct{})
	go func() {
		rel3, waited, err := q.Acquire(context.Background(), "api")
		if err != nil {
			t.Errorf("waiter 3 failed: %v", err)
			return
		}
		if waited <= 0 {
			t.Errorf("expected waiter 3 to record wait duration")
		}
		mu.Lock()
		order = append(order, "w3")
		mu.Unlock()
		rel3()
		close(done3)
	}()
	for q.Snapshot().Waiting < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	snap := q.Snapshot()
	if snap.Active != 1 || snap.Waiting != 2 || len(snap.Entries) != 3 || snap.Entries[0].Source != "task" || snap.Entries[1].Position != 1 {
		t.Fatalf("unexpected queue snapshot: %+v", snap)
	}

	// Cancel waiter #2 while still queued.
	cancel2()
	if err := <-err2Ch; err == nil {
		t.Fatal("expected cancelled waiter #2 to return context error")
	}
	if s := q.Snapshot(); s.Waiting != 1 {
		t.Fatalf("cancelled waiter was not removed from queue: %+v", s)
	}

	// Release #1 -> #3 must proceed cleanly.
	rel1()
	select {
	case <-done3:
	case <-time.After(5 * time.Second):
		t.Fatal("waiter #3 stalled after #1 released")
	}
	if s := q.Snapshot(); s.Active != 0 || s.Waiting != 0 {
		t.Fatalf("queue not empty after all released: %+v", s)
	}
}

func TestSelfReviewFixes(t *testing.T) {
	// 1. normBase handles trailing slashes and strips query/fragment.
	if got, err := normBase("http://127.0.0.1:8080/v1/?foo=bar#x"); err != nil || got != "http://127.0.0.1:8080/v1" {
		t.Fatalf("normBase got %q err=%v", got, err)
	}
	if got, err := normBase("http://127.0.0.1:8080/api/"); err != nil || got != "http://127.0.0.1:8080/api/v1" {
		t.Fatalf("normBase got %q err=%v", got, err)
	}

	// 2. connRoute rejects malformed ext: model names cleanly with 400.
	dir := t.TempDir()
	h := &Host{a: &Agent{dir: dir}, cfg: loadConfig(dir), nodes: map[string]*Node{}}
	for _, bad := range []string{`{"model":"ext:abc"}`, `{"model":"ext:abc:"}`, `{"model":"ext::gpt-4"}`} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/v1/chat/completions", strings.NewReader(bad))
		w := httptest.NewRecorder()
		if !h.connRoute(w, req) || w.Code != http.StatusBadRequest {
			t.Fatalf("connRoute(%s): code=%d body=%s", bad, w.Code, w.Body.String())
		}
	}

	// 3. GET /potluck/sessions returns [] (not null) when empty.
	st := newSessionStore(h, dir)
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/potluck/sessions", nil)
	w := httptest.NewRecorder()
	st.handle(w, req, true)
	if !strings.Contains(w.Body.String(), `"sessions":[]`) {
		t.Fatalf("empty sessions JSON was %s, want []", w.Body.String())
	}

	// 4. layoutName does not panic on empty shares.
	if got := layoutName(&Plan{Stream: true}); got == "" {
		t.Fatal("layoutName returned empty on empty shares")
	}

	// 5. samplingArgs covers qwen35 / qwen35moe when GGUF omits general.sampling.*.
	args := samplingArgs(&ModelInfo{Arch: "qwen35moe"})
	if !slices.Contains(args, "--temp") || !slices.Contains(args, "--top-p") {
		t.Fatalf("qwen35moe samplingArgs missing maker defaults: %v", args)
	}

	// 6. chatState exposes queue snapshot.
	cs := h.chatState(true)
	if _, ok := cs["queue"]; !ok {
		t.Fatalf("chatState missing queue field: %v", cs)
	}
}

func TestHoldUntilAndHostYield(t *testing.T) {
	now := time.Unix(1800000000, 0)
	dir := t.TempDir()
	holdPath := filepath.Join(dir, "HOLD")

	// Missing file -> inactive.
	if active, _, _ := holdUntil(holdPath, now); active {
		t.Fatal("missing hold file should not be active")
	}
	// Future epoch -> active.
	if err := os.WriteFile(holdPath, []byte("# comment\n1800003600\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if active, until, _ := holdUntil(holdPath, now); !active || until.Unix() != 1800003600 {
		t.Fatalf("future epoch hold: active=%v until=%v", active, until)
	}
	// Expired epoch -> inactive.
	if err := os.WriteFile(holdPath, []byte("1799990000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if active, _, _ := holdUntil(holdPath, now); active {
		t.Fatal("expired epoch hold should not be active")
	}
	// Literal "hold" -> active.
	if err := os.WriteFile(holdPath, []byte("hold\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if active, _, _ := holdUntil(holdPath, now); !active {
		t.Fatal("literal hold should be active")
	}

	// Agent.Info() respects POTLUCK_HOLD_FILE without mutating saved config.
	cfg := loadConfig(dir)
	cfg.Update(func(c *Config) { c.Limits = Limits{Enabled: true, Pedal: 100} })
	a := &Agent{dir: dir, cfg: cfg, info: NodeInfo{Name: "node1", RAMTotal: 16 << 30, RAMAvail: 12 << 30}}
	t.Setenv("POTLUCK_HOLD_FILE", holdPath)
	info := a.Info()
	if info.Limits.Enabled {
		t.Fatal("Agent.Info() must disable lending while POTLUCK_HOLD_FILE is active")
	}
	if !cfg.Get().Limits.Enabled {
		t.Fatal("POTLUCK_HOLD_FILE must not overwrite persisted Config.Limits.Enabled")
	}

	// Host.Yield() clears cluster, crew, helper, asleep/paused/retry cleanly.
	id := &Identity{FP: "self"}
	h := &Host{
		a:   a,
		id:  id,
		cfg: cfg,
		nodes: map[string]*Node{
			"self": {Online: true, IsMain: true, Info: NodeInfo{ID: "self", Name: "Self", Limits: Limits{Enabled: true, Pedal: 100}}},
		},
		cluster: ClusterState{Phase: "running"},
		asleep:  &ModelRef{File: "m.gguf"},
		paused:  &ModelRef{File: "p.gguf"},
		retry:   &ModelRef{File: "r.gguf"},
		crew:    map[string]*CrewMember{"c1": {Name: "c1", Node: "self", Phase: "running"}},
		helper:  helperState{Phase: "ready", Node: "self"},
	}
	rep := h.Yield(false)
	if !rep.StoppedMain || rep.StoppedCrew != 1 || len(rep.NodesCleared) != 1 {
		t.Fatalf("unexpected YieldReport: %+v", rep)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cluster.Phase != "idle" || h.asleep != nil || h.paused != nil || h.retry != nil || len(h.crew) != 0 {
		t.Fatalf("Host.Yield left residual state: phase=%s asleep=%v paused=%v retry=%v crew=%d",
			h.cluster.Phase, h.asleep, h.paused, h.retry, len(h.crew))
	}
	if b, err := json.Marshal(rep); err != nil || len(b) == 0 {
		t.Fatalf("YieldReport marshal failed: %v", err)
	}
}
