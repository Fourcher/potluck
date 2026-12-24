package main

// Agent sessions: tasks that run inside Potluck, so they keep going with the browser closed
// and can be watched and answered from anywhere (the chat page, the iPhone app, a
// notification). Local models are slow; a task should be something you set and forget.
//
// A session holds its conversation, its project (if any), its permission policy and what was
// approved. Potluck runs the loop itself: ask the model, run the tools it calls, feed the
// results back, until the model is done. Whenever something needs the person (a command, a
// file change, a connector, or a question the model asks), it becomes a Question in one queue
// that any client can answer with yes, no, or their own words. Sessions are saved to disk
// after every step.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Policy is what a session may do without asking.
type Policy struct {
	Files      string          `json:"files"`      // ask | read (read freely, ask before changes) | edit (all freely)
	Commands   string          `json:"commands"`   // ask | auto
	Connectors map[string]bool `json:"connectors"` // switched-on MCP servers (started only if on)
	All        bool            `json:"all"`        // approve everything: nothing asks (the person accepted the warning)
	Thinking   bool            `json:"thinking"`
	// ThinkLevel optionally pins a thinking effort ("minimal", "low", "medium", "high", "xhigh", "max").
	ThinkLevel string `json:"thinkLevel,omitempty"`
	// ThinkBudget optionally caps reasoning tokens per step (0 = uncapped up to remaining context).
	ThinkBudget int `json:"thinkBudget,omitempty"`
	// MaxSteps overrides the default per-run step limit (0 = generous default, <0 = unlimited).
	MaxSteps int `json:"maxSteps,omitempty"`
	// MaxFindings optionally caps review findings (0 = unlimited).
	MaxFindings int `json:"maxFindings,omitempty"`
	// MaxCuts optionally overrides consecutive length-cut retries (0 = default).
	MaxCuts int `json:"maxCuts,omitempty"`
	// NudgeEvery optionally injects a "finish now" reminder every N steps (0 = off by default).
	NudgeEvery int `json:"nudgeEvery,omitempty"`
	// AllowCommands lets a code review run shell commands (tests, linters, builds) even without Policy.All.
	AllowCommands bool `json:"allowCommands,omitempty"`
	// ExtraRoots are additional directories the project file tools may access besides the project root.
	ExtraRoots []string `json:"extraRoots,omitempty"`
	// AwayMinutes: how long a question waits for the person before the task carries on by
	// itself (0: the default, 30 minutes; below 0: it waits for ever).
	AwayMinutes int `json:"awayMinutes,omitempty"`
	// AwayApprove: when true (or when All is true), an away timeout approves pending permission
	// requests instead of denying them so unattended overnight tasks keep moving.
	AwayApprove bool `json:"awayApprove,omitempty"`
	// MaxResumes overrides how many times a task may auto-resume after Potluck restarts (0 = default 10, <0 = unlimited).
	MaxResumes int `json:"maxResumes,omitempty"`
}

// awayUnit is a minute (tests make it shorter).
var awayUnit = time.Minute

// awayAfter is how long a question waits before it is answered for an absent person.
func (p Policy) awayAfter() time.Duration {
	switch {
	case p.AwayMinutes < 0:
		return 0
	case p.AwayMinutes == 0:
		return 30 * awayUnit
	}
	return time.Duration(p.AwayMinutes) * awayUnit
}

// awayAnswer is what a question gets when nobody answered in time. A task left running at
// night must not stop at the first question until morning; nor may it do what was not
// approved. So: a question to the person gets "decide safely yourself", and an approval is
// not given, the model told to carry on without it and say so at the end.
func awayAnswer(kind string, waited time.Duration) string {
	mins := int(waited / awayUnit)
	if kind == "ask" {
		return fmt.Sprintf("(No answer: the person has been away for %d minutes. Choose the safest reasonable option yourself, say which you chose and why, and carry on. Mention it in your final report.)", mins)
	}
	return fmt.Sprintf("(No answer within %d minutes: the person is away, so this was not approved and not done. Carry on without it if you can, and list it in your final report as waiting for their approval.)", mins)
}

// Grants are standing yeses given during a session ("yes, and don't ask again").
type Grants struct {
	Read, Write, Run, Browser, Screen, Memory bool
	Connectors                                map[string]bool
}

type SMsg struct {
	Role       string      `json:"role"` // user | assistant | tool
	Content    string      `json:"content"`
	Reasoning  string      `json:"reasoning,omitempty"`
	Calls      []SToolCall `json:"calls,omitempty"`
	CallID     string      `json:"callId,omitempty"`
	Name       string      `json:"name,omitempty"`       // tool messages: which tool
	State      string      `json:"state,omitempty"`      // tool messages: ok | error | denied
	Images     []string    `json:"images,omitempty"`     // user messages: pictures for a model that can see (file paths)
	GitContext bool        `json:"gitContext,omitempty"` // injected git snapshot, not a user prompt
	At         time.Time   `json:"at"`
	Stats      *StepStats  `json:"stats,omitempty"` // assistant messages: what the step cost
	cut        bool        // the engine ended this answer at its length limit, not because it was done
}

// isGitContext identifies injected git-state messages so survey and web-tool checks look at
// the person's actual task prompt rather than the prepended git status block.
func isGitContext(m SMsg) bool {
	return m.GitContext || strings.HasPrefix(m.Content, gitContextPrefix)
}

// StepStats is the engine's own account of one step: how much of the conversation it read
// fresh, how much it took from what it already held, and how long reading and writing took.
// It is what shows whether something keeps making the model read the whole task again.
type StepStats struct {
	Read    int     `json:"read"`              // tokens read fresh
	Cached  int     `json:"cached"`            // tokens reused from the engine's memory
	Wrote   int     `json:"wrote"`             // tokens written (thinking included)
	ReadMs  float64 `json:"readMs"`            // time spent reading
	WriteMs float64 `json:"writeMs"`           // time spent writing
	Guessed int     `json:"guessed,omitempty"` // words guessed from earlier text (ngram-mod)
	Kept    int     `json:"kept,omitempty"`    // of those, the ones the model wrote too
}

type SToolCall struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Args string `json:"args"`
}

// Question is something only the person can decide. Answer "yes", "no", "always" (yes, and
// stop asking about this kind of thing in this session), or anything else in their own words.
type Question struct {
	ID       string    `json:"id"`
	Session  string    `json:"session"`
	Title    string    `json:"title"`  // one line: what is being asked
	Detail   string    `json:"detail"` // the command, the change, the full question
	Kind     string    `json:"kind"`   // run | read | write | connector | ask | plan
	Created  time.Time `json:"created"`
	Answer   string    `json:"answer,omitempty"`
	Auto     bool      `json:"auto,omitempty"` // answered by Potluck: nobody answered in time
	answered chan string
}

type Session struct {
	ID       string      `json:"id"`
	Title    string      `json:"title"`
	Kind     string      `json:"kind,omitempty"` // "" for a task, "helper" for the Potluck helper
	Mode     string      `json:"mode,omitempty"` // "review": a code review, its findings checked (review.go)
	Findings []Finding   `json:"findings,omitempty"`
	Plan     []PlanStep  `json:"plan,omitempty"` // the task's own to-do list (update_plan), kept through summaries
	Project  *ProjectRef `json:"project,omitempty"`
	Created  time.Time   `json:"created"`
	Updated  time.Time   `json:"updated"`
	Status   string      `json:"status"` // idle | working | waiting | error | stopped
	Error    string      `json:"error,omitempty"`
	Policy   Policy      `json:"policy"`
	Grants   Grants      `json:"grants"`
	Messages []SMsg      `json:"messages"`
	Question  *Question `json:"question,omitempty"`  // the open question, if waiting
	Steps     int       `json:"steps"`
	StartedAt time.Time `json:"startedAt,omitempty"` // when the current working run began
	// System: the task's instructions as the model first read them (taskSystem), kept so
	// every later step, and the task after a restart, starts with exactly the same text.
	System string `json:"system,omitempty"`
	// Report sums up the last run (taskReport).
	Report string `json:"report,omitempty"`
	// Inbox: messages the person sent while the task worked, given to it at its next step.
	Inbox []string `json:"inbox,omitempty"`
	// Resumed: how often it carried on by itself after Potluck restarted (resumeInterrupted).
	Resumed  int    `json:"resumed,omitempty"`
	Schedule string `json:"schedule,omitempty"` // the schedule that started it (schedules.go)
	// In a git repository: where the task started (taskchanges.go), for its changes and undo.
	GitBase      string   `json:"gitBase,omitempty"`
	GitUntracked []string `json:"gitUntracked,omitempty"`
	// TaskEnd: what the task left in each file it changed (noteTaskEnd), so undo leaves alone
	// a file changed since.
	TaskEnd     map[string]string `json:"taskEnd,omitempty"`
	interrupted bool              // Potluck restarted while it ran

	lastPrompt  int // tokens the model read last time, to know when to make room
	lastPromptN int // how many messages the task had then
	mu          sync.Mutex
	cancel      context.CancelFunc
	// mcpByName: the connector tools offered at the last step, by the name the model sees
	// (cleaned up and cut to 64 characters, so it cannot be read back into the connector's
	// own name, which may hold spaces or colons).
	mcpByName map[string]MCPTool
	SystemKey string `json:"systemKey,omitempty"` // what System was made for (taskSystem)
	subs      map[chan SEvent]bool
	// saveMu keeps one save at a time from snapshot to rename (two could land in the wrong
	// order); deleted, under it, stops a run that is still ending from writing a deleted task
	// back to disk.
	saveMu  sync.Mutex
	deleted bool
	runDone chan struct{} // closed when the active run goroutine exits
	web     int8          // whether the task is about the web: 0 not yet decided, 1 yes, 2 no (mentionsWeb)
	crew    string        // an explore helper: the crew member it runs on, and that member's memory
	crewCtx int
	slotSaved bool // whether this session's KV/prompt cache slot has been saved to SSD
}

type ProjectRef struct {
	Root string `json:"root"`
	Name string `json:"name"`
}

// SEvent is what watchers of a session receive.
type SEvent struct {
	Type       string     `json:"type"` // delta | message | tool | plan | sync | question | status
	Text       string     `json:"text,omitempty"`
	Reasoning  string     `json:"reasoning,omitempty"`
	Msg        *SMsg      `json:"msg,omitempty"`
	Question   *Question  `json:"question,omitempty"`
	Status     string     `json:"status,omitempty"`
	Error      string     `json:"error,omitempty"`
	Steps      int        `json:"steps,omitempty"`
	Plan       []PlanStep `json:"plan,omitempty"`
	Tool       string     `json:"tool,omitempty"`
	ToolTarget string     `json:"toolTarget,omitempty"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	Report     string     `json:"report,omitempty"`
}

type sessionStore struct {
	mu             sync.Mutex
	grantsMu       sync.Mutex
	closed         bool
	dir            string
	host           *Host
	sessions       map[string]*Session
	notify         func(q *Question, s *Session) // phones and other alerts (set by the host)
	notifyEnd      func(s *Session)              // a task finished or stopped with an error
	lease          *modelLease                   // which task uses the model now (takeModel)
	lastSlot       string                        // session ID currently resident in llama-server slot 0
	slotCacheForce bool                          // tests may enable SSD slot save/restore against a mock server
	bgWG           sync.WaitGroup                // tracks active session runs and background survey goroutines
	surveys        map[*surveyRun]bool           // active survey runs, cancelled on store close
}

func (st *sessionStore) registerSurvey(sr *surveyRun) {
	st.mu.Lock()
	if st.surveys == nil {
		st.surveys = map[*surveyRun]bool{}
	}
	st.surveys[sr] = true
	st.mu.Unlock()
}

func (st *sessionStore) unregisterSurvey(sr *surveyRun) {
	st.mu.Lock()
	delete(st.surveys, sr)
	st.mu.Unlock()
}

// close stops all active sessions and background survey goroutines and waits for them to exit.
func (st *sessionStore) close() {
	st.mu.Lock()
	st.closed = true
	sessions := make([]*Session, 0, len(st.sessions))
	for _, s := range st.sessions {
		sessions = append(sessions, s)
	}
	surveys := make([]*surveyRun, 0, len(st.surveys))
	for sr := range st.surveys {
		surveys = append(surveys, sr)
	}
	st.mu.Unlock()
	for _, s := range sessions {
		st.stop(s)
	}
	for _, sr := range surveys {
		sr.cancel()
	}
	st.bgWG.Wait()
}

func newSessionStore(h *Host, data string) *sessionStore {
	st := &sessionStore{dir: filepath.Join(data, "sessions"), host: h, sessions: map[string]*Session{}}
	_ = os.MkdirAll(st.dir, 0o700)
	files, _ := filepath.Glob(filepath.Join(st.dir, "*.json"))
	for _, f := range files {
		base := filepath.Base(f)
		if base == "schedules.json" || base == "project-grants.json" {
			continue
		}
		var s Session
		if readJSONFile(f, &s) == nil && s.ID != "" {
			if s.Status == "working" || s.Status == "waiting" {
				s.Status, s.Error = "stopped", "Potluck restarted while this was running. Send a message to carry on."
				s.Question = nil
				s.interrupted = true
			}
			s.subs = map[chan SEvent]bool{}
			st.sessions[s.ID] = &s
		}
	}
	return st
}

// resumeInterrupted carries on with the tasks Potluck's restart cut off, once it is up again:
// a task left running for the night should not end because the computer updated or rebooted.
// Each task resumes by itself at most twice, so one that keeps bringing Potluck down does not
// keep doing it. A call that was cut off gets "Stopped before it ran" (apiMessages) and the
// model can make it again, asking again if it needs approval.
var resumeAfter = time.Minute

func (st *sessionStore) resumeInterrupted() {
	time.Sleep(resumeAfter)
	st.mu.Lock()
	var list []*Session
	for _, s := range st.sessions {
		list = append(list, s)
	}
	st.mu.Unlock()
	for _, s := range list {
		s.saveMu.Lock()
		deleted := s.deleted
		s.saveMu.Unlock()
		if deleted {
			continue
		}
		s.mu.Lock()
		maxResumes := s.Policy.MaxResumes
		if maxResumes == 0 {
			maxResumes = 10
		}
		ok := s.interrupted && s.Status == "stopped" && (maxResumes < 0 || s.Resumed < maxResumes)
		if ok {
			s.interrupted = false
			s.Resumed++
		}
		s.mu.Unlock()
		if ok {
			_ = st.send(s, "(Potluck restarted while you were working. Carry on with the task from where you were; redo any step that was cut off.)")
		}
	}
}

func (st *sessionStore) save(s *Session) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if s.deleted {
		return
	}
	s.mu.Lock()
	b, err := json.MarshalIndent(s, "", " ")
	s.mu.Unlock()
	if err == nil {
		tmp := filepath.Join(st.dir, s.ID+".json.tmp")
		if os.WriteFile(tmp, b, 0o600) == nil {
			_ = os.Rename(tmp, filepath.Join(st.dir, s.ID+".json"))
		}
	}
}

func (s *Session) emit(ev SEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.subs {
		select {
		case ch <- ev:
		default: // a slow watcher misses deltas, never blocks the task
		}
	}
}

func (s *Session) setStatus(status, errText string) {
	s.mu.Lock()
	s.Status, s.Error, s.Updated = status, errText, time.Now()
	s.mu.Unlock()
	s.emit(SEvent{Type: "status", Status: status, Error: errText})
}

// ---------- creating, talking, answering ----------

func (st *sessionStore) create(project *ProjectRef, pol Policy) *Session {
	s := &Session{ID: randomHex(8), Created: time.Now(), Updated: time.Now(), Status: "idle", Policy: pol, Project: project, subs: map[chan SEvent]bool{}}
	if s.Policy.Files == "" {
		s.Policy.Files = "read"
	}
	if s.Policy.Commands == "" {
		s.Policy.Commands = "ask"
	}
	if project != nil {
		s.Title = project.Name
		// Approvals kept for this project in earlier sessions carry over.
		if g, ok := st.projectGrants(project.Root); ok {
			s.Grants = g
		}
	}
	st.mu.Lock()
	st.sessions[s.ID] = s
	st.mu.Unlock()
	st.save(s)
	return s
}

func (st *sessionStore) get(id string) *Session {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.sessions[id]
}

// send adds the person's message and starts the loop if it is not running.
func (st *sessionStore) send(s *Session, text string) error {
	return st.sendWithImages(s, text, nil)
}

func (st *sessionStore) saveDataURIImages(s *Session, dataURIs []string) []string {
	if len(dataURIs) == 0 {
		return nil
	}
	dir := filepath.Join(st.dir, s.ID+"-output")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	var saved []string
	for i, raw := range dataURIs {
		if i >= 4 {
			break
		}
		header, payload, ok := strings.Cut(raw, ",")
		if !ok || !strings.HasPrefix(header, "data:image/") || !strings.Contains(header, ";base64") {
			continue
		}
		ext := ".png"
		switch {
		case strings.Contains(header, "jpeg"), strings.Contains(header, "jpg"):
			ext = ".jpg"
		case strings.Contains(header, "webp"):
			ext = ".webp"
		case strings.Contains(header, "gif"):
			ext = ".gif"
		}
		b, err := base64.StdEncoding.DecodeString(payload)
		if err != nil || len(b) == 0 || len(b) > 10<<20 {
			continue
		}
		p := filepath.Join(dir, fmt.Sprintf("img-%d-%d%s", time.Now().UnixNano(), i, ext))
		if os.WriteFile(p, b, 0o600) == nil {
			saved = append(saved, p)
		}
	}
	return saved
}

func (st *sessionStore) sendWithImages(s *Session, text string, images []string) error {
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return errors.New("Potluck is shutting down")
	}
	st.mu.Unlock()
	text = strings.TrimSpace(text)
	if text == "" && len(images) == 0 {
		return errors.New("write a message")
	}
	if text == "" && len(images) > 0 {
		text = "(Attached image)"
	}
	savedImgs := st.saveDataURIImages(s, images)
	s.saveMu.Lock()
	deleted := s.deleted
	s.saveMu.Unlock()
	if deleted {
		return errors.New("this task was deleted")
	}
	s.mu.Lock()
	if s.Status == "waiting" {
		s.mu.Unlock()
		return errors.New("this task is waiting for your answer to its question: answer it first")
	}
	if s.Status == "working" {
		// Kept for the model's next step, instead of making the person stop a long answer
		// half-way just to add a note.
		s.Inbox = append(s.Inbox, text)
		s.mu.Unlock()
		s.emit(SEvent{Type: "status", Status: "working", Error: "Your message is kept for the task's next step"})
		st.save(s)
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	if len(s.Messages) == 0 && s.Project != nil {
		// A task starting in a git repository knows its branch, what is uncommitted and the
		// latest commits (in its first message, not its instructions, which stay the same).
		root := s.Project.Root
		// Working from here on: a second message while git answers goes to the inbox
		// instead of starting a second run beside this one.
		s.Status, s.Error = "working", ""
		s.mu.Unlock()
		g := gitContext(root)
		base, untracked := gitStart(root, s.ID)
		s.saveMu.Lock()
		deleted = s.deleted
		s.saveMu.Unlock()
		s.mu.Lock()
		if deleted || ctx.Err() != nil {
			s.cancel = nil
			if s.Status == "working" {
				s.Status = "stopped"
			}
			s.mu.Unlock()
			cancel()
			return errors.New("stopped")
		}
		s.GitBase, s.GitUntracked = base, untracked
		if g != "" && len(s.Messages) == 0 {
			s.Messages = append(s.Messages, SMsg{Role: "user", Content: g, GitContext: true, At: time.Now()})
		}
	}
	s.Messages = append(s.Messages, SMsg{Role: "user", Content: text, Images: savedImgs, At: time.Now()})
	if s.Title == "" || (s.Project != nil && s.Title == s.Project.Name && len(s.Messages) <= 2) {
		s.Title = titleOf(text, s.Project)
	}
	runDone := make(chan struct{})
	s.runDone = runDone
	now := time.Now()
	s.Status, s.Error, s.StartedAt = "working", "", now // from the moment it is sent, so no one sees it as finished
	s.mu.Unlock()
	s.emit(SEvent{Type: "status", Status: "working", StartedAt: &now})
	st.save(s)
	st.bgWG.Add(1)
	go func() {
		defer st.bgWG.Done()
		defer close(runDone)
		st.run(ctx, s)
	}()
	return nil
}

func titleOf(text string, p *ProjectRef) string {
	t := strings.Join(strings.Fields(text), " ")
	if r := []rune(t); len(r) > 48 {
		t = string(r[:46]) + "…" // whole characters, never half of one
	}
	if p != nil {
		return p.Name + ": " + t
	}
	return t
}

func (st *sessionStore) stop(s *Session) {
	s.mu.Lock()
	c, q := s.cancel, s.Question
	s.mu.Unlock()
	if c != nil {
		c()
	}
	if q != nil {
		select {
		case q.answered <- "no":
		default:
		}
	}
}

// answer resolves the open question.
func (st *sessionStore) answer(s *Session, qid, ans string) error {
	s.mu.Lock()
	q := s.Question
	s.mu.Unlock()
	if q == nil || q.ID != qid {
		return errors.New("that question has already been answered")
	}
	ans = strings.TrimSpace(ans)
	if ans == "" {
		return errors.New("give an answer")
	}
	select {
	case q.answered <- ans:
		return nil
	default:
		return errors.New("that question has already been answered")
	}
}

// questions lists every open question across sessions, newest first (for phones).
func (st *sessionStore) questions() []*Question {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []*Question
	for _, s := range st.sessions {
		s.mu.Lock()
		if s.Question != nil {
			out = append(out, s.Question)
		}
		s.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

// ask puts a question to the person and waits for the answer.
func (st *sessionStore) ask(ctx context.Context, s *Session, kind, title, detail string) (string, error) {
	q := &Question{ID: randomHex(6), Session: s.ID, Title: title, Detail: detail, Kind: kind, Created: time.Now(), answered: make(chan string, 1)}
	s.mu.Lock()
	s.Question = q
	s.mu.Unlock()
	s.setStatus("waiting", "")
	s.emit(SEvent{Type: "question", Question: q})
	st.save(s)
	if st.notify != nil {
		go st.notify(q, s)
	}
	s.mu.Lock()
	wait := s.Policy.awayAfter()
	awayApprove := s.Policy.All || s.Policy.AwayApprove
	s.mu.Unlock()
	var away <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		away = t.C
	}
	st.giveModel(s) // nothing to compute while the person decides
	var ans string
	auto := false
	select {
	case ans = <-q.answered:
	case <-ctx.Done():
		ans = "no"
	case <-away:
		select {
		case ans = <-q.answered: // answered at the same moment: the person's answer counts
		default:
			if kind != "ask" && awayApprove {
				ans, auto = "yes", true
			} else {
				ans, auto = awayAnswer(kind, wait), true
			}
		}
	}
	// A question is never changed once shown (watchers read it without the lock): the
	// answered one is a copy.
	done := *q
	done.Answer, done.Auto = ans, auto
	s.mu.Lock()
	s.Question = nil
	s.mu.Unlock()
	s.setStatus("working", "")
	s.emit(SEvent{Type: "question", Question: &done})
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return ans, nil
}

// ---------- permissions ----------

// allowed decides whether a tool call may run, asking the person if the policy says so.
// It returns "" to go ahead, or the text to give the model instead of running it.
func (st *sessionStore) allowed(ctx context.Context, s *Session, call SToolCall, args map[string]any) (string, error) {
	s.mu.Lock()
	pol, g := s.Policy, s.Grants
	s.mu.Unlock()
	if pol.All {
		return "", nil
	}
	kind, title, detail := "", "", ""
	connServer := "" // the connector's own name, for a connector tool
	str := func(k string) string { v, _ := args[k].(string); return v }
	switch {
	case call.Name == "run_command" || call.Name == "run_applescript":
		if pol.Commands == "auto" || g.Run {
			return "", nil
		}
		kind = "run"
		if call.Name == "run_applescript" {
			title, detail = "Run this AppleScript to control an app?", str("script")
		} else {
			title, detail = "Run this command?", str("command")+"\n\n(in "+st.commandDir(s, str("folder"))+")"
		}
	case call.Name == "edit_file" || call.Name == "write_file":
		if pol.Files == "edit" || g.Write {
			return "", nil
		}
		kind = "write"
		if call.Name == "edit_file" {
			title, detail = "Change "+str("path")+"?", "Replace:\n"+trimTo(str("old"), 2000)+"\n\nWith:\n"+trimTo(str("new"), 2000)
		} else {
			title, detail = "Write "+str("path")+"?", trimTo(str("content"), 3000)
		}
	case call.Name == "read_file" || call.Name == "list_files" || call.Name == "search_files" ||
		call.Name == "code_map" || call.Name == "outline_file" || call.Name == "find_definition" || call.Name == "find_references":
		if call.Name == "read_file" || call.Name == "search_files" {
			if p, _ := args["path"].(string); strings.HasPrefix(p, taskOutputPrefix) {
				rel := strings.TrimPrefix(p, taskOutputPrefix)
				if rel != "" && !filepath.IsAbs(rel) && !strings.Contains(rel, "..") && !strings.ContainsAny(rel, `/\`) {
					return "", nil // the task's own saved results
				}
			}
		}
		if pol.Files == "read" || pol.Files == "edit" || g.Read {
			return "", nil
		}
		kind, title, detail = "read", "Look at the project's files?", call.Name+" "+call.Args
	case call.Name == "remember":
		// A note is read by every later task (global ones by all tasks, even those that run
		// commands without asking): a task that read an untrusted page or file must not plant
		// one unseen. Project notes go freely where it may change files; global ones are asked.
		scope, _ := args["scope"].(string)
		if (scope == "project" || scope == "") && s.Project != nil && (pol.Files == "edit" || g.Write) {
			return "", nil
		}
		if scope == "global" && g.Memory {
			return "", nil
		}
		kind, title, detail = "memory", "Remember this for every later task?", str("note")
		if s.Project != nil && scope != "global" {
			kind = "write"
			title = "Remember this for later tasks on this project?"
		}
	case strings.HasPrefix(call.Name, "browser_"):
		// Each kind of access has its own yes: running commands freely does not include the
		// browser, the screen or connectors (found by the self-review on the pool). Reading
		// counts too: the browser is signed in to the person's sites.
		if g.Browser {
			return "", nil
		}
		kind = "browser"
		switch call.Name {
		case "browser_open":
			title, detail = "Open this page in the browser?", str("url")
		case "browser_click":
			title, detail = "Click this on the page?", fmt.Sprint("[", args["ref"], "]")
		case "browser_type":
			title, detail = "Type this into the page?", fmt.Sprint("[", args["ref"], "] ", trimTo(str("text"), 500))
		default:
			title, detail = "Use the browser?", call.Name
		}
	case strings.HasPrefix(call.Name, "screen_"), strings.HasPrefix(call.Name, "mac_"):
		if g.Screen {
			return "", nil
		}
		kind = "screen"
		switch call.Name {
		case "screen_look":
			title = "Look at your screen?"
		case "mac_look":
			title, detail = "Read your Mac window via Skyfall?", str("app")
		case "mac_screenshot":
			title, detail = "Take a window screenshot via Skyfall?", str("app")
		case "screen_click":
			title, detail = "Click on your screen?", fmt.Sprintf("at %v, %v", args["x"], args["y"])
		case "mac_click":
			title, detail = "Click a Mac control via Skyfall?", str("id")
		case "screen_type":
			title, detail = "Type on your screen?", trimTo(str("text"), 500)
		case "mac_type":
			title, detail = "Type into a Mac control via Skyfall?", fmt.Sprintf("[%s] %s", str("id"), trimTo(str("text"), 500))
		case "screen_key", "mac_press":
			title, detail = "Press keys?", str("keys")
		case "mac_open":
			title, detail = "Open on your Mac via Skyfall?", firstNonEmpty(str("app"), str("url"))
		default:
			title = "Scroll on your screen?"
		}
	case strings.HasPrefix(call.Name, "mcp__"):
		s.mu.Lock()
		mt, known := s.mcpByName[call.Name]
		connAllowed := s.Grants.Connectors[mt.Server]
		s.mu.Unlock()
		connServer = mt.Server
		if !known {
			return "That connector tool is not available now.", nil
		}
		if connAllowed {
			return "", nil
		}
		kind, title, detail = "connector", "Use "+strings.Replace(strings.TrimPrefix(call.Name, "mcp__"), "__", ": ", 1)+"?", trimTo(call.Args, 3000)
	default:
		return "", nil // skills and questions to the person need no permission
	}
	ans, err := st.ask(ctx, s, kind, title, detail)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(ans) {
	case "yes", "y", "ok", "allow":
		return "", nil
	case "always":
		s.mu.Lock()
		switch kind {
		case "run":
			s.Grants.Run = true
		case "write":
			s.Grants.Write, s.Grants.Read = true, true
		case "memory":
			s.Grants.Memory = true
		case "read":
			s.Grants.Read = true
		case "browser":
			s.Grants.Browser = true
		case "screen":
			s.Grants.Screen = true
		case "connector":
			if s.Grants.Connectors == nil {
				s.Grants.Connectors = map[string]bool{}
			}
			s.Grants.Connectors[connServer] = true
		}
		s.mu.Unlock()
		return "", nil
	case "no", "n", "deny":
		return "The user said no. Do not try it another way; ask what they would like instead, or carry on without it.", nil
	}
	return "The user did not allow that, and said: " + ans, nil
}

// trimTo keeps about n bytes of s, ending on a whole character.
func trimTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "\n…"
}

// projectGrants are approvals kept for a project across sessions.
func (st *sessionStore) projectGrants(root string) (Grants, bool) {
	st.grantsMu.Lock()
	defer st.grantsMu.Unlock()
	var all map[string]Grants
	_ = readJSONFile(filepath.Join(st.dir, "project-grants.json"), &all)
	g, ok := all[root]
	return g, ok
}

func (st *sessionStore) keepGrants(root string, g *Grants) {
	st.grantsMu.Lock()
	defer st.grantsMu.Unlock()
	var all map[string]Grants
	_ = readJSONFile(filepath.Join(st.dir, "project-grants.json"), &all)
	if all == nil {
		all = map[string]Grants{}
	}
	if g == nil {
		delete(all, root)
	} else {
		all[root] = *g
	}
	_ = writeJSONFile(filepath.Join(st.dir, "project-grants.json"), all)
}

// busy says whether any task is working or waiting for an answer.
func (st *sessionStore) busy() bool {
	st.mu.Lock()
	all := make([]*Session, 0, len(st.sessions))
	for _, s := range st.sessions {
		all = append(all, s)
	}
	st.mu.Unlock()
	for _, s := range all {
		s.mu.Lock()
		// A task waiting for an answer counts only if it carries on by itself after a while
		// (the away answer); one set to wait for ever should not keep the model loaded for
		// ever. The Potluck helper runs on its own small model.
		b := s.Kind != "helper" && (s.Status == "working" || s.Status == "waiting" && s.Policy.awayAfter() > 0)
		s.mu.Unlock()
		if b {
			return true
		}
	}
	return false
}

func (h *Host) sessionStore() *sessionStore {
	h.sessOnce.Do(func() {
		h.sess = newSessionStore(h, h.a.dir)
		h.sess.notify = h.pushQuestion // paired phones hear about every question (apns.go)
		h.sess.notifyEnd = h.pushTaskEnd
	})
	return h.sess
}

func removeFile(dir, name string) error {
	err := os.Remove(filepath.Join(dir, name))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
