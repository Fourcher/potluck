package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSurveyOnlyForNewProjectTasks(t *testing.T) {
	st := &sessionStore{}
	s := &Session{Messages: []SMsg{{Role: "user", Content: "fix it"}}}
	if st.startSurvey(context.Background(), s) != nil {
		t.Fatal("a task with no project should get no survey")
	}
	s.Project = &ProjectRef{Root: t.TempDir()}
	s.Policy.Files = "ask"
	if st.startSurvey(context.Background(), s) != nil {
		t.Fatal("a task that asks before reading should get no survey")
	}
}

func TestTakeFoundDrainsWhatArrived(t *testing.T) {
	st := &sessionStore{}
	s := &Session{subs: map[chan SEvent]bool{}}
	ch := make(chan surveyReport, 2)
	ch <- surveyReport{text: "a"}
	ch <- surveyReport{text: "b"}
	takeFound(st, s, ch)
	if len(s.Messages) != 2 || s.Messages[1].Content != "b" {
		t.Fatalf("got %+v", s.Messages)
	}
	takeFound(st, s, nil)
}

func TestAwaitFoundWaitsForALateReport(t *testing.T) {
	st := &sessionStore{}
	s := &Session{subs: map[chan SEvent]bool{}}
	ch := make(chan surveyReport, 1)
	go func() { time.Sleep(50 * time.Millisecond); ch <- surveyReport{text: "late"} }()
	if !awaitFound(context.Background(), st, s, ch) || len(s.Messages) != 1 || !strings.HasPrefix(s.Messages[0].Content, "late") {
		t.Fatalf("got %+v", s.Messages)
	}
	old := surveyLateWait
	surveyLateWait = 10 * time.Millisecond
	defer func() { surveyLateWait = old }()
	if awaitFound(context.Background(), st, s, ch) {
		t.Fatal("nothing more was coming")
	}
}

// Integration test on a real git repo using st.send(): verifies both startSurvey fires
// despite gitContext being prepended, and mentionsWeb inspects the real user prompt.
func TestGitRepoSurveyAndMentionsWeb(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	gitRun("init")
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", "main.go")
	gitRun("commit", "-m", "initial")

	_, st := withFakeModel(t, "text:survey report", "text:all done")
	st.host.mu.Lock()
	st.host.crew = map[string]*CrewMember{
		"worker1": {Name: "worker1", Node: "n1", NodeName: "Node1", Phase: "running", Ctx: 16384},
	}
	st.host.mu.Unlock()

	// Build session with a web-mentioning prompt via st.send() on the real git repo.
	s := st.create(&ProjectRef{Root: repo, Name: "demo"}, Policy{Files: "read"})
	// Verify startSurvey fires and mentionsWeb detects web after gitContext is prepended by st.send().
	// Pause the background run cleanly by using a cancelled/quick fake reply and inspecting before/via helpers.
	if err := st.send(s, "Check https://example.com/docs and inspect main.go"); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s, "idle", "error")

	s.mu.Lock()
	msgs := append([]SMsg(nil), s.Messages...)
	s.mu.Unlock()
	if len(msgs) < 2 || !isGitContext(msgs[0]) {
		t.Fatalf("expected gitContext as first message, got %+v", msgs)
	}
	if !st.mentionsWeb(s) {
		t.Fatal("mentionsWeb returned false on git repo even though actual prompt contains https://example.com/docs")
	}

	// Verify startSurvey returns a non-nil channel when Messages has [gitContext, realPrompt] and Steps == 0.
	s2 := st.create(&ProjectRef{Root: repo, Name: "demo"}, Policy{Files: "read"})
	g := gitContext(repo)
	if g == "" {
		t.Fatal("expected non-empty gitContext on git init repo")
	}
	s2.Messages = []SMsg{
		{Role: "user", Content: g, GitContext: true, At: time.Now()},
		{Role: "user", Content: "Inspect main.go for issues", At: time.Now()},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sr := st.startSurvey(ctx, s2)
	if sr == nil || sr.ch == nil {
		t.Fatal("startSurvey returned nil on a git repo with a running crew member")
	}
	defer sr.stop()
	if st.mentionsWeb(s2) {
		t.Fatal("mentionsWeb should be false when prompt does not mention the web")
	}
	// Mid-task web mention should enable mentionsWeb dynamically.
	s2.mu.Lock()
	s2.Messages = append(s2.Messages, SMsg{Role: "user", Content: "Now look up https://go.dev", At: time.Now()})
	s2.mu.Unlock()
	if !st.mentionsWeb(s2) {
		t.Fatal("mentionsWeb should turn true when a follow-up user message mentions the web")
	}

	// On macOS, run_applescript must not be stripped from project tasks.
	if runtime.GOOS == "darwin" {
		tools := st.tools(context.Background(), s2)
		hasAppleScript := slices.ContainsFunc(tools, func(x toolSpec) bool { return x.Function.Name == "run_applescript" })
		if !hasAppleScript {
			t.Fatal("run_applescript was stripped on macOS project task")
		}
	}
}
