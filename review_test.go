package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestReviewChecksFindings(t *testing.T) {
	root := t.TempDir()
	code := "package x\n\nfunc get(m map[string]int, k string) int {\n\tmu.Lock()\n\treturn m[k]\n}\n"
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}
	_, st := withFakeModel(t,
		`call:report_finding:{"file":"a.go","line":4,"title":"get never unlocks mu","why":"every later Lock waits for ever"}`,
		`call:report_finding:{"file":"a.go","line":5,"title":"m can be nil","why":"made up"}`,
		`call:report_finding:{"file":"a.go","line":4,"title":"get never unlocks mu","why":"again"}`,
		"text:I looked at a.go.",
		// The first check: real, with a quote that is in the file.
		`call:find_definition:{"name":"get"}`,
		`call:verdict:{"real":true,"quotes":[{"file":"a.go","line":3,"text":"func get(m map[string]int, k string) int {\n\tmu.Lock()\n\treturn m[k]"}],"reason":"Lock with no Unlock."}`,
		// The second: claimed real with a quote that is not there, then given up.
		`call:verdict:{"real":true,"quotes":[{"file":"a.go","line":5,"text":"if m == nil { panic() }"}],"reason":"nil map"}`,
		`call:verdict:{"real":false,"quotes":[{"file":"a.go","line":5,"text":"return m[k]"},{"file":"a.go","line":3,"text":"func get(m map[string]int, k string) int {"}],"reason":"Reading a nil map is fine in Go."}`,
	)
	s := st.create(&ProjectRef{Root: root, Name: "x"}, Policy{Files: "read"})
	s.Mode = "review"
	_ = st.send(s, "Review a.go")
	waitStatus(t, s, "idle", "error")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		n := len(s.Findings)
		done := n == 2 && s.Findings[1].Verdict != ""
		s.mu.Unlock()
		if done {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.Findings) != 2 {
		t.Fatalf("findings: %+v", s.Findings)
	}
	if f := s.Findings[0]; f.Verdict != "confirmed" || len(f.Proof) != 1 || f.Proof[0].Line != 3 {
		t.Fatalf("first finding: %+v", f)
	}
	if f := s.Findings[1]; f.Verdict != "rejected" {
		t.Fatalf("second finding: %+v", f)
	}
	last := s.Messages[len(s.Messages)-1].Content
	if !strings.Contains(last, "1 confirmed with proof, 1 judged not real") || !strings.Contains(last, "get never unlocks mu") {
		t.Fatalf("result: %s", last)
	}
	s.mu.Unlock()
	defer s.mu.Lock()
	for _, tl := range st.tools(t.Context(), s) {
		if tl.Function.Name == "edit_file" || tl.Function.Name == "write_file" {
			t.Fatal("a review can change files")
		}
	}
	if _, err := os.Stat(filepath.Join(st.dir, s.ID+"-output")); err == nil {
		t.Fatal("checks wrote output files")
	}
}

func TestQuoteInFile(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "b.go"), []byte("a\n\nfunc f() {\n    x := 1\n\n    return x + yourLongName\n}\n"), 0o644)
	cases := []struct {
		q    Quote
		at   int
		want bool
	}{
		{Quote{"b.go", 4, "x := 1\nreturn x + yourLongName"}, 4, true},               // blank line and indentation ignored
		{Quote{"b.go", 6, "     6\treturn x + yourLongName"}, 6, true},               // copied with its line number
		{Quote{"b.go", 40, "x := 1"}, 0, false},                                      // far from where it was said to be
		{Quote{"b.go", 4, "x := 2"}, 0, false},                                       // not in the file
		{Quote{"../b.go", 4, "x := 1"}, 0, false},                                    // outside the project
		{Quote{"b.go", 3, "func f() {\n    x := 1\n\n    return x + your"}, 3, true}, // the last line may be partial
	}
	for i, c := range cases {
		at, ok := quoteInFile(root, c.q)
		if ok != c.want || at != c.at {
			t.Errorf("case %d: got %d %v", i, at, ok)
		}
	}
}

func TestSummaryReusesTheConversation(t *testing.T) {
	f, st := withFakeModel(t, "text:the summary", "text:done")
	st.host.lastCtx = 16384
	s := st.create(nil, Policy{})
	for i := 0; i < 20; i++ {
		s.Messages = append(s.Messages, SMsg{Role: "user", Content: "old", At: time.Now()}, SMsg{Role: "assistant", Content: "old answer", At: time.Now()})
	}
	s.lastPrompt, s.lastPromptN = 11000, len(s.Messages)
	_ = st.send(s, "carry on")
	waitStatus(t, s, "idle", "error")
	f.mu.Lock()
	defer f.mu.Unlock()
	sum := f.seen[0]
	if len(sum) < 40 || sum[0]["role"] != "system" || sum[len(sum)-1]["content"] != summaryAsk || sum[1]["content"] != "old" {
		t.Fatalf("the summary was not asked within the conversation: %d messages, last %v", len(sum), sum[len(sum)-1])
	}
	// And when that fails, the log is summarised on its own.
	f2, st2 := withFakeModel(t, "fail:too long", "text:the summary", "text:done")
	st2.host.lastCtx = 16384
	s2 := st2.create(nil, Policy{})
	for i := 0; i < 20; i++ {
		s2.Messages = append(s2.Messages, SMsg{Role: "user", Content: "old", At: time.Now()}, SMsg{Role: "assistant", Content: "old answer", At: time.Now()})
	}
	s2.lastPrompt, s2.lastPromptN = 11000, len(s2.Messages)
	_ = st2.send(s2, "carry on")
	waitStatus(t, s2, "idle", "error")
	s2.mu.Lock()
	first := s2.Messages[0].Content
	s2.mu.Unlock()
	f2.mu.Lock()
	n := len(f2.seen[1])
	f2.mu.Unlock()
	if n != 2 || !strings.Contains(first, "the summary") {
		t.Fatalf("fallback: %d messages, first %q", n, first)
	}
}

func TestTaskSurvivesTooLongResults(t *testing.T) {
	root := t.TempDir()
	big := strings.Repeat("x := 1 // filler line for a long file\n", 900)
	_ = os.WriteFile(filepath.Join(root, "big.go"), []byte("package x\n\nfunc a() {\n"+big+"}\n"), 0o644)
	f, st := withFakeModel(t,
		`call:read_file:{"path":"big.go"}`,
		"error:request (18380 tokens) exceeds the available context size (16384 tokens), try increasing it",
		"text:done")
	s := st.create(&ProjectRef{Root: root, Name: "x"}, Policy{Files: "read"})
	_ = st.send(s, "look at big.go")
	waitStatus(t, s, "idle", "error")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Status != "idle" {
		t.Fatalf("status %s: %s", s.Status, s.Error)
	}
	var tool string
	for _, m := range s.Messages {
		if m.Role == "tool" {
			tool = m.Content
		}
	}
	if !strings.Contains(tool, "lines: its outline, then the first 81") || !strings.Contains(tool, "func a") {
		t.Fatalf("long file read whole: %.300s", tool)
	}
	f.mu.Lock()
	n := len(f.seen)
	f.mu.Unlock()
	if n != 3 {
		t.Fatalf("%d requests, want 3 (the step tried again once)", n)
	}
}

// A conversation already too full to ask for the summary within it goes straight to
// summarising the log, and what is kept after the summary leaves room for the next step
// (seen: a review summarising every step for four hours without moving on).
func TestFullTaskSummarisesAndMovesOn(t *testing.T) {
	f, st := withFakeModel(t, "text:the summary", "text:done")
	st.host.lastCtx = 16384
	s := st.create(nil, Policy{})
	for i := 0; i < 10; i++ {
		s.Messages = append(s.Messages, SMsg{Role: "user", Content: "old", At: time.Now()}, SMsg{Role: "assistant", Content: "old answer", At: time.Now()})
	}
	big := strings.Repeat("a line of a file that was read whole\n", 400) // about 4,800 tokens each
	for i := 0; i < 3; i++ {
		s.Messages = append(s.Messages, SMsg{Role: "assistant", Calls: []SToolCall{{ID: fmt.Sprint("c", i), Name: "read_file", Args: "{}"}}, At: time.Now()},
			SMsg{Role: "tool", CallID: fmt.Sprint("c", i), Name: "read_file", Content: big, At: time.Now()})
	}
	s.lastPrompt, s.lastPromptN = 4000, 20
	_ = st.send(s, "carry on")
	waitStatus(t, s, "idle", "error")
	f.mu.Lock()
	n := len(f.seen[0])
	f.mu.Unlock()
	if n != 2 {
		t.Fatalf("the summary was asked within a full conversation (%d messages)", n)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := 0
	for _, m := range s.Messages[1:] {
		kept += len(m.Content)
	}
	if !strings.Contains(s.Messages[0].Content, "the summary") || kept/3 > 16384/3 {
		t.Fatalf("after the summary %d tokens are kept", kept/3)
	}
}

func TestStepThinkBudgetLeavesRoom(t *testing.T) {
	for _, c := range []struct {
		ctx, used int
		lvl       string
		want      int
	}{
		{16384, 2000, "medium", 2048},  // plenty of room: the medium limit
		{16384, 2000, "high", 4096},    // plenty of room: the high limit
		{16384, 10741, "medium", 2048}, // the step that thought 5,205 tokens on Monolith
		{16384, 12000, "high", 1424},   // half of what is left after the answer
		{16384, 15800, "medium", 256},  // nearly full: the floor
		{131072, 2000, "high", 4096},
	} {
		if got := stepThinkBudget(c.ctx, c.used, c.lvl); got != c.want {
			t.Errorf("stepThinkBudget(%d, %d, %s) = %d, want %d", c.ctx, c.used, c.lvl, got, c.want)
		}
	}
}

// A summary written on its own that reaches its length limit is kept, not a failed task.
func TestSummaryCutOffIsKept(t *testing.T) {
	_, st := withFakeModel(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "The task so far: read fit.go"}, "finish_reason": "length"}}})
	}))
	defer srv.Close()
	old := portChat
	portChat, _ = strconv.Atoi(strings.Split(srv.Listener.Addr().String(), ":")[1])
	defer func() { portChat = old }()
	text, err := st.summariseLog(t.Context(), "potluck", []SMsg{{Role: "user", Content: "Explain fit"}}, 16384)
	if err != nil || !strings.Contains(text, "read fit.go") || !strings.Contains(text, "cut off") {
		t.Fatalf("%q %v", text, err)
	}
}
