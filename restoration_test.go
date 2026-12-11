package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// P1: SSD KV/prompt cache (--slot-save-path) + dynamic -cram scaling without 2 GiB clamp.
func TestHeadServerArgsSlotCacheAndDynamicCRAM(t *testing.T) {
	dir := t.TempDir()
	a := &Agent{dir: dir}
	info := NodeInfo{RAMTotal: 64 << 30, RAMAvail: 48 << 30}
	args := a.headServerArgs(info, "/models/test.gguf", 8080, "", false, 0)
	joined := strings.Join(args, " ")
	wantSlot := filepath.Join(dir, "slot-cache")
	if !strings.Contains(joined, "--slot-save-path "+wantSlot) {
		t.Fatalf("missing --slot-save-path in %s", joined)
	}
	if _, err := os.Stat(wantSlot); err != nil {
		t.Fatalf("slot-cache dir not created: %v", err)
	}
	// 48 GiB free -> 6 GiB (6144 MiB) -cram, well above the old 2048 MiB clamp.
	if got := cacheRAMMiBFor(info.RAMTotal, info.RAMAvail); got != 6144 {
		t.Fatalf("cacheRAMMiBFor(64G, 48G) = %d, want 6144", got)
	}
	if !strings.Contains(joined, "-cram 6144") {
		t.Fatalf("expected -cram 6144 in %s", joined)
	}
	if got := cacheRAMMiB(128 << 30); got != 16384 {
		t.Fatalf("cacheRAMMiB(128G) = %d, want 16384", got)
	}
}

// P1: Session SSD slot save/restore hooks.
func TestSessionSlotSaveAndRestore(t *testing.T) {
	f, st := withFakeModel(t)
	st.slotCacheForce = true
	s := st.create(nil, Policy{})
	s.Messages = []SMsg{{Role: "user", Content: "hello"}}
	if err := st.saveSlot(context.Background(), s); err != nil {
		t.Fatalf("saveSlot: %v", err)
	}
	if !s.slotSaved {
		t.Fatal("slotSaved not set after saveSlot")
	}
	st.mu.Lock()
	st.lastSlot = "other-session"
	st.mu.Unlock()
	if err := st.restoreSlot(context.Background(), s); err != nil {
		t.Fatalf("restoreSlot: %v", err)
	}
	f.mu.Lock()
	slots := append([]string(nil), f.slots...)
	f.mu.Unlock()
	wantFile := slotCacheFile(s)
	if len(slots) != 2 || slots[0] != "save:"+wantFile || slots[1] != "restore:"+wantFile {
		t.Fatalf("unexpected slot calls: %v", slots)
	}
}

// P1: Crew auxArgs passes KVValQ8, OpOffload, MTP, UBatch, OutputCPU, and --slot-save-path.
func TestAuxArgsFullCapabilities(t *testing.T) {
	a := &Agent{dir: t.TempDir()}
	req := StartAuxReq{
		Name:      "crew1",
		File:      "qwen.gguf",
		Ctx:       65536,
		NGL:       999,
		ExpertCPU: []int{0, 1, 2},
		KVKeyQ8:   true,
		KVValQ8:   true,
		OpOffload: true,
		MTP:       true,
		UBatch:    1024,
		OutputCPU: true,
	}
	args := a.auxArgs(req, "/m/qwen.gguf", "/rt/b1-win-cuda-12.4-x64", "CUDA0", "crew1", 9001, 8)
	joined := strings.Join(args, " ")
	for _, want := range []string{"-ctk q8_0", "-ctv q8_0", "--spec-type draft-mtp", "-ub 1024", `^output\.weight$=CPU`, "--slot-save-path "} {
		if !strings.Contains(joined, want) {
			t.Fatalf("auxArgs missing %q in: %s", want, joined)
		}
	}
	if slices.Contains(args, "--no-op-offload") {
		t.Fatalf("auxArgs forced --no-op-offload despite OpOffload=true: %s", joined)
	}
}

// P1: Crew co-location with main model when spare memory exists + autoCtxSoloNode scaling.
func TestCrewCoLocationAndAutoCtx(t *testing.T) {
	const gb = int64(1) << 30
	dir := t.TempDir()
	h := &Host{
		a:   &Agent{dir: dir},
		cfg: loadConfig(dir),
		id:  &Identity{FP: "main"},
		nodes: map[string]*Node{
			"main": {
				Role:   "head",
				Online: true,
				Held:   20 * gb,
				Info: NodeInfo{
					ID: "main", Name: "Workstation", Cores: 16, Threads: 32,
					RAMTotal: 64 * uint64(gb), RAMAvail: 36 * uint64(gb),
					Limits: Limits{Enabled: true, Pedal: 100},
				},
			},
		},
	}
	h.cluster.Phase = "running"

	// Co-location must use only spare memory (not add back n.Held = 20 GB).
	pn := h.crewPlanNode("main")
	if pn == nil || pn.CPUBytes != 36*gb-3*gb {
		t.Fatalf("crewPlanNode while main running: got %+v, want CPUBytes=%d", pn, 36*gb-3*gb)
	}
	name, err := h.StartCrew("coloc", "main", ModelRef{Source: "hf", Repo: "a/b", File: "small.gguf"}, 0)
	if err != nil {
		t.Fatalf("expected co-located crew to start when spare RAM suffices: %v", err)
	}
	_ = h.StopCrew(name)

	// autoCtxSoloNode should pick context > 16384 (and > 262144 when CtxTrain allows and RAM fits).
	m := fakeModel(16, 100<<20, 200<<20)
	m.KVHeads, m.KeyLen, m.ValLen, m.CtxTrain = []int{4}, 64, 64, 524288
	gotCtx := h.autoCtxSoloNode(m, "small.gguf", *pn)
	if gotCtx < 65536 {
		t.Fatalf("autoCtxSoloNode picked %d, want >= 65536", gotCtx)
	}

	// If no spare memory exists while main runs, StartCrew should fail cleanly.
	h.nodes["main"].Info.RAMAvail = 1 * uint64(gb)
	if _, err := h.StartCrew("nospace", "main", ModelRef{Source: "hf", Repo: "a/b", File: "small.gguf"}, 0); err == nil {
		t.Fatal("expected StartCrew to fail when busy node has zero spare offer")
	}
}

// P2: Configurable RAM reserve override, FullMemory, autoCtx > 262k, chatSwitch custom ctx, ClearCeilings, thermal override.
func TestP2HardBlocksRemoved(t *testing.T) {
	const gib = int64(1 << 30)
	// 1. RAM reserve override & FullMemory.
	info := NodeInfo{
		RAMTotal: 32 * uint64(gib),
		RAMAvail: 26 * uint64(gib),
		Limits:   Limits{Pedal: 100, Enabled: true, ReserveMiB: 512},
	}
	cpu, _, _ := offer(info, 0)
	if want := 26*gib - (512 << 20); cpu != want {
		t.Fatalf("ReserveMiB=512: got %d, want %d", cpu, want)
	}
	info.Limits.FullMemory = true
	cpu, _, _ = offer(info, 0)
	if want := 26 * gib; cpu != want {
		t.Fatalf("FullMemory: got %d, want %d", cpu, want)
	}

	// 2. autoCtx above 1<<18 (262144 -> 524288).
	h := &Host{
		cfg: loadConfig(t.TempDir()),
		id:  &Identity{FP: "main"},
		nodes: map[string]*Node{
			"big": {Online: true, Info: NodeInfo{Name: "big", Cores: 16, Threads: 32, RAMTotal: 256 << 30, RAMAvail: 240 << 30, Limits: Limits{Pedal: 100, Enabled: true}}},
		},
	}
	m := fakeModel(16, 100<<20, 200<<20)
	m.KVHeads, m.KeyLen, m.ValLen, m.CtxTrain = []int{4}, 64, 64, 524288
	if c := h.autoCtx(m, "big.gguf", "", "big"); c != 524288 {
		t.Fatalf("autoCtx with 512k CtxTrain and 240 GiB free = %d, want 524288", c)
	}

	// 3. ClearCeilings.
	h.cfg.Update(func(cf *Config) {
		cf.Ceilings = map[string]memCeiling{
			"n1": {Bytes: 4 << 30, Until: time.Now().Add(time.Hour)},
			"n2": {Bytes: 8 << 30, Until: time.Now().Add(time.Hour)},
		}
	})
	h.ClearCeilings("n1")
	if _, exists := h.cfg.Get().Ceilings["n1"]; exists {
		t.Fatal("ClearCeilings(n1) did not remove n1")
	}
	if _, exists := h.cfg.Get().Ceilings["n2"]; !exists {
		t.Fatal("ClearCeilings(n1) removed n2")
	}
	h.ClearCeilings("")
	if len(h.cfg.Get().Ceilings) != 0 {
		t.Fatalf("ClearCeilings('') left %+v", h.cfg.Get().Ceilings)
	}

	// 4. Thermal lockout override.
	hot := NodeInfo{Name: "mbp", SpeedLimit: 20}
	if hot.throttled() == "" {
		t.Fatal("expected throttled without override")
	}
	hot.Limits.IgnoreThermal = true
	if hot.throttled() != "" {
		t.Fatalf("expected thermal override to clear throttled(), got %q", hot.throttled())
	}

	// 5. chatSwitch accepts 262144 and custom valid context sizes (>= 512) without discarding them.
	hSwitch := &Host{cfg: loadConfig(t.TempDir()), id: &Identity{FP: "main"}, nodes: map[string]*Node{}}
	// Start() rejects because there's no local model/node, OR we verify ctx validation directly:
	// chatSwitch calls h.Start(ref, ctx, "") which returns an error only after accepting ctx,
	// whereas an invalid model name fails before. Verify valid custom ctx values don't panic or get rejected as invalid.
	if err := hSwitch.chatSwitch("", "main", 262144); err == nil {
		t.Fatal("empty file should fail")
	}
	hSwitch.cfg.Update(func(c *Config) {
		c.Known = map[string]ModelRef{"m.gguf": {Source: "local", File: "m.gguf", Node: "missing"}}
	})
	if err := hSwitch.chatSwitch("m.gguf", "missing", 262144); err != nil {
		t.Fatalf("chatSwitch(262144): %v", err)
	}
	hSwitch.mu.Lock()
	gotLastCtx := hSwitch.lastCtx
	hSwitch.mu.Unlock()
	if gotLastCtx != 262144 {
		t.Fatalf("chatSwitch(262144) recorded lastCtx=%d, want 262144", gotLastCtx)
	}
	hSwitch.Stop()
	if err := hSwitch.chatSwitch("m.gguf", "missing", 49152); err != nil {
		t.Fatalf("chatSwitch(49152): %v", err)
	}
	hSwitch.mu.Lock()
	gotLastCtx = hSwitch.lastCtx
	hSwitch.mu.Unlock()
	if gotLastCtx != 49152 {
		t.Fatalf("chatSwitch(49152) recorded lastCtx=%d, want 49152", gotLastCtx)
	}
	hSwitch.Stop()
}

// P2: projectfs ExtraRoots and Unrestricted (Policy.All).
func TestProjectFSExtraRootsAndUnrestricted(t *testing.T) {
	base := t.TempDir()
	proj := filepath.Join(base, "proj")
	sibling := filepath.Join(base, "sibling")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{proj, sibling, outside} {
		_ = os.MkdirAll(d, 0o755)
	}
	_ = os.WriteFile(filepath.Join(sibling, "shared.txt"), []byte("hello from sibling\n"), 0o644)
	_ = os.WriteFile(filepath.Join(outside, "other.txt"), []byte("hello from outside\n"), 0o644)

	// Default: sibling blocked.
	if _, err := projectFS(FSReq{Op: "read", Root: proj, Path: filepath.Join(sibling, "shared.txt")}); err == nil {
		t.Fatal("default projectFS should block outside root")
	}
	// With ExtraRoots: sibling allowed, outside still blocked.
	out, err := projectFS(FSReq{Op: "read", Root: proj, ExtraRoots: []string{sibling}, Path: filepath.Join(sibling, "shared.txt")})
	if err != nil || !strings.Contains(out, "hello from sibling") {
		t.Fatalf("ExtraRoots read failed: %v %q", err, out)
	}
	if _, err := projectFS(FSReq{Op: "read", Root: proj, ExtraRoots: []string{sibling}, Path: filepath.Join(outside, "other.txt")}); err == nil {
		t.Fatal("ExtraRoots should still block non-listed outside folder")
	}
	// With Unrestricted (Policy.All): outside allowed too.
	out, err = projectFS(FSReq{Op: "read", Root: proj, Unrestricted: true, Path: filepath.Join(outside, "other.txt")})
	if err != nil || !strings.Contains(out, "hello from outside") {
		t.Fatalf("Unrestricted read failed: %v %q", err, out)
	}
}

// P2: Review honors Policy.All and Policy.AllowCommands.
func TestReviewHonorsPolicyAllAndAllowCommands(t *testing.T) {
	_, st := withFakeModel(t)
	root := t.TempDir()
	hasTool := func(tools []toolSpec, name string) bool {
		return slices.ContainsFunc(tools, func(x toolSpec) bool { return x.Function.Name == name })
	}

	sDefault := st.create(&ProjectRef{Root: root, Name: "r"}, Policy{Files: "read"})
	sDefault.Mode = "review"
	tDefault := st.tools(context.Background(), sDefault)
	if hasTool(tDefault, "run_command") || hasTool(tDefault, "edit_file") {
		t.Fatal("default review should stay read-only")
	}

	sCmd := st.create(&ProjectRef{Root: root, Name: "r"}, Policy{Files: "read", AllowCommands: true})
	sCmd.Mode = "review"
	tCmd := st.tools(context.Background(), sCmd)
	if !hasTool(tCmd, "run_command") || hasTool(tCmd, "edit_file") {
		t.Fatal("AllowCommands review should expose run_command but not edit_file")
	}

	sAll := st.create(&ProjectRef{Root: root, Name: "r"}, Policy{All: true})
	sAll.Mode = "review"
	tAll := st.tools(context.Background(), sAll)
	if !hasTool(tAll, "run_command") || !hasTool(tAll, "edit_file") || !hasTool(tAll, "report_finding") {
		t.Fatal("Policy.All review should expose run_command, edit_file, and report_finding")
	}
}

// P2: Per-phone FullOwner toggle (start tasks, ext: models) and lifted 50/60 hard truncation.
func TestPhoneFullOwnerAndPagination(t *testing.T) {
	dir := t.TempDir()
	id, err := loadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, st := withFakeModel(t, "text:started from phone")
	h := st.host
	h.id = id
	h.nodes = map[string]*Node{id.FP: {Info: NodeInfo{Name: "Desk"}}}
	h.cfg.Update(func(c *Config) {
		c.Phones = map[string]PhoneKey{
			"p1": {Name: "Owner iPhone", Hash: hashKey("secret-key"), Added: time.Now(), FullOwner: false},
		}
		c.Connections = []AIConnection{{ID: "c1", Name: "Ext", BaseURL: "http://127.0.0.1:1"}}
	})
	h.chatAPI = h.chatHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true})
	}))
	srv := h.phoneHandler()
	do := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, chatReq(method, path, "100.101.1.2:5000", "100.108.208.116:7721",
			map[string]string{"Authorization": "Bearer secret-key", "Content-Type": "application/json"}, body))
		return w
	}

	// Default (FullOwner=false): cannot start new task.
	if w := do("POST", "/phone/tasks", `{"text":"hello"}`); w.Code != http.StatusForbidden {
		t.Fatalf("restricted phone started task: %d", w.Code)
	}

	// Enable FullOwner toggle.
	if err := h.SetPhoneAccess("p1", true); err != nil {
		t.Fatal(err)
	}
	w := do("GET", "/potluck/state", "")
	var state map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &state)
	if w.Code != 200 || state["owner"] != true {
		t.Fatalf("FullOwner phone state should have owner=true: %d %v", w.Code, state)
	}

	// FullOwner phone can start a new task.
	w = do("POST", "/phone/tasks", `{"text":"run check"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"id"`) {
		t.Fatalf("FullOwner POST /phone/tasks failed: %d %s", w.Code, w.Body.String())
	}

	// Lifted 50-task and 60-message/4k/8k hard truncation.
	for i := 0; i < 65; i++ {
		s := st.create(nil, Policy{})
		s.Title = fmt.Sprintf("Task %d", i)
	}
	w = do("GET", "/phone/tasks", "")
	var listRes struct {
		Tasks []PhoneTask `json:"tasks"`
		Total int         `json:"total"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &listRes)
	if len(listRes.Tasks) < 65 {
		t.Fatalf("expected >= 65 tasks without 50-task truncation, got %d", len(listRes.Tasks))
	}

	bigTask := st.create(nil, Policy{})
	longText := strings.Repeat("A", 12000)
	for i := 0; i < 75; i++ {
		bigTask.Messages = append(bigTask.Messages, SMsg{Role: "user", Content: longText})
	}
	w = do("GET", "/phone/tasks/"+bigTask.ID, "")
	var gotTask PhoneTask
	_ = json.Unmarshal(w.Body.Bytes(), &gotTask)
	if len(gotTask.Messages) != 75 || len(gotTask.Messages[0].Text) != 12000 {
		t.Fatalf("expected 75 messages of 12000 chars without 60/4k truncation, got %d msgs of len %d", len(gotTask.Messages), len(gotTask.Messages[0].Text))
	}
}

// P3: PirateFace fit-check (judge) + magnet parsing + web-seed download with SHA-256 verification.
func TestPirateFaceFitCheckAndDownload(t *testing.T) {
	payload := []byte("GGUF-fake-model-content-for-pirateface-test")
	sumBytes := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sumBytes[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/s/"):
			ws := url.QueryEscape(srv.URL + "/files/test-q4.gguf")
			fmt.Fprintf(w, "org/small-model 4.0 GB 12 seeds magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=test-q4.gguf&ws=%s\n", ws)
			fmt.Fprintf(w, "org/huge-model 500.0 GB 3 seeds magnet:?xt=urn:btih:fedcba9876543210fedcba9876543210fedcba98&dn=huge.gguf\n")
		case r.URL.Path == "/files/test-q4.gguf":
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldBase := pirateBaseURL
	pirateBaseURL = srv.URL
	allowPrivateWebSeeds = true
	t.Cleanup(func() { pirateBaseURL = oldBase; allowPrivateWebSeeds = false })

	dir := t.TempDir()
	h := &Host{
		a:   &Agent{dir: dir},
		cfg: loadConfig(dir),
		id:  &Identity{FP: "main"},
		nodes: map[string]*Node{
			"main": {Online: true, Info: NodeInfo{Name: "PC", Cores: 8, RAMTotal: 32 << 30, RAMAvail: 28 << 30, Limits: Limits{Enabled: true, Pedal: 100}}},
		},
	}

	models, err := h.storeSearch("pirateface", "qwen")
	if err != nil || len(models) != 2 {
		t.Fatalf("storeSearch pirateface: %v (%+v)", err, models)
	}
	if models[0].Verdict != "one" || models[0].SizeBytes != 4<<30 || len(models[0].Files) != 1 {
		t.Fatalf("expected small pirate model verdict=one: %+v", models[0])
	}
	if models[1].Verdict != "no" || models[1].SizeBytes != 500<<30 {
		t.Fatalf("expected huge pirate model verdict=no: %+v", models[1])
	}

	// Download via web-seed with matching SHA-256.
	res, err := h.StartPirateDownload(context.Background(), models[0].Magnet, models[0].Repo, wantSHA)
	if err != nil {
		t.Fatalf("StartPirateDownload failed: %v", err)
	}
	if !res.Verified || res.SHA256 != wantSHA || res.Method != "webseed" || res.Size != int64(len(payload)) {
		t.Fatalf("unexpected download result: %+v", res)
	}
	// Mismatched SHA-256 must fail.
	badSHA := strings.Repeat("0", 64)
	if _, err := h.StartPirateDownload(context.Background(), models[0].Magnet, models[0].Repo, badSHA); err == nil {
		t.Fatal("expected SHA-256 mismatch error")
	}
	// Invalid magnet must fail.
	if _, err := parseMagnet("https://not-a-magnet"); err == nil {
		t.Fatal("expected invalid magnet error")
	}
}

// P3: Hugging Face OAuth 2.0 PKCE (S256) flow.
func TestHFOAuthPKCEFlow(t *testing.T) {
	defer setHFKey("")
	var capturedChallenge string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			_ = r.ParseForm()
			verifier := r.FormValue("code_verifier")
			sum := sha256.Sum256([]byte(verifier))
			gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
			if gotChallenge != capturedChallenge {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]string{"error": "invalid_grant", "error_description": "PKCE mismatch"})
				return
			}
			if r.FormValue("code") != "auth-code-123" || r.FormValue("client_id") != "potluck-test-client" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			writeJSON(w, map[string]string{"access_token": "hf_oauth_token_xyz", "scope": "openid profile read-repos"})
		case "/oauth/userinfo":
			if r.Header.Get("Authorization") != "Bearer hf_oauth_token_xyz" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			writeJSON(w, map[string]string{"preferred_username": "jordan-hf"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldAuth, oldTok, oldUI := hfOAuthAuthURL, hfOAuthTokenURL, hfOAuthUserInfoURL
	hfOAuthAuthURL = srv.URL + "/oauth/authorize"
	hfOAuthTokenURL = srv.URL + "/oauth/token"
	hfOAuthUserInfoURL = srv.URL + "/oauth/userinfo"
	t.Cleanup(func() {
		hfOAuthAuthURL, hfOAuthTokenURL, hfOAuthUserInfoURL = oldAuth, oldTok, oldUI
	})

	h := &Host{cfg: loadConfig(t.TempDir())}
	// Config-gated: fails cleanly when no client ID is configured.
	if _, _, err := h.StartHFOAuth("", ""); err == nil {
		t.Fatal("expected error when OAuth client ID is not configured")
	}

	h.cfg.Update(func(c *Config) { c.HFOAuthClientID = "potluck-test-client" })
	authURL, state, err := h.StartHFOAuth("", "")
	if err != nil {
		t.Fatalf("StartHFOAuth: %v", err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	capturedChallenge = u.Query().Get("code_challenge")
	if u.Query().Get("code_challenge_method") != "S256" || capturedChallenge == "" || u.Query().Get("state") != state {
		t.Fatalf("invalid authorize URL: %s", authURL)
	}

	res, err := h.CompleteHFOAuth(context.Background(), state, "auth-code-123")
	if err != nil {
		t.Fatalf("CompleteHFOAuth: %v", err)
	}
	if res.User != "jordan-hf" || currentHFKey() != "hf_oauth_token_xyz" || h.cfg.Get().HFKey != "hf_oauth_token_xyz" {
		t.Fatalf("unexpected OAuth result: %+v, key=%q, cfg=%q", res, currentHFKey(), h.cfg.Get().HFKey)
	}
	// State is one-time use (replay must be rejected).
	if _, err := h.CompleteHFOAuth(context.Background(), state, "auth-code-123"); err == nil {
		t.Fatal("replayed OAuth state should be rejected")
	}
}
