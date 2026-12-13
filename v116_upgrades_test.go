package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestPeerCallContextCancel(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	client := newPeer(c1)
	server := newPeer(c2)

	serverCanceled := make(chan struct{})
	server.OnReqCtx = func(ctx context.Context, method string, raw json.RawMessage) (any, error) {
		if method != "slow_measure" {
			return nil, errors.New("unexpected method")
		}
		<-ctx.Done()
		close(serverCanceled)
		return nil, ctx.Err()
	}

	go client.Run()
	go server.Run()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(60 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	var out map[string]any
	err := client.CallContext(ctx, "slow_measure", map[string]any{}, &out, 5*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("CallContext took too long to abort: %v", time.Since(start))
	}
	select {
	case <-serverCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected server handler ctx to be cancelled by wire cancel event")
	}
}

func TestParallelDoCancelsSiblings(t *testing.T) {
	siblingCancelled := make(chan struct{})
	boom := errors.New("node failed")
	items := []int{1, 2, 3}
	err := parallelDo(context.Background(), items, func(ctx context.Context, x int) error {
		if x == 1 {
			time.Sleep(30 * time.Millisecond)
			return boom
		}
		<-ctx.Done()
		if x == 2 {
			close(siblingCancelled)
		}
		return ctx.Err()
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected boom error, got %v", err)
	}
	select {
	case <-siblingCancelled:
	case <-time.After(time.Second):
		t.Fatal("expected sibling goroutine to observe cancelled context")
	}
}

func TestFitStartCtxStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	req := StartHeadReq{File: "model.gguf", Ctx: 32768}
	budget := map[string]int64{hostBudget: 16384}
	out := fitStartCtx(ctx, func(callCtx context.Context, node string, r StartHeadReq) (MeasureRes, error) {
		calls.Add(1)
		cancel()
		return MeasureRes{}, callCtx.Err()
	}, "head", req, true, 8<<30, nil, budget)
	if out.Measured {
		t.Fatalf("expected Measured=false after cancel, got %#v", out)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected fitStartCtx to stop after 1 cancelled call, got %d", calls.Load())
	}
}

func TestAgentStopPreservesPrefetchJobs(t *testing.T) {
	dir := t.TempDir()
	id, err := loadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(dir)
	a := newAgent(dir, id, cfg)

	mainCtx := a.jobCtx("fetch")
	preCtx := a.jobCtxFor("prefetch:model.gguf", "prefetch:model.gguf")

	a.Stop()

	if mainCtx.Err() == nil {
		t.Fatal("expected main fetch job to be cancelled by Agent.Stop()")
	}
	if preCtx.Err() != nil {
		t.Fatalf("expected background prefetch job to survive Agent.Stop(), got %v", preCtx.Err())
	}
}

func TestHostStorageResumableAndDownloadCancel(t *testing.T) {
	dir := t.TempDir()
	id, err := loadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(dir)
	cfg.Update(func(c *Config) {
		if c.Known == nil {
			c.Known = map[string]ModelRef{}
		}
		c.Known["demo-q4.gguf"] = ModelRef{
			Source: "hf", Repo: "org/demo", File: "demo-q4.gguf",
			URL: "https://huggingface.co/org/demo/resolve/main/demo-q4.gguf", Size: 1024,
		}
	})
	a := newAgent(dir, id, cfg)
	h := newHost(a, id, cfg)

	modelsDir := filepath.Join(dir, "models")
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelsDir, "demo-q4.gguf.part"), make([]byte, 256), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelsDir, "orphan.gguf.part"), make([]byte, 128), 0o644); err != nil {
		t.Fatal(err)
	}

	st := h.Storage()
	rep, ok := st[id.FP]
	if !ok {
		t.Fatalf("missing local storage report for %s", id.FP)
	}
	var gotDemo, gotOrphan *ModelFile
	for i := range rep.Models {
		switch rep.Models[i].File {
		case "demo-q4.gguf":
			gotDemo = &rep.Models[i]
		case "orphan.gguf":
			gotOrphan = &rep.Models[i]
		}
	}
	if gotDemo == nil || gotDemo.Complete || !gotDemo.Resumable {
		t.Fatalf("expected demo-q4.gguf to be incomplete and resumable, got %#v", gotDemo)
	}
	if gotOrphan == nil || gotOrphan.Complete || gotOrphan.Resumable {
		t.Fatalf("expected orphan.gguf to be incomplete and NOT resumable, got %#v", gotOrphan)
	}

	// Verify CancelDownload marks job cancelled and cancels its context.
	jobCtx, jobCancel := context.WithCancel(context.Background())
	h.dlMu.Lock()
	if h.downloads == nil {
		h.downloads = map[string]*DownloadJob{}
	}
	h.downloads["dl-1"] = &DownloadJob{
		ID: "dl-1", Kind: "prefetch", Node: id.FP, File: "demo-q4.gguf",
		Status: "downloading", UpdatedAt: time.Now(), cancel: jobCancel,
	}
	h.dlMu.Unlock()
	if !h.CancelDownload("dl-1") {
		t.Fatal("expected CancelDownload to return true")
	}
	if jobCtx.Err() == nil {
		t.Fatal("expected download job context to be cancelled")
	}
	jobs := h.Downloads()
	if len(jobs) != 1 || jobs[0].Status != "cancelled" {
		t.Fatalf("expected 1 cancelled download job, got %#v", jobs)
	}
}

func TestReplaceExecutableFromReleaseGuards(t *testing.T) {
	fakeExe := filepath.Join(t.TempDir(), "potluck")
	if err := os.WriteFile(fakeExe, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Untrusted host must be rejected before any network call.
	_, err := replaceExecutableFromRelease(context.Background(), fakeExe, SelfUpdateReq{
		Version: "99.0.0",
		URL:     "https://evil.example.com/potluck",
		SHA256:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, nil, nil)
	if err == nil {
		t.Fatal("expected untrusted update URL to fail")
	}
	// Missing/short checksum must be rejected.
	_, err = replaceExecutableFromRelease(context.Background(), fakeExe, SelfUpdateReq{
		Version: "99.0.0",
		URL:     "https://github.com/Fourcher/potluck/releases/download/v99.0.0/potluck-darwin-arm64",
		SHA256:  "short",
	}, nil, nil)
	if err == nil {
		t.Fatal("expected short SHA-256 to fail")
	}
	// Already up-to-date must return Updated=false cleanly without touching disk.
	res, err := replaceExecutableFromRelease(context.Background(), fakeExe, SelfUpdateReq{
		Version: version,
		URL:     "https://github.com/Fourcher/potluck/releases/download/v0.1.0/potluck-darwin-arm64",
		SHA256:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error for already up-to-date check: %v", err)
	}
	if res.Updated {
		t.Fatalf("expected Updated=false, got %#v", res)
	}
}
