package main

// Direct helper byte-range seeding for local-only GGUF files.
//
// When a model already lives on the head computer (downloaded by another app or copied into
// Potluck's models folder, with no remote URL), the head starts a short-lived loopback HTTP
// range server authenticated with a per-start 256-bit X-Seed-Token. Each helper opens a
// loopback proxy that dials the head's "seed" tunnel (preferring direct LAN/cabled peer links
// over relay) and feeds byte ranges straight into seedCache's FNV-1a RPC cache.

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func newLocalSeedToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// localSeedHandler returns an HTTP handler serving local GGUF parts at /part/<index>
// with full byte-range support (http.ServeContent) gated by X-Seed-Token.
func localSeedHandler(paths []string, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		got := r.Header.Get("X-Seed-Token")
		if token == "" || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		idxStr, ok := strings.CutPrefix(r.URL.Path, "/part/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		idx, err := strconv.Atoi(idxStr)
		if err != nil || idx < 0 || idx >= len(paths) {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(paths[idx])
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil || st.IsDir() {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, filepath.Base(paths[idx]), st.ModTime(), f)
	})
}

// startLocalSeed opens a loopback range server for a local GGUF model (all parts) and
// registers its port under target "seed" so helpers can pull their assigned tensor ranges.
func (a *Agent) startLocalSeed(file string) (token string, parts int, err error) {
	paths, err := a.localPartPaths(filepath.Base(file))
	if err != nil {
		return "", 0, err
	}
	token, err = newLocalSeedToken()
	if err != nil {
		return "", 0, err
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", 0, err
	}
	srv := &http.Server{
		Handler:           localSeedHandler(paths, token),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	a.stopLocalSeed()
	a.mu.Lock()
	a.seedSrv = srv
	a.seedPort = l.Addr().(*net.TCPAddr).Port
	a.seedToken = token
	a.mu.Unlock()
	go func() {
		_ = srv.Serve(l)
	}()
	return token, len(paths), nil
}

// stopLocalSeed tears down any active local seed range server.
func (a *Agent) stopLocalSeed() {
	a.mu.Lock()
	srv := a.seedSrv
	a.seedSrv = nil
	a.seedPort = 0
	a.seedToken = ""
	a.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
}

// seedFromPeer pulls assigned tensor ranges directly from another Potluck node's local seed
// range server through an ephemeral loopback proxy tunneled over dialPeer(peer, "seed").
func (a *Agent) seedFromPeer(ctx context.Context, in SeedReq) error {
	if strings.TrimSpace(in.Peer) == "" || strings.TrimSpace(in.Token) == "" {
		return errors.New("missing peer or seed token")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				t, err := a.dialPeer(in.Peer, "seed")
				if err != nil {
					c.Close()
					return
				}
				pipe(c, t)
			}()
		}
	}()
	base := "http://127.0.0.1:" + strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	items := make([]SeedItem, len(in.Items))
	for i, it := range in.Items {
		p := it.URL
		if p == "" {
			p = "/part/0"
		}
		if !strings.HasPrefix(p, "http://") && !strings.HasPrefix(p, "https://") {
			if !strings.HasPrefix(p, "/") {
				p = "/" + p
			}
			it.URL = base + p
		}
		items[i] = it
	}
	return seedCache(withSeedToken(ctx, in.Token), base+"/part/0", filepath.Join(a.dir, "cache", "rpc"), items, 4, func(d, t int64, s string) {
		a.note("Its share of the model: copying from head", d, t)
	})
}
