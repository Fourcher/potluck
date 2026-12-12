package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateHelpers(t *testing.T) {
	sums := strings.Join([]string{
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  potluck-linux-amd64",
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb *potluck-windows-amd64.exe",
	}, "\n")
	if got := parseSHA256Sum(sums, "potluck-linux-amd64"); got != strings.Repeat("a", 64) {
		t.Fatalf("linux sha = %q", got)
	}
	if got := parseSHA256Sum(sums, "potluck-windows-amd64.exe"); got != strings.Repeat("b", 64) {
		t.Fatalf("windows binary-prefix sha = %q", got)
	}
	if got := parseSHA256Sum(sums, "missing"); got != "" {
		t.Fatalf("expected empty sha for missing asset, got %q", got)
	}
	if !allowedUpdateURL("https://github.com/Fourcher/potluck/releases/download/v1.15.0/potluck-linux-amd64") {
		t.Fatal("expected github release URL allowed")
	}
	if allowedUpdateURL("http://github.com/Fourcher/potluck/releases/download/v1.15.0/potluck-linux-amd64") {
		t.Fatal("expected http URL rejected")
	}
	if allowedUpdateURL("https://evil.example.com/potluck-linux-amd64") {
		t.Fatal("expected untrusted host rejected")
	}
	if got := platformAssetName("linux", "amd64"); got != "potluck-linux-amd64" {
		t.Fatalf("asset name = %q", got)
	}
	if got := platformAssetName("windows", "arm64"); got != "potluck-windows-arm64.exe" {
		t.Fatalf("win arm64 asset name = %q", got)
	}
}

func TestThinkingOpenAIAndAnthropic(t *testing.T) {
	// OpenAI top-level reasoning_effort
	body := map[string]any{"model": "qwen", "reasoning_effort": "low"}
	if !applyThinking(body) {
		t.Fatal("expected applyThinking to apply reasoning_effort")
	}
	kw, _ := body["chat_template_kwargs"].(map[string]any)
	if kw["reasoning_effort"] != "low" || kw["enable_thinking"] != true {
		t.Fatalf("unexpected kwargs for reasoning_effort: %#v", kw)
	}

	// Anthropic object form enabled with budget_tokens
	body2 := map[string]any{"model": "qwen", "thinking": map[string]any{"type": "enabled", "budget_tokens": float64(4096)}}
	if !applyThinking(body2) {
		t.Fatal("expected applyThinking to handle Anthropic thinking object")
	}
	if body2["reasoning_budget_tokens"] != 4096 {
		t.Fatalf("expected reasoning_budget_tokens=4096, got %#v", body2["reasoning_budget_tokens"])
	}

	// Anthropic object form disabled
	body3 := map[string]any{"model": "qwen", "thinking": map[string]any{"type": "disabled"}}
	if !applyThinking(body3) {
		t.Fatal("expected applyThinking to handle disabled thinking object")
	}
	kw3, _ := body3["chat_template_kwargs"].(map[string]any)
	if kw3["enable_thinking"] != false || body3["reasoning_budget_tokens"] != 0 {
		t.Fatalf("expected disabled thinking, got kw=%#v budget=%#v", kw3, body3["reasoning_budget_tokens"])
	}
}

func TestLoopbackOriginAndMergedModelsResting(t *testing.T) {
	if !isLoopbackOrigin("http://localhost:3000") || !isLoopbackOrigin("http://127.0.0.1:8080") {
		t.Fatal("expected loopback origins allowed")
	}
	if isLoopbackOrigin("https://evil.example.com") {
		t.Fatal("expected external origin rejected")
	}

	dir := t.TempDir()
	id, err := loadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(dir)
	a := newAgent(dir, id, cfg)
	h := newHost(a, id, cfg)
	h.mu.Lock()
	h.cluster.Phase = "idle"
	h.asleep = &ModelRef{Title: "Qwen3.6 35B", File: "qwen3.6-35b.gguf"}
	h.asleepCtx = 32768
	h.mu.Unlock()

	dummyAPI := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	h.mergedModels(rec, req, dummyAPI, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var out struct {
		Object string           `json:"object"`
		Data   []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Data) != 1 || out.Data[0]["id"] != "qwen3.6-35b.gguf" || out.Data[0]["status"] != "resting" {
		t.Fatalf("expected resting model advertised, got %#v", out.Data)
	}
	if int(out.Data[0]["context_length"].(float64)) != 32768 {
		t.Fatalf("expected context_length 32768, got %#v", out.Data[0]["context_length"])
	}
}

func TestStoragePartialProgressAndImages(t *testing.T) {
	dir := t.TempDir()
	id, err := loadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(dir)
	a := newAgent(dir, id, cfg)
	modelsDir := filepath.Join(dir, "models")
	_ = os.MkdirAll(modelsDir, 0o755)
	// Create a 64 MiB .gguf.part placeholder + 2-chunk .progress with 1 chunk done.
	partPath := filepath.Join(modelsDir, "test-model.gguf.part")
	f, err := os.Create(partPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Truncate(64 << 20)
	_ = f.Close()
	_ = os.WriteFile(filepath.Join(modelsDir, "test-model.gguf.progress"), []byte("10"), 0o644)

	rep := a.Storage()
	if len(rep.Models) != 1 || rep.Models[0].DoneBytes != 32<<20 {
		t.Fatalf("expected DoneBytes=32MiB, got %#v", rep.Models)
	}

	// Test shortToolTarget
	if got := shortToolTarget(`{"command":"go test ./..."}`); got != "go test ./..." {
		t.Fatalf("shortToolTarget = %q", got)
	}

	// Test saveDataURIImages
	st := &sessionStore{dir: dir}
	sess := &Session{ID: "s1"}
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3}
	uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
	saved := st.saveDataURIImages(sess, []string{uri, "not-a-data-uri"})
	if len(saved) != 1 {
		t.Fatalf("expected 1 saved image, got %d", len(saved))
	}
	if _, err := os.Stat(saved[0]); err != nil {
		t.Fatalf("saved image missing: %v", err)
	}
}
