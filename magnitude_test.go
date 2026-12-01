package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestMagnitudeChoiceAndSupport(t *testing.T) {
	if id, ok := magnitudeChoice("magnitude:pc"); !ok || id != "pc" {
		t.Fatalf("magnitudeChoice(magnitude:pc) = %q, %v", id, ok)
	}
	if _, ok := magnitudeChoice("stream:pc"); ok {
		t.Fatal("stream:pc should not match magnitudeChoice")
	}
	if _, ok := magnitudeChoice("pc"); ok {
		t.Fatal("plain id should not match magnitudeChoice")
	}

	if ok, _ := magnitudeSupported(nil); ok {
		t.Fatal("nil model should not be supported")
	}
	dense := &ModelInfo{Arch: "llama", Layers: 32, LayerBytes: make([]int64, 32)}
	if ok, why := magnitudeSupported(dense); ok || !strings.Contains(why, "dense") {
		t.Fatalf("dense model should be rejected, got ok=%v why=%q", ok, why)
	}
	byArch := &ModelInfo{Arch: "qwen35moe", Layers: 40}
	if ok, why := magnitudeSupported(byArch); !ok {
		t.Fatalf("qwen35moe should be supported, got why=%q", why)
	}
	byExperts := &ModelInfo{Arch: "custom-arch", Layers: 2, ExpertBytes: []int64{1 << 30, 1 << 30}}
	if ok, why := magnitudeSupported(byExperts); !ok {
		t.Fatalf("model with ExpertBytes should be supported, got why=%q", why)
	}
}

func TestMagnitudeBinDiscovery(t *testing.T) {
	dir := t.TempDir()
	name := "magnitude"
	if runtime.GOOS == "windows" {
		name = "magnitude.exe"
	}

	// 1. Discovers binary inside <dataDir>/runtime/magnitude-0.1/bin/magnitude.
	rtBin := filepath.Join(dir, "runtime", "magnitude-0.1", "bin", name)
	if err := os.MkdirAll(filepath.Dir(rtBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rtBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POTLUCK_MAGNITUDE_BIN", "")
	if got := magnitudeBin("", dir); got != rtBin {
		t.Fatalf("runtime discovery = %q, want %q", got, rtBin)
	}

	// 2. POTLUCK_MAGNITUDE_BIN overrides runtime discovery.
	envBin := filepath.Join(dir, "env-"+name)
	if err := os.WriteFile(envBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POTLUCK_MAGNITUDE_BIN", envBin)
	if got := magnitudeBin("", dir); got != envBin {
		t.Fatalf("env override = %q, want %q", got, envBin)
	}

	// 3. Explicit Config.MagnitudePath overrides env and runtime.
	cfgBin := filepath.Join(dir, "cfg-"+name)
	if err := os.WriteFile(cfgBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := magnitudeBin(cfgBin, dir); got != cfgBin {
		t.Fatalf("cfg override = %q, want %q", got, cfgBin)
	}
}

func TestPlanMagnitude(t *testing.T) {
	moe := &ModelInfo{
		Arch:        "qwen35moe",
		Layers:      40,
		FileSize:    80 << 30,
		LayerBytes:  slices.Repeat([]int64{2 << 30}, 40),
		ExpertBytes: slices.Repeat([]int64{1500 << 20}, 40),
	}
	pc := PlanNode{
		ID:          "pc",
		Name:        "Monolith",
		CPUBytes:    24 << 30,
		GPUBytes:    4 << 30,
		DiskFree:    200 << 30,
		MagnitudeOK: true,
	}
	p := planMagnitude(moe, pc, false)
	if !p.Fits || !p.Magnitude || !p.Solo || p.Head != "pc" || p.Overflow <= 0 || p.Machines != 1 {
		t.Fatalf("expected fitting magnitude plan with overflow, got %+v", p)
	}

	// Low disk rejected unless file is already on disk.
	tight := pc
	tight.DiskFree = 20 << 30
	if p := planMagnitude(moe, tight, false); p.Fits || p.Reason == "" {
		t.Fatalf("expected disk refusal when not on disk, got %+v", p)
	}
	if p := planMagnitude(moe, tight, true); !p.Fits {
		t.Fatalf("expected fit when file already on disk, got %+v", p)
	}

	// Missing Magnitude binary rejected with clear reason.
	noMag := pc
	noMag.MagnitudeOK = false
	if p := planMagnitude(moe, noMag, false); p.Fits || !strings.Contains(p.Reason, "Magnitude") {
		t.Fatalf("expected missing binary refusal, got %+v", p)
	}

	// Dense model rejected.
	dense := &ModelInfo{Arch: "llama", Layers: 32, FileSize: 8 << 30, LayerBytes: slices.Repeat([]int64{256 << 20}, 32)}
	if p := planMagnitude(dense, pc, false); p.Fits || !strings.Contains(p.Reason, "dense") {
		t.Fatalf("expected dense model refusal, got %+v", p)
	}
}

func TestMagnitudeArgsEnvAndHostPlanFor(t *testing.T) {
	args := magnitudeArgs("/models/qwen.gguf", 18080, 32768, 16384, 8)
	want := []string{"serve", "--model", "/models/qwen.gguf", "--host", "127.0.0.1", "--port", "18080", "--ctx-size", "32768", "--memory-budget-mib", "16384", "--threads", "8"}
	if !slices.Equal(args, want) {
		t.Fatalf("magnitudeArgs = %v, want %v", args, want)
	}

	dir := t.TempDir()
	cfg := loadConfig(dir)
	fakeBin := filepath.Join(dir, "magnitude")
	if runtime.GOOS == "windows" {
		fakeBin += ".exe"
	}
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *Config) {
		c.Limits = Limits{Enabled: true, Pedal: 100}
		c.MagnitudePath = fakeBin
	})

	a := &Agent{dir: dir, cfg: cfg, info: NodeInfo{ID: "self", Name: "Box", Cores: 8, RAMTotal: 32 << 30, RAMAvail: 24 << 30, DiskFree: 200 << 30}}
	env := a.magnitudeEnv()
	if !slices.Contains(env, "MAGNITUDE_HOME="+filepath.Join(dir, "magnitude-home")) {
		t.Fatalf("magnitudeEnv missing MAGNITUDE_HOME: %v", env)
	}

	// ensure_magnitude succeeds when configured.
	if res, err := a.Handle("ensure_magnitude", nil); err != nil {
		t.Fatalf("ensure_magnitude failed: %v", err)
	} else if m, ok := res.(map[string]string); !ok || m["bin"] != fakeBin {
		t.Fatalf("ensure_magnitude returned %#v, want bin=%q", res, fakeBin)
	}

	// Host.bestMagnitude and Host.planFor("magnitude:self") select the node cleanly.
	h := &Host{
		a:   a,
		cfg: cfg,
		id:  &Identity{FP: "self"},
		nodes: map[string]*Node{
			"self": {
				Online: true,
				IsMain: true,
				Info: NodeInfo{
					ID:            "self",
					Name:          "Box",
					Cores:         8,
					RAMTotal:      32 << 30,
					RAMAvail:      24 << 30,
					DiskFree:      200 << 30,
					Limits:        Limits{Enabled: true, Pedal: 100},
					MagnitudePath: fakeBin,
				},
			},
		},
	}
	moe := &ModelInfo{
		Arch:        "qwen35moe",
		Layers:      40,
		FileSize:    60 << 30,
		LayerBytes:  slices.Repeat([]int64{1500 << 20}, 40),
		ExpertBytes: slices.Repeat([]int64{1200 << 20}, 40),
	}
	best := h.bestMagnitude(moe, "")
	if best == nil || !best.Fits || !best.Magnitude || best.Head != "self" {
		t.Fatalf("bestMagnitude = %+v", best)
	}
	planned := h.planFor(moe, "magnitude:self", "")
	if !planned.Fits || !planned.Magnitude || planned.Head != "self" {
		t.Fatalf("planFor(magnitude:self) = %+v", planned)
	}
	if layout := layoutName(planned); layout != "Box, with Magnitude" {
		t.Fatalf("layoutName = %q, want %q", layout, "Box, with Magnitude")
	}

	// measureHead refuses Magnitude plans cleanly (same as InferSSD).
	if _, err := a.measureHead(StartHeadReq{Magnitude: true}); err == nil {
		t.Fatal("measureHead should reject Magnitude mode")
	}

	// startMagnitude launches the configured binary against a present model file and Stop cleans it up.
	if runtime.GOOS != "windows" {
		modelFile := filepath.Join(dir, "models", "test-moe.gguf")
		if err := os.MkdirAll(filepath.Dir(modelFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(modelFile, []byte("GGUF"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := a.startHead(StartHeadReq{File: "test-moe.gguf", Ctx: 16384, Magnitude: true})
		if err != nil {
			t.Fatalf("startHead(Magnitude) failed: %v", err)
		}
		defer a.Stop()
		m, ok := out.(map[string]int)
		if !ok || m["port"] <= 0 {
			t.Fatalf("unexpected startHead result: %#v", out)
		}
	}
}
