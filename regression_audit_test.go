package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestPruneEnginesPreservesCompanionRuntimes(t *testing.T) {
	dir := t.TempDir()
	a := &Agent{dir: dir}
	rt := filepath.Join(dir, "runtime")
	keep := filepath.Join(rt, "b12728-mac-arm64")
	staleLlama := filepath.Join(rt, "b12608-mac-arm64")
	glibc := filepath.Join(rt, "glibc")
	infer := filepath.Join(rt, "inferssd-0.1.5-macos")
	mag := filepath.Join(rt, "magnitude-0.2")
	for _, d := range []string{keep, staleLlama, glibc, infer, mag} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	a.pruneEngines(keep)

	if _, err := os.Stat(staleLlama); !os.IsNotExist(err) {
		t.Fatalf("expected stale llama.cpp runtime %s to be pruned", staleLlama)
	}
	for _, preserved := range []string{keep, glibc, infer, mag} {
		if _, err := os.Stat(preserved); err != nil {
			t.Fatalf("expected %s to be preserved by pruneEngines, got: %v", preserved, err)
		}
	}
}

func TestUnifiedMemoryNotDoubleCountedInStreamAndMagnitude(t *testing.T) {
	const gib = int64(1) << 30
	moe := &ModelInfo{
		Arch:        "qwen35moe",
		Layers:      40,
		FileSize:    40 * gib,
		LayerBytes:  slices.Repeat([]int64{gib}, 40),
		ExpertBytes: slices.Repeat([]int64{800 << 20}, 40),
	}
	mac := PlanNode{
		ID:            "mac",
		Name:          "Mac mini",
		CPUBytes:      0,
		GPUBytes:      12 * gib,
		Unified:       true,
		DiskFree:      200 * gib,
		StreamVariant: "macos",
		MagnitudeOK:   true,
	}

	mp := planMagnitude(moe, mac, false)
	if !mp.Fits || mp.OfferedSum != 12*gib || mp.BiggestOne != 12*gib || mp.Shares[0].Offered != 12*gib {
		t.Fatalf("planMagnitude unified memory miscounted: %+v", mp)
	}
	sp := planStream(moe, mac, false)
	if !sp.Fits || sp.OfferedSum != 12*gib || sp.BiggestOne != 12*gib || sp.Shares[0].Offered != 12*gib {
		t.Fatalf("planStream unified memory miscounted: %+v", sp)
	}

	// Discrete GPU + RAM still sums both.
	pc := PlanNode{
		ID:            "pc",
		Name:          "Monolith",
		CPUBytes:      24 * gib,
		GPUBytes:      4 * gib,
		Unified:       false,
		DiskFree:      200 * gib,
		StreamVariant: "windows-cuda",
		MagnitudeOK:   true,
	}
	mpPC := planMagnitude(moe, pc, false)
	if !mpPC.Fits || mpPC.OfferedSum != 28*gib || mpPC.Shares[0].Offered != 28*gib {
		t.Fatalf("planMagnitude discrete memory wrong: %+v", mpPC)
	}
	spPC := planStream(moe, pc, false)
	if !spPC.Fits || spPC.OfferedSum != 28*gib || spPC.Shares[0].Offered != 28*gib {
		t.Fatalf("planStream discrete memory wrong: %+v", spPC)
	}
}

func TestEngineCmdAppliesMagnitudeEnvForCustomBinaryName(t *testing.T) {
	dir := t.TempDir()
	customBin := filepath.Join(dir, "my-moe-runner")
	if err := os.WriteFile(customBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(dir)
	cfg.Update(func(c *Config) { c.MagnitudePath = customBin })
	a := &Agent{dir: dir, cfg: cfg}

	cmd := a.engineCmd(customBin, "serve")
	want := "MAGNITUDE_HOME=" + filepath.Join(dir, "magnitude-home")
	if !slices.Contains(cmd.Env, want) {
		t.Fatalf("engineCmd did not apply magnitudeEnv for custom MagnitudePath; env=%v", cmd.Env)
	}
}

func TestSlotCacheLifecycleAndStorageCleanup(t *testing.T) {
	f, st := withFakeModel(t)
	st.slotCacheForce = true
	dir := st.host.a.dir
	st.host.a.cfg = st.host.cfg

	// 1. Storage() includes slot-cache bytes and clear_cache removes slot-cache.
	slotDir := filepath.Join(dir, "slot-cache")
	if err := os.MkdirAll(slotDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s := st.create(nil, Policy{})
	s.Messages = []SMsg{{Role: "user", Content: "hello"}}
	slotFile := filepath.Join(slotDir, slotCacheFile(s))
	if err := os.WriteFile(slotFile, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := st.host.a.Storage()
	if rep.Cache < 4096 {
		t.Fatalf("Storage().Cache = %d, expected >= 4096 including slot-cache", rep.Cache)
	}

	// 2. saveSlot sets lastSlot; Host.Stop() clears lastSlot so maybeRestoreSlot actually restores after restart.
	if err := st.saveSlot(context.Background(), s); err != nil {
		t.Fatalf("saveSlot: %v", err)
	}
	st.host.mu.Lock()
	st.host.cluster.Phase = "running"
	st.host.mu.Unlock()
	st.host.Stop()
	st.mu.Lock()
	gotLast := st.lastSlot
	st.mu.Unlock()
	if gotLast != "" {
		t.Fatalf("Host.Stop() left lastSlot=%q, want empty", gotLast)
	}
	st.maybeRestoreSlot(context.Background(), s)
	f.mu.Lock()
	slots := append([]string(nil), f.slots...)
	f.mu.Unlock()
	wantRestore := "restore:" + slotCacheFile(s)
	if !slices.Contains(slots, wantRestore) {
		t.Fatalf("expected maybeRestoreSlot after Stop() to call %q, got %v", wantRestore, slots)
	}

	// 3. Deleting a session via sessionapi deletes its slot-cache file and clears lastSlot.
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/potluck/sessions/"+s.ID+"/delete", nil)
	req.Header.Set("X-Potluck", "1")
	w := httptest.NewRecorder()
	st.handle(w, req, true)
	if w.Code != http.StatusOK {
		t.Fatalf("delete session returned %d: %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(slotFile); !os.IsNotExist(err) {
		t.Fatalf("expected session delete to remove %s, err=%v", slotFile, err)
	}
	st.mu.Lock()
	gotLast = st.lastSlot
	st.mu.Unlock()
	if gotLast != "" {
		t.Fatalf("delete session left lastSlot=%q, want empty", gotLast)
	}

	// 4. clear_cache removes remaining slot-cache files.
	extraSlot := filepath.Join(slotDir, "session-leftover.bin")
	if err := os.WriteFile(extraSlot, make([]byte, 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.host.a.Handle("clear_cache", nil); err != nil {
		t.Fatalf("clear_cache failed: %v", err)
	}
	if _, err := os.Stat(extraSlot); !os.IsNotExist(err) {
		t.Fatalf("clear_cache did not remove %s", extraSlot)
	}
}

func TestPirateDownloadAtomicPartCleanup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	dir := t.TempDir()
	allowPrivateWebSeeds = true
	t.Cleanup(func() { allowPrivateWebSeeds = false })
	h := &Host{a: &Agent{dir: dir}, cfg: loadConfig(dir)}
	magnet := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=broken-model.gguf&ws=" + url.QueryEscape(srv.URL+"/broken-model.gguf")
	// Force no BT client in PATH so we test pure web-seed failure cleanup.
	t.Setenv("PATH", t.TempDir())

	if _, err := h.StartPirateDownload(context.Background(), magnet, "org/broken-model", ""); err == nil {
		t.Fatal("expected failed web-seed download to return an error")
	}
	modelsDir := filepath.Join(dir, "models")
	for _, name := range []string{"broken-model.gguf", "broken-model.gguf.part"} {
		if _, err := os.Stat(filepath.Join(modelsDir, name)); !os.IsNotExist(err) {
			t.Fatalf("failed PirateFace download left %s behind", name)
		}
	}
}

func TestPanelUIControlsAndInstallScriptContract(t *testing.T) {
	appJSBytes, err := os.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	appJS := string(appJSBytes)

	// Every data-a="..." action referenced in web/app.js must have a handler defined in actions.
	reActionUse := regexp.MustCompile(`data-a="([a-zA-Z0-9_]+)"`)
	actionsStart := strings.Index(appJS, "const actions = {")
	actionsEnd := strings.Index(appJS[actionsStart:], "\n};")
	if actionsStart < 0 || actionsEnd < 0 {
		t.Fatal("could not locate actions map in web/app.js")
	}
	actionsBlock := appJS[actionsStart : actionsStart+actionsEnd]
	for _, m := range reActionUse.FindAllStringSubmatch(appJS, -1) {
		name := m[1]
		reDef := regexp.MustCompile(`(?m)^\s+(?:async\s+)?` + regexp.QuoteMeta(name) + `\s*\(`)
		if !reDef.MatchString(actionsBlock) {
			t.Errorf("web/app.js uses data-a=%q but actions.%s is not defined", name, name)
		}
	}

	// Verify key Phase 3 UI handlers and surfaces are wired.
	for _, needle := range []string{
		`[data-phoneowner]`,
		`action: "access"`,
		`"/api/ceilings"`,
		`sheet.magnitude`,
		`data-solo="magnitude:`,
		`"/api/hf/oauth/start"`,
		`"/api/pirate/download"`,
		`data-local="magnitudepath"`,
		`data-local="ignorethermal"`,
	} {
		if !strings.Contains(appJS, needle) {
			t.Errorf("web/app.js missing expected wiring %q", needle)
		}
	}

	// No em dashes in web/index.html.
	indexHTML, err := os.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(indexHTML), "—") {
		t.Error("web/index.html contains an em dash")
	}

	// install.sh desktop launcher must match DATA_DIR and pass X-Potluck header when probing /api/state.
	installSH, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	sh := string(installSH)
	if strings.Contains(sh, "$HOME/.local/share/potluck") {
		t.Error("install.sh potluck-desktop uses mismatched $HOME/.local/share/potluck instead of $HOME/Potluck")
	}
	if !strings.Contains(sh, `curl -fsS -H "X-Potluck: 1" "$URL/api/state"`) {
		t.Error(`install.sh potluck-desktop must pass -H "X-Potluck: 1" when probing /api/state`)
	}
}
