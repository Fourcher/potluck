package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestComputeAwareHelperSelectionAndLayerWeighting(t *testing.T) {
	// 24 layers, 1 GiB each. Head holds 8 layers; 16 layers remain for helpers.
	m := &ModelInfo{
		Layers:     24,
		LayerBytes: make([]int64, 24),
	}
	for i := range m.LayerBytes {
		m.LayerBytes[i] = 1 << 30
	}

	// Case 1: Single-helper tie-break prefers higher measured memory bandwidth.
	nodes := []PlanNode{
		{ID: "head", Name: "Head", CPUBytes: 10 << 30, Cores: 8, MemGBs: 100},
		{ID: "slow", Name: "SlowHelper", CPUBytes: 20 << 30, Cores: 4, MemGBs: 25, LinkMs: 2},
		{ID: "fast", Name: "FastHelper", CPUBytes: 20 << 30, Cores: 12, MemGBs: 120, LinkMs: 2},
	}
	p := planLayout(m, nodes, "head")
	if !p.Fits {
		t.Fatalf("expected plan to fit, got reason: %s", p.Reason)
	}
	if len(p.WorkerOrder) != 1 || p.WorkerOrder[0] != "fast" {
		t.Fatalf("expected fastest helper 'fast' on 1-helper tie, got %v", p.WorkerOrder)
	}

	// Case 2: Multi-helper proportional compute weighting when two helpers are both required.
	// Head holds 4 layers -> 20 layers left; each helper can hold up to 14 layers.
	// Fast helper (150 GB/s) should receive more layers than slow helper (50 GB/s).
	nodes2 := []PlanNode{
		{ID: "head", Name: "Head", CPUBytes: 6 << 30, Cores: 8},
		{ID: "slow", Name: "Slow", CPUBytes: 16 << 30, Cores: 4, MemGBs: 50, LinkMs: 1},
		{ID: "fast", Name: "Fast", CPUBytes: 16 << 30, Cores: 8, MemGBs: 150, LinkMs: 1},
	}
	p2 := planLayout(m, nodes2, "head")
	if !p2.Fits {
		t.Fatalf("expected 2-helper plan to fit, got: %s", p2.Reason)
	}
	var slowLayers, fastLayers int
	for _, s := range p2.Shares {
		switch s.ID {
		case "slow":
			slowLayers = s.CPULayers + s.GPULayers
		case "fast":
			fastLayers = s.CPULayers + s.GPULayers
		}
	}
	if fastLayers <= slowLayers {
		t.Fatalf("expected fast helper to hold more layers than slow helper, got fast=%d slow=%d", fastLayers, slowLayers)
	}
}

func TestLinkTierClassificationAndSplitMode(t *testing.T) {
	cases := []struct {
		us     int64
		cabled bool
		addr   string
		want   string
	}{
		{180, true, "169.254.10.2:7717", "cabled"},
		{450, false, "192.168.1.50:7717", "cabled"},
		{1800, false, "192.168.1.50:7717", "lan"},
		{8500, false, "192.168.1.50:7717", "wifi"},
		{12000, false, "100.106.247.25:7717", "tailscale"},
		{65000, false, "8.8.8.8:7717", "wan"},
	}
	for _, tc := range cases {
		if got := classifyLinkTier(tc.us, tc.cabled, tc.addr); got != tc.want {
			t.Errorf("classifyLinkTier(%d, %v, %q) = %q, want %q", tc.us, tc.cabled, tc.addr, got, tc.want)
		}
	}

	if !isCabledInterface("tb0") || !isCabledInterface("thunderbolt0") || !isCabledInterface("usb4_0") || isCabledInterface("en0") || isCabledInterface("bridge0") {
		t.Fatalf("unexpected isCabledInterface classification")
	}

	// Sub-250us cabled GPU-only cluster unlocks row split mode; LAN stays layer split.
	m := &ModelInfo{Layers: 16, LayerBytes: make([]int64, 16)}
	for i := range m.LayerBytes {
		m.LayerBytes[i] = 1 << 30
	}
	cabledNodes := []PlanNode{
		{ID: "head", Name: "MacA", GPUBytes: 10 << 30, Unified: true, HasGPU: true},
		{ID: "w1", Name: "MacB", GPUBytes: 10 << 30, Unified: true, HasGPU: true, Cabled: true, LinkUs: 150, LinkMs: 0.15},
	}
	pc := planLayout(m, cabledNodes, "head")
	if !pc.Fits || pc.SplitMode != "row" {
		t.Fatalf("expected cabled sub-250us GPU cluster to use row splitMode, got fits=%v splitMode=%q", pc.Fits, pc.SplitMode)
	}
	lanNodes := []PlanNode{
		{ID: "head", Name: "MacA", GPUBytes: 10 << 30, Unified: true, HasGPU: true},
		{ID: "w1", Name: "MacB", GPUBytes: 10 << 30, Unified: true, HasGPU: true, Cabled: false, LinkUs: 1500, LinkMs: 1.5},
	}
	pl := planLayout(m, lanNodes, "head")
	if !pl.Fits || pl.SplitMode != "layer" {
		t.Fatalf("expected LAN cluster to use layer splitMode, got fits=%v splitMode=%q", pl.Fits, pl.SplitMode)
	}
}

func TestLocalSeedHandlerAndSeedCache(t *testing.T) {
	dir := t.TempDir()
	part0 := filepath.Join(dir, "demo-00001-of-00002.gguf")
	part1 := filepath.Join(dir, "demo-00002-of-00002.gguf")
	data0 := bytes.Repeat([]byte("A"), 64*1024)
	data1 := bytes.Repeat([]byte("B"), 64*1024)
	if err := os.WriteFile(part0, data0, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part1, data1, 0o644); err != nil {
		t.Fatal(err)
	}
	token, err := newLocalSeedToken()
	if err != nil || len(token) != 64 {
		t.Fatalf("bad token: %q err=%v", token, err)
	}
	srv := httptest.NewServer(localSeedHandler([]string{part0, part1}, token))
	defer srv.Close()

	// Reject missing or wrong token.
	res, err := http.Get(srv.URL + "/part/0")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", res.StatusCode)
	}

	// Pull slices via seedCache with token and stable cache keys.
	cacheDir := filepath.Join(dir, "rpc-cache")
	items := []SeedItem{
		{URL: srv.URL + "/part/0", Key: "local:head:demo:0#1024+4096", Off: 1024, Size: 4096},
		{URL: srv.URL + "/part/1", Key: "local:head:demo:1#2048+8192", Off: 2048, Size: 8192},
	}
	if err := seedCache(withSeedToken(context.Background(), token), srv.URL+"/part/0", cacheDir, items, 2, nil); err != nil {
		t.Fatalf("seedCache failed: %v", err)
	}
	// Verify FNV-1a named cache files and seeded.json stable keys.
	b, err := os.ReadFile(filepath.Join(cacheDir, "seeded.json"))
	if err != nil {
		t.Fatal(err)
	}
	var idx map[string]string
	if err := json.Unmarshal(b, &idx); err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		name := idx[it.Key]
		if name == "" {
			t.Fatalf("missing seeded.json entry for %s", it.Key)
		}
		got, err := os.ReadFile(filepath.Join(cacheDir, name))
		if err != nil {
			t.Fatalf("missing cached tensor file %s: %v", name, err)
		}
		if int64(len(got)) != it.Size {
			t.Fatalf("cached tensor size %d != %d", len(got), it.Size)
		}
	}
}

func TestRPCEngineEnvDefaultsAndOverrides(t *testing.T) {
	existing := []string{"PATH=/usr/bin", "GGML_RPC_PACK_COMMANDS=0"}
	added := rpcEngineEnv(existing)
	if slices.Contains(added, "GGML_RPC_PACK_COMMANDS=1") {
		t.Fatalf("should preserve caller override for GGML_RPC_PACK_COMMANDS, got %v", added)
	}
	for _, want := range []string{
		"GGML_RPC_COALESCE=1",
		"GGML_RPC_PIPELINE_GETS=1",
		"GGML_RPC_GRAPH_INPUTS=1",
		"GGML_RPC_FAST_KEYS=1",
		"LLAMA_MTP_REUSE=1",
		"LLAMA_KV_ALIGN=1",
	} {
		if !slices.Contains(added, want) {
			t.Fatalf("missing expected default env %s in %v", want, added)
		}
	}
}

func TestMLXDetectionPlanningAndArgs(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "omlx")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := mlxBin(fakeBin, dir); got != fakeBin {
		t.Fatalf("mlxBin explicit path = %q, want %q", got, fakeBin)
	}
	if id, ok := mlxChoice("mlx:abc123"); !ok || id != "abc123" {
		t.Fatalf("mlxChoice failed: id=%q ok=%v", id, ok)
	}
	args := mlxArgs(fakeBin, "/models/test", 8090, 32768)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "serve --model /models/test") || !strings.Contains(joined, "--port 8090") || !strings.Contains(joined, "--max-model-len 32768") {
		t.Fatalf("unexpected omlx args: %v", args)
	}
	m := &ModelInfo{Layers: 8, LayerBytes: []int64{1 << 30, 1 << 30, 1 << 30, 1 << 30, 1 << 30, 1 << 30, 1 << 30, 1 << 30}, FileSize: 8 << 30}
	appleNode := PlanNode{ID: "mac", Name: "Mac Mini", GPUBytes: 12 << 30, Unified: true, MLXOK: true, DiskFree: 40 << 30}
	p := planMLX(m, appleNode, true)
	if !p.Fits || !p.MLX || p.Head != "mac" {
		t.Fatalf("expected MLX plan to fit on Apple Silicon, got %+v", p)
	}
	pcNode := PlanNode{ID: "pc", Name: "PC", CPUBytes: 32 << 30, Unified: false, MLXOK: true}
	p2 := planMLX(m, pcNode, true)
	if p2.Fits {
		t.Fatalf("expected MLX plan to reject non-unified node")
	}

	// Verify headArgs passes -sm row only when workers are present.
	a := &Agent{dir: dir}
	hargs := a.headArgs(StartHeadReq{File: "m.gguf", Ctx: 8192, NGL: 99, Split: "8,8", SplitMode: "row"}, "/tmp/m.gguf", "/tmp/rt", "", []string{"127.0.0.1:5000"}, 4)
	if !slices.Contains(hargs, "-sm") || !slices.Contains(hargs, "row") {
		t.Fatalf("expected -sm row in headArgs, got %v", hargs)
	}
	hargsSolo := a.headArgs(StartHeadReq{File: "m.gguf", Ctx: 8192, NGL: 99, SplitMode: "row"}, "/tmp/m.gguf", "/tmp/rt", "", nil, 4)
	if slices.Contains(hargsSolo, "-sm") {
		t.Fatalf("did not expect -sm without workers, got %v", hargsSolo)
	}
	_ = fmt.Sprintf("verified")
}
