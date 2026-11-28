package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// A model restarted by the watcher reuses its blueprint instead of reading it from the
// internet again (seen: a name-lookup failure during a restart left the model stopped).
func TestRestartNeedsNoInternet(t *testing.T) {
	file := filepath.Join(t.TempDir(), "m.gguf")
	writeGGUF(t, file, 1<<20, 7)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, file) }))
	h := &Host{cfg: loadConfig(t.TempDir()), nodes: map[string]*Node{}}
	m := &ModelRef{Source: "url", URL: srv.URL + "/m.gguf", SHA256: "abc"}
	a, err := h.modelInfo(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	srv.Close()           // the internet is gone
	a.OtherBytes += 12345 // start adds this run's sizes to what it is given
	b, err := h.modelInfo(context.Background(), m)
	if err != nil {
		t.Fatalf("restart needed the internet: %v", err)
	}
	if b.Layers != 1 || b.OtherBytes == a.OtherBytes {
		t.Fatalf("the blueprint was not a clean copy: %+v", b)
	}
	other := &ModelRef{Source: "url", URL: srv.URL + "/m.gguf", SHA256: "def"}
	if _, err := h.modelInfo(context.Background(), other); err == nil {
		t.Fatal("a different file was answered from the cache")
	}
}

// The watcher's own starts are tried again, waiting longer each time; a person's start or
// stop ends that.
func TestWatcherRetriesItsOwnStarts(t *testing.T) {
	h := &Host{cfg: loadConfig(t.TempDir()), id: &Identity{FP: "main"}, nodes: map[string]*Node{}}
	m := ModelRef{Source: "local"} // fails at once: no computer or file
	waitIdle := func() {
		for i := 0; i < 200; i++ {
			h.mu.Lock()
			p := h.cluster.Phase
			h.mu.Unlock()
			if p == "error" {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("start did not end")
	}
	h.autoStart(m, 0)
	waitIdle()
	if h.retry == nil || h.retryWait != 30*time.Second {
		t.Fatalf("first retry: %v %v", h.retry, h.retryWait)
	}
	for _, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute} {
		h.autoStart(m, 0)
		waitIdle()
		if h.retryWait != want {
			t.Fatalf("wait %v, want %v", h.retryWait, want)
		}
	}
	h.Stop()
	if h.retry != nil || h.retryWait != 0 {
		t.Fatal("a stop left the retry")
	}
	for _, e := range []string{"it does not fit in Monolith's memory: …", "it does not fit: the AI engine needs 2 GB more"} {
		if !lastingFailure(e) {
			t.Fatalf("%q would be retried for ever", e)
		}
	}
	if lastingFailure("Monolith is not connected") {
		t.Fatal("a passing failure is not retried")
	}
}
