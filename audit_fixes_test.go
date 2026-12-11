package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProjectFSDanglingSymlinkBlocked(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(root, "escape")
	if err := os.Symlink(filepath.Join(outside, "nonexistent.txt"), link); err != nil {
		t.Skip("symlinks unsupported:", err)
	}
	if _, err := inRoots(root, nil, false, "escape"); err == nil {
		t.Fatal("expected dangling symlink escaping project root to be rejected")
	}
	if _, err := inRoots(root, nil, false, "escape/sub"); err == nil {
		t.Fatal("expected path through escaping symlink to be rejected")
	}
	if !within("/", "/etc") {
		t.Fatal("expected /etc to be within /")
	}
	if err := removeInRoot(root, "."); err == nil {
		t.Fatal("expected removeInRoot('.') to be rejected")
	}
}

func TestBrowserURLAllowedSSRF(t *testing.T) {
	var ctl browserCtl
	blocked := []string{
		"file:///etc/passwd",
		"javascript:alert(1)",
		"http://127.0.0.1:7716/api/state",
		"http://localhost:7720/",
		"http://[::1]:7716/",
		"http://169.254.169.254/latest/meta-data/",
		"http://0.0.0.0/",
	}
	for _, u := range blocked {
		if err := ctl.urlAllowed(u); err == nil {
			t.Errorf("expected %q to be blocked", u)
		}
	}
	if err := ctl.urlAllowed("https://93.184.216.34/"); err != nil {
		t.Errorf("expected public https URL to be allowed, got: %v", err)
	}
}

func TestModelLeaseCancelDoesNotDeadlock(t *testing.T) {
	st := &sessionStore{}
	s1 := &Session{ID: "s1"}
	s2 := &Session{ID: "s2"}
	s3 := &Session{ID: "s3"}
	if err := st.takeModel(context.Background(), s1); err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- st.takeModel(ctx2, s2)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel2()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected cancelled waiter to return error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("takeModel deadlocked on context cancellation")
	}
	st.giveModel(s1)
	if err := st.takeModel(context.Background(), s3); err != nil {
		t.Fatalf("subsequent takeModel failed: %v", err)
	}
	st.giveModel(s3)
}

func TestHoldUntilTokens(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	for _, tok := range []string{"1", "true", "hold", "pause", "paused"} {
		p := filepath.Join(dir, "hold-"+tok)
		_ = os.WriteFile(p, []byte(tok+"\n"), 0o644)
		active, _, _ := holdUntil(p, now)
		if !active {
			t.Errorf("holdUntil(%q) active=false, want true", tok)
		}
	}
	for _, tok := range []string{"0", "false", "off", "clear", ""} {
		p := filepath.Join(dir, "clear-"+tok)
		_ = os.WriteFile(p, []byte(tok+"\n"), 0o644)
		if active, _, _ := holdUntil(p, now); active {
			t.Errorf("holdUntil(%q) should not be active", tok)
		}
	}
}

func TestParseMagnetValidationAndSSRF(t *testing.T) {
	validHash := "0123456789abcdef0123456789abcdef01234567"
	m := "magnet:?xt=urn:btih:" + validHash + "&ws=http://127.0.0.1:7716/secret.gguf&ws=https://93.184.216.34/model.gguf"
	info, err := parseMagnet(m)
	if err != nil {
		t.Fatalf("parseMagnet failed: %v", err)
	}
	if len(info.WebSeeds) != 1 || info.WebSeeds[0] != "https://93.184.216.34/model.gguf" {
		t.Fatalf("expected loopback webseed to be filtered, got %v", info.WebSeeds)
	}
	if _, err := parseMagnet("magnet:?xt=urn:btih:../evil"); err == nil {
		t.Fatal("expected invalid btih to be rejected")
	}
}

func TestValidateMoveDest(t *testing.T) {
	src := t.TempDir()
	sub := filepath.Join(src, "child")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := validateMoveDest(src, src); err == nil {
		t.Fatal("expected same folder to be rejected")
	}
	if err := validateMoveDest(src, sub); err == nil {
		t.Fatal("expected subfolder to be rejected")
	}
	if err := validateMoveDest(sub, src); err == nil {
		t.Fatal("expected parent folder to be rejected")
	}
	nonEmpty := t.TempDir()
	_ = os.WriteFile(filepath.Join(nonEmpty, "a.txt"), []byte("x"), 0o644)
	if err := validateMoveDest(src, nonEmpty); err == nil {
		t.Fatal("expected non-empty destination to be rejected")
	}
	empty := t.TempDir()
	if err := validateMoveDest(src, empty); err != nil {
		t.Fatalf("expected empty destination to succeed, got %v", err)
	}
}

func TestCompactToken128BitSecret(t *testing.T) {
	ip := "192.168.1.42"
	fp := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	secret := randomHex(16)
	code := compactToken(ip, fp, secret)
	if code == "" {
		t.Fatal("compactToken returned empty string for 128-bit secret")
	}
	parsed, err := parseCompactToken(code)
	if err != nil {
		t.Fatalf("parseCompactToken failed: %v", err)
	}
	if len(parsed.Addrs) != 1 || parsed.Addrs[0] != ip || parsed.Secret != secret || parsed.FP != fp[:32] {
		t.Fatalf("round-trip mismatch: got %+v, want ip=%s fp=%s secret=%s", parsed, ip, fp[:32], secret)
	}
	if validPlatform("windows", `..\..\etc`) {
		t.Fatal("expected traversal platform to be rejected")
	}
}

func TestSameOriginAndPhoneOwnerPaths(t *testing.T) {
	reqNoOrigin := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7720/v1/chat/completions", nil)
	if !sameOrigin(reqNoOrigin) {
		t.Fatal("expected request without Origin (CLI) to pass sameOrigin")
	}
	reqGood := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7720/v1/chat/completions", nil)
	reqGood.Header.Set("Origin", "http://127.0.0.1:7720")
	if !sameOrigin(reqGood) {
		t.Fatal("expected same-origin request to pass sameOrigin")
	}
	reqEvil := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7720/v1/chat/completions", nil)
	reqEvil.Header.Set("Origin", "https://evil.example")
	if sameOrigin(reqEvil) {
		t.Fatal("expected cross-origin request to be rejected")
	}
	for _, p := range []string{"/potluck/run", "/potluck/fs", "/potluck/mcp"} {
		if phoneOwnerPath(p) {
			t.Errorf("phoneOwnerPath(%q) must be false", p)
		}
	}
}

func TestGGUFFloatMetadataDecoding(t *testing.T) {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, math.Float32bits(0.7))
	_ = binary.Write(&buf, binary.LittleEndian, math.Float64bits(0.95))
	r := &ggufReader{b: buf.Bytes(), o: 0, size: int64(buf.Len())}
	v1, err := r.value(6)
	if err != nil {
		t.Fatalf("float32 decode failed: %v", err)
	}
	if f, ok := v1.(float32); !ok || math.Abs(float64(f)-0.7) > 1e-5 {
		t.Fatalf("expected float32 ~0.7, got %T %#v", v1, v1)
	}
	v2, err := r.value(12)
	if err != nil {
		t.Fatalf("float64 decode failed: %v", err)
	}
	if f, ok := v2.(float64); !ok || math.Abs(f-0.95) > 1e-9 {
		t.Fatalf("expected ~0.95, got %#v", v2)
	}
}
