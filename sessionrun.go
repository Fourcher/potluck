package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The loop that runs a session: ask the model, run the tools it calls (asking the person when
// the policy says so), feed the results back, and repeat until the model answers without
// calling a tool.

func (st *sessionStore) maxSteps(s *Session) int {
	if s.Kind == "helper" {
		return 16
	}
	if s.Project != nil {
		return 300 // a coding task takes many steps
	}
	return 80
}

func (st *sessionStore) run(ctx context.Context, s *Session) {
	s.setStatus("working", "")
	began := time.Now()
	s.mu.Lock()
	// This run's work: the message that set it going and everything after it, found by time
	// (an index would point past the end once the run summarises its earlier part).
	var since time.Time
	if n := len(s.Messages); n > 0 {
		since = s.Messages[n-1].At
	}
	s.mu.Unlock()
	defer func() {
		st.giveModel(s)
		browsers.release(s.ID)
		s.mu.Lock()
		s.cancel = nil
		status := s.Status
		s.mu.Unlock()
		if ctx.Err() != nil && status != "error" {
			s.setStatus("stopped", "")
		} else if status == "working" {
			s.setStatus("idle", "")
		}
		// In a git repository, the files it changed however it changed them (commands too).
		var gitFiles []string
		s.mu.Lock()
		base, untracked, proj := s.GitBase, s.GitUntracked, s.Project
		s.mu.Unlock()
		if proj != nil {
			st.noteTaskEnd(s)
		}
		if base != "" && proj != nil {
			gitFiles = []string{}
			for _, c := range gitChanges(mustReal(proj.Root), base, untracked) {
				gitFiles = append(gitFiles, c.Path+map[string]string{"created": " (new)", "deleted": " (deleted)"}[c.Kind])
			}
		}
		s.mu.Lock()
		var this []SMsg
		for _, m := range s.Messages {
			if !m.At.Before(since) {
				this = append(this, m)
			}
		}
		s.Report = taskReport(this, time.Since(began), s.Status, s.Error, gitFiles)
		end, waitingMsgs := s.Status, s.Inbox
		if end == "idle" {
			s.Inbox = nil
		}
		s.mu.Unlock()
		st.save(s)
		if end == "idle" && len(waitingMsgs) > 0 {
			// Written just as it finished: carry on with it rather than leave it unread.
			_ = st.send(s, strings.Join(waitingMsgs, "\n\n"))
			return
		}
		// A task that worked a while ended by itself: say so on the phone. Not one the person
		// stopped, and not a short one they were watching.
		s.mu.Lock()
		end, kind := s.Status, s.Kind
		s.mu.Unlock()
		if st.notifyEnd != nil && kind != "helper" && (end == "idle" || end == "error") && time.Since(began) >= taskEndAlertAfter {
			go st.notifyEnd(s)
		}
	}()
	// A new project task: the crew starts exploring it at once, each from its own side, while
	// the main model works; their reports join the conversation as they arrive.
	surveyCtx, endSurvey := context.WithCancel(ctx)
	defer endSurvey()
	found := st.startSurvey(surveyCtx, s)
	surveyLeft := cap(found) // reports still on their way (each crew member sends one)
	cuts := 0                // answers in a row cut off at the length limit
	retries := 0             // model failures in a row (waitForModel)
	shrinks := 0             // retries of one step with its newest results cut to fit
	for steps := 0; ; steps++ {
		if ctx.Err() != nil {
			return
		}
		if steps >= st.maxSteps(s) {
			st.addMsg(s, SMsg{Role: "assistant", Content: fmt.Sprintf("(Stopped after %d steps. Send a message to carry on.)", steps)})
			return
		}
		st.takeInbox(s)
		surveyLeft -= takeFound(st, s, found)
		if err := st.takeModel(ctx, s); err != nil {
			return
		}
		if err := st.compactIfNeeded(ctx, s); err != nil && ctx.Err() == nil {
			s.setStatus("error", err.Error())
			return
		}
		msg, err := st.complete(ctx, s)
		if err != nil && ctx.Err() == nil && contextFull(err) && shrinks < 3 {
			shrinks++
			if _, ctxTok := st.taskModel(s); st.shrinkLatest(s, ctxTok, true) {
				steps--
				continue // the same step again, with the latest results cut to fit
			}
		}
		if err != nil {
			if ctx.Err() == nil && st.waitForModel(ctx, s, err, &retries) {
				steps--
				continue // the same step again, now that the model answers
			}
			if ctx.Err() == nil {
				s.setStatus("error", err.Error())
			}
			return
		}
		retries, shrinks = 0, 0
		st.addMsg(s, msg)
		if msg.cut && len(msg.Calls) == 0 {
			// Cut off at the length limit, not finished. Ask it to carry on (the next step
			// makes room first if the conversation is full); twice in a row, stop and say so.
			if cuts++; cuts >= 2 {
				s.setStatus("error", "The model's answers keep reaching the length limit before they are finished. Send a message to carry on, perhaps asking for shorter steps.")
				return
			}
			st.addMsg(s, SMsg{Role: "user", Content: "(Your last answer was cut off by the length limit. Carry on from where it stopped.)"})
			continue
		}
		cuts = 0
		if len(msg.Calls) == 0 {
			if st.hasInbox(s) {
				continue // the person wrote meanwhile: answer that too
			}
			if surveyLeft > 0 {
				surveyLeft-- // whether it came or the wait ended, stop waiting for this one
				if awaitFound(ctx, st, s, found) {
					continue
				}
			}
			s.mu.Lock()
			review := s.Mode == "review"
			s.mu.Unlock()
			if review {
				st.verifyFindings(ctx, s)
			}
			return
		}
		var pics []string
		// Several delegate calls in one step go out at once: each crew member works on its
		// part in parallel, on its own computer.
		results := make([]*SMsg, len(msg.Calls))
		var wg sync.WaitGroup
		for i, call := range msg.Calls {
			if call.Name == "delegate" {
				wg.Add(1)
				go func(i int, call SToolCall) {
					defer wg.Done()
					r := st.runTool(ctx, s, call)
					results[i] = &r
				}(i, call)
			}
		}
		wg.Wait()
		for i, call := range msg.Calls {
			if ctx.Err() != nil {
				return
			}
			var res SMsg
			if results[i] != nil {
				res = *results[i]
			} else {
				res = st.runTool(ctx, s, call)
			}
			pics = append(pics, res.Images...)
			res.Images = nil
			st.addMsg(s, res)
		}
		if len(pics) > 0 { // a tool result cannot carry a picture: hand it over right after
			st.addMsg(s, SMsg{Role: "user", Content: "(The screenshot you asked for.)", Images: pics})
		}
		s.mu.Lock()
		s.Steps++
		n, helper := s.Steps, s.Kind == "helper"
		s.mu.Unlock()
		if !helper && answerNudge(n) {
			st.addMsg(s, SMsg{Role: "user", Content: fmt.Sprintf(nudgeText, n)})
		}
		st.save(s)
	}
}

func (st *sessionStore) addMsg(s *Session, m SMsg) {
	m.At = time.Now()
	s.mu.Lock()
	s.Messages = append(s.Messages, m)
	s.Updated = time.Now()
	s.mu.Unlock()
	s.emit(SEvent{Type: "message", Msg: &m})
}

// ---------- what the model is told ----------

// taskSystem is the task's instructions, made once and kept with the task. The engine reuses
// what it read last time only up to the first difference, and the instructions come first:
// any change to them (a file count, the crew, whether it is the first step) made it read the
// whole task again on every step, minutes each at home-computer speeds. They are made again
// only when what they say changes: the project or approve-everything.
func (st *sessionStore) taskSystem(s *Session) string {
	s.mu.Lock()
	key := fmt.Sprint(s.Policy.All, "|")
	if s.Project != nil {
		key += s.Project.Root
	}
	if s.System != "" && s.systemKey == key {
		t := s.System
		s.mu.Unlock()
		return t
	}
	s.mu.Unlock()
	t := st.systemPrompt(s)
	s.mu.Lock()
	s.System, s.systemKey = t, key
	s.mu.Unlock()
	return t
}

func (st *sessionStore) systemPrompt(s *Session) string {
	if s.Kind == "verify" {
		return verifyInstructions // the same for every check, so the engine reads it once
	}
	if s.Kind == "explore" {
		return exploreInstructions
	}
	if s.Kind == "helper" {
		osName := map[string]string{"darwin": "Mac", "windows": "Windows PC", "linux": "Linux computer"}[runtime.GOOS]
		return helperSystem + "\n\nThe person is at their " + osName + ", the main computer of their Potluck."
	}
	h := st.host
	data := h.a.dir
	_, ctxTok := st.taskModel(s)
	budget := max(2000, ctxTok) // characters of imported text: about a quarter of the context
	capText := func(t string, n int) string {
		n = min(n, budget/2)
		if len(t) > n {
			return t[:n] + "\n(… shortened)"
		}
		return t
	}
	osName := map[string]string{"darwin": "macOS", "windows": "Windows", "linux": "Linux"}[runtime.GOOS]
	p := []string{fmt.Sprintf("You are a capable assistant running privately on the user's own computers through Potluck, working on the user's %s computer. "+
		"You are working on a task the user may have set going and walked away from: keep going on your own until it is done, and do not stop to ask what you can decide yourself. "+
		"When you truly need the user (a choice only they can make, missing information), use ask_user; they can answer from their phone. "+
		"Work in small steps: do something, look at the result, then decide the next step. When you are done, say plainly what you did and what you found.", osName)}
	s.mu.Lock()
	pol, proj := s.Policy, s.Project
	s.mu.Unlock()
	cx := loadContContext(data)
	if strings.TrimSpace(cx.Profile) != "" {
		p = append(p, "What the user brought over from their earlier AI setup: who they are and how they like to work. Treat it as their standing preferences.\n\n"+capText(cx.Profile, 16000))
	}
	if strings.TrimSpace(cx.Memory) != "" {
		p = append(p, "Things you remember about the user:\n\n"+capText(cx.Memory, 12000))
	}
	if len(cx.Skills) > 0 {
		var b strings.Builder
		for i, k := range cx.Skills {
			if i >= 60 {
				break
			}
			fmt.Fprintf(&b, "- %s: %s\n", k.Name, k.Description)
		}
		p = append(p, "Skills the user has set up. When a request matches one, load it with use_skill and follow it:\n"+b.String())
	}
	if proj != nil {
		pi, err := projectInfo(data, proj.Root)
		if err != nil {
			p = append(p, "The project folder "+proj.Root+" could not be opened: "+err.Error())
		} else {
			p = append(p, fmt.Sprintf("You are working in the user's project %q, the folder %s%s. "+
				"Use list_files, read_file, search_files, edit_file and write_file with paths relative to that folder, and run_command for builds, tests, git and anything else (it starts in the project folder). "+
				"To find your way in the code, code_map shows what each file defines, find_definition shows the code of a function or type, and find_references shows everything that uses it: follow these rather than reading whole files. "+
				"Work like a careful senior engineer: read the files you change, make focused edits with edit_file, build or run the tests to check your work, and fix what fails. "+
				"Your memory is small and reading is slow, so read only what you need (parts of files, not whole ones). For a task of several steps, set your plan with update_plan first and keep it up to date: it survives when older work is summarised.",
				pi.Name, pi.Root, map[bool]string{true: " (a git repository)", false: ""}[pi.Git]))
			if strings.TrimSpace(pi.Instructions) != "" {
				p = append(p, "The project's own instructions ("+pi.InstrFile+"), which you follow:\n\n"+capText(pi.Instructions, 24000))
			}
			if strings.TrimSpace(pi.Memory) != "" {
				p = append(p, "What you remember about this project:\n\n"+capText(pi.Memory, 16000))
			}
		}
	} else {
		p = append(p, "Commands start in "+h.agentDir()+" unless you give a folder.")
	}
	s.mu.Lock()
	scheduled, review := s.Schedule != "", s.Mode == "review"
	s.mu.Unlock()
	if review {
		p = append(p, reviewInstructions)
	}
	if scheduled && !pol.All {
		p = append(p, scheduledNote())
	} else if !pol.All && !(proj != nil && pol.Files == "edit" && pol.Commands == "auto") {
		p = append(p, "At the start of a task, call request_permissions once with everything this task is likely to need (running commands, changing files, which connectors, which apps you will control). "+
			"The user approves it all at once now, so the work is not held up later while they are away. Ask for a little more rather than less.")
	}
	if pol.All {
		p = append(p, "The user has chosen to approve everything for this task: act without asking.")
	}
	var crew []string
	for _, c := range h.crewRoster() {
		crew = append(crew, fmt.Sprintf("- %s: %s on %s", c.Name, strings.TrimSuffix(c.Model.File, ".gguf"), c.NodeName))
	}
	if len(crew) > 0 {
		if proj != nil {
			p = append(p, "Your crew (other models on the user's other computers) can explore the project for you with the delegate tool: each searches and reads the code itself and reports back briefly with file and line evidence, so the reading does not fill your own memory. "+
				"Send them the finding-out (how something works, where it is, what calls it, what a change would touch), several at once on different questions, and keep the deciding and editing yourself. "+
				"Your own memory fills after a few reads, and each time it fills the work so far is cut down to a short summary: whenever a question needs more than a read or two, delegate it rather than reading yourself. "+
				surveyNote(pol)+"\n"+strings.Join(crew, "\n"))
		} else {
			p = append(p, "Your crew (other models on the user's other computers) can work on sub-tasks in parallel with the delegate tool. Split big work (reviewing many files, drafting several parts, checking several options) into self-contained pieces and hand them out at once, then check and combine what comes back:\n"+strings.Join(crew, "\n"))
		}
	}
	return strings.Join(p, "\n\n")
}

type toolSpec struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

func spec(name, desc, params string) toolSpec {
	var t toolSpec
	t.Type = "function"
	t.Function.Name, t.Function.Description, t.Function.Parameters = name, desc, json.RawMessage(params)
	return t
}

func (st *sessionStore) tools(ctx context.Context, s *Session) []toolSpec {
	if s.Kind == "helper" {
		return helperTools()
	}
	if s.Kind == "verify" {
		return verifyToolSpecs()
	}
	if s.Kind == "explore" {
		return exploreToolSpecs()
	}
	s.mu.Lock()
	proj, pol, review := s.Project, s.Policy, s.Mode == "review"
	s.mu.Unlock()
	shell := map[string]string{"windows": "PowerShell", "darwin": "the zsh shell"}[runtime.GOOS]
	if shell == "" {
		shell = "the shell"
	}
	t := []toolSpec{
		spec("run_command", "Run a command in "+shell+" on the user's computer and get what it printed and its exit code. It cannot answer questions a command asks, so use options that do not ask.",
			`{"type":"object","properties":{"command":{"type":"string"},"folder":{"type":"string","description":"Folder to run it in"},"timeout_seconds":{"type":"integer","description":"Default 120, at most 900"}},"required":["command"]}`),
		spec("ask_user", "Ask the user something only they can decide. They may be away; they can answer from their phone. Offer a clear yes/no question where you can.",
			`{"type":"object","properties":{"question":{"type":"string"}},"required":["question"]}`),
		spec("request_permissions", "Ask the user once, up front, to approve what this task will need, so it is not held up later.",
			`{"type":"object","properties":{"reason":{"type":"string","description":"One or two sentences: what you are about to do"},"commands":{"type":"boolean","description":"Run commands without asking"},"file_changes":{"type":"boolean","description":"Change and create files without asking"},"browser":{"type":"boolean","description":"Use the web browser without asking"},"screen":{"type":"boolean","description":"Look at the screen and use the mouse and keyboard without asking"},"connectors":{"type":"array","items":{"type":"string"},"description":"Connectors to use without asking"},"apps":{"type":"array","items":{"type":"string"},"description":"Apps you will control (macOS asks once per app; this asks now)"}},"required":["reason"]}`),
	}
	// A project task gets no permissions tool when everything it can use is already
	// allowed, and no Mac scripting or web browser unless its task asks for the web: on a
	// home computer every tool's description is read with every request (21 tools were 7,200
	// characters, about a fifth of a 16,384-token memory with the instructions).
	if proj != nil && (pol.All || pol.Files == "edit" && pol.Commands == "auto") {
		t = slices.DeleteFunc(t, func(x toolSpec) bool { return x.Function.Name == "request_permissions" })
	}
	webTask := proj == nil || st.mentionsWeb(s)
	if runtime.GOOS == "darwin" && proj == nil {
		t = append(t, spec("run_applescript", "Run an AppleScript to control apps on the user's Mac (Finder, Safari, Mail, Notes, System Events for clicks and keystrokes).",
			`{"type":"object","properties":{"script":{"type":"string"},"timeout_seconds":{"type":"integer"}},"required":["script"]}`))
	}
	if proj != nil {
		t = append(t,
			spec("list_files", "List the project's files (dependency and build folders left out).", `{"type":"object","properties":{"path":{"type":"string"},"pattern":{"type":"string","description":"e.g. *.go or src/**/*.ts"}}}`),
			spec("read_file", "Read a file from the project, with line numbers.", `{"type":"object","properties":{"path":{"type":"string"},"start_line":{"type":"integer"},"max_lines":{"type":"integer"}},"required":["path"]}`),
			spec("search_files", "Find lines in the project's files containing some text, or matching /a regular expression/.", `{"type":"object","properties":{"query":{"type":"string"},"pattern":{"type":"string"}},"required":["query"]}`),
			spec("code_map", "A short map of the project's code: each file and the functions and types it defines. Read it once, early, to find your way; give a folder to see just that part.", `{"type":"object","properties":{"path":{"type":"string","description":"A folder, to map only that part"}}}`),
			spec("outline_file", "List what a file defines (functions, methods, types), with the line range of each, so you can read just the part you need.", `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
			spec("find_definition", "Show where a function, method, type or variable is defined, with its code. Use Type.method for a method.", `{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`),
			spec("find_references", "List every place in the project's code that uses a name, each with the function it is in: who calls a function, who uses a type or field.", `{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`),
			spec("edit_file", "Replace exact text in a file. old must match the file exactly (copied from read_file, without the line numbers) and be unique unless all is true.", `{"type":"object","properties":{"path":{"type":"string"},"old":{"type":"string"},"new":{"type":"string"},"all":{"type":"boolean"}},"required":["path","old","new"]}`),
			spec("write_file", "Create a file in the project, or replace its whole content.", `{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"]}`))
	}
	if webTask && findBrowser() != "" {
		t = append(t,
			spec("browser_open", "Open a web page in Potluck's browser window and get it back as text, with every link, button and field numbered.", `{"type":"object","properties":{"url":{"type":"string"}},"required":["url"]}`),
			spec("browser_read", "Read the page that is open now (after it changed), with the numbers of what you can use.", `{"type":"object","properties":{}}`),
			spec("browser_click", "Click a link, button or box on the page, by its number from the page text.", `{"type":"object","properties":{"ref":{"type":"integer"}},"required":["ref"]}`),
			spec("browser_type", "Type into a field on the page, by its number; submit presses Enter afterwards.", `{"type":"object","properties":{"ref":{"type":"integer"},"text":{"type":"string"},"submit":{"type":"boolean"}},"required":["ref","text"]}`),
			spec("browser_back", "Go back to the previous page.", `{"type":"object","properties":{}}`),
			spec("browser_screenshot", "Save a picture of the page (for the user to look at).", `{"type":"object","properties":{}}`))
	}
	st.host.mu.Lock()
	sees := st.host.vision
	st.host.mu.Unlock()
	if sees {
		t = append(t,
			spec("screen_look", "Take a screenshot of the user's screen and look at it. Its points are the points to click.", `{"type":"object","properties":{}}`),
			spec("screen_click", "Click at a point on the screen (from the latest screenshot).", `{"type":"object","properties":{"x":{"type":"integer"},"y":{"type":"integer"},"button":{"type":"string","enum":["left","right"]},"clicks":{"type":"integer","description":"2 for a double click"}},"required":["x","y"]}`),
			spec("screen_type", "Type text into whatever has the keyboard focus.", `{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`),
			spec("screen_key", "Press keys, e.g. enter, tab, escape, cmd+s, ctrl+shift+t.", `{"type":"object","properties":{"keys":{"type":"string"}},"required":["keys"]}`),
			spec("screen_scroll", "Scroll at a point: positive amount scrolls down, negative up.", `{"type":"object","properties":{"x":{"type":"integer"},"y":{"type":"integer"},"amount":{"type":"integer"}},"required":["x","y"]}`))
	}
	if crew := st.host.crewRoster(); len(crew) > 0 {
		t = append(t, spec("delegate", delegateHelp(proj != nil),
			`{"type":"object","properties":{"member":{"type":"string","description":"The crew member's name"},"task":{"type":"string","description":"The complete sub-task, with all the material it needs"}},"required":["member","task"]}`))
	}
	if review {
		kept := t[:0]
		for _, x := range t {
			if reviewTools[x.Function.Name] {
				kept = append(kept, x)
			}
		}
		return append(kept, reportFindingSpec())
	}
	t = append(t, spec("update_plan", "Set or update your plan: the whole list of steps, each done or not. It survives summaries.",
		`{"type":"object","properties":{"steps":{"type":"array","items":{"type":"object","properties":{"step":{"type":"string"},"done":{"type":"boolean"}},"required":["step"]}}},"required":["steps"]}`))
	t = append(t, spec("remember", "Save one short note for later tasks (how this project builds, a lesson, a stated preference). Only what will matter again.",
		`{"type":"object","properties":{"note":{"type":"string"},"scope":{"type":"string","enum":["project","global"],"description":"project (default in a project) or global"}},"required":["note"]}`))
	if cx := loadContContext(st.host.a.dir); len(cx.Skills) > 0 {
		t = append(t, spec("use_skill", "Load one of the user's skills (listed in your instructions) and get its full instructions.", `{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`))
	}
	var servers []string
	for name, on := range pol.Connectors {
		if on {
			servers = append(servers, name)
		}
	}
	if len(servers) > 0 {
		root := ""
		if proj != nil {
			root = proj.Root
		}
		byName := map[string]MCPTool{}
		for _, mt := range mcpTools(ctx, st.host.a.dir, root, servers) {
			params := mt.InputSchema
			if len(params) == 0 || !bytes.Contains(params, []byte(`"object"`)) {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			name := mcpToolName(mt)
			for i := 2; byName[name].Name != ""; i++ { // two tools cut to the same name
				suf := "_" + strconv.Itoa(i)
				name = mcpToolName(mt)[:min(len(mcpToolName(mt)), 64-len(suf))] + suf
			}
			byName[name] = mt
			t = append(t, spec(name, trimTo("["+mt.Server+"] "+mt.Description, 1000), string(params)))
		}
		s.mu.Lock()
		s.mcpByName = byName
		s.mu.Unlock()
	}
	return t
}

func mcpToolName(t MCPTool) string {
	n := []byte("mcp__" + t.Server + "__" + t.Name)
	for i, c := range n {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			n[i] = '_'
		}
	}
	if len(n) > 64 {
		n = n[:64]
	}
	return string(n)
}

// mcpTools lists the tools of the given connectors (starting them if needed).
func mcpTools(ctx context.Context, data, root string, servers []string) []MCPTool {
	mcps.mu.Lock()
	if mcps.data == "" {
		mcps.data = data
		go mcps.idleLoop()
	}
	mcps.mu.Unlock()
	want := map[string]bool{}
	for _, n := range servers {
		want[n] = true
	}
	var out []MCPTool
	for _, c := range mcps.connectors(root) {
		if !want[c.Name] {
			continue
		}
		c2, cancel := context.WithTimeout(ctx, 60*time.Second)
		t, err := mcps.client(c).listTools(c2)
		cancel()
		key := root + "\x00" + c.Name
		lastTools.mu.Lock()
		if err == nil {
			lastTools.m[key] = t
		} else if old, ok := lastTools.m[key]; ok {
			// A connector that fails once (restarting, slow to answer) keeps its tools in the
			// list: dropping them would change the start of the task's prompt, and the model
			// would read the whole task again. Calling a tool then says what went wrong.
			t = old
		}
		lastTools.mu.Unlock()
		out = append(out, t...)
	}
	return out
}

// readLimit is the most lines one read returns, from the model's memory: about 160 at
// 16,384 tokens (some 2,000 tokens of Go). Reads of 260 and 400 lines filled a 16,384-token
// task twice in its first five steps on Monolith (2026-11-28), and each summary and re-read
// took about 20 minutes. A longer part is read on in further reads.
func readLimit(ctxTok int) int {
	return min(max(ctxTok/100, 60), 400)
}

// commandLimit is the most characters of a command's output a step gets back: about a sixth
// of the model's memory (2,700 tokens at 16,384). A long test run or grep filled a small
// model's memory in one step and forced a summary (Monolith, 2026-11-28).
func commandLimit(ctxTok int) int {
	return max(4000, ctxTok/2)
}

// clipOutput keeps the start and the end of a long output (errors and test results are
// usually at the end) and says how much was left out.
func clipOutput(out string, limit int) string {
	if len(out) <= limit {
		return out
	}
	head, tail := limit*2/3, limit/3
	for head > 0 && !utf8.RuneStart(out[head]) {
		head--
	}
	start := len(out) - tail
	for start < len(out) && !utf8.RuneStart(out[start]) {
		start++
	}
	cut := strings.Count(out[head:start], "\n")
	return out[:head] + fmt.Sprintf("\n\n[… %d lines left out to fit the model's memory: narrow the command (grep, head, tail, -run) to see them …]\n\n", cut) + out[start:]
}

// readStart: a task asking for a whole long file gets its start and an outline of the rest,
// so it reads on where it needs to. A local model reads about 15 tokens a second: a whole
// 2,000-line file is ten minutes or more, and it fills the conversation's memory.
func readStart(root, path string, show int) (string, bool) {
	p, err := inRoot(root, path)
	if err != nil {
		return "", false
	}
	b, err := os.ReadFile(p)
	if err != nil || !isText(b) || strings.Count(string(b), "\n") <= show {
		return "", false
	}
	lines := strings.Count(string(b), "\n") + 1
	head, err := projectFS(FSReq{Op: "read", Root: root, Path: path, Start: 1, Max: show})
	if err != nil {
		return "", false
	}
	outline, _ := codeOutline(root, path)
	// A long file's outline is long too: at most about as many lines as the read itself.
	if lim := show * 90; len(outline) > lim {
		outline = trimTo(outline, lim) + " (outline cut to fit; outline_file shows all of it)\n"
	}
	// The outline first: if the result has to be cut to fit, the map of the file survives.
	return fmt.Sprintf("%s has %d lines: its outline, then the first %d. Read on with start_line and max_lines; find_definition shows one function.\n\n%s\n%s", path, lines, show, outline, head), true
}

// shrinkLatest cuts the newest tool results so the conversation fits the model's memory
// again: several large results in one step can overflow it before the task is long enough to
// summarise. refused: the engine already said it is too long (Potluck's estimate of 3
// characters a token can be off), so each result is at least halved. It reports whether
// anything was cut.
func (st *sessionStore) shrinkLatest(s *Session, ctxTok int, refused bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	first := len(s.Messages)
	for first > 0 && s.Messages[first-1].Role == "tool" {
		first--
	}
	if first == len(s.Messages) {
		return false
	}
	// What is left for them: the memory's three quarters, less what the model read last
	// time, at about 3 characters a token; at least 1,500 characters each.
	room := (ctxTok*3/4 - s.lastPrompt) * 3
	n := len(s.Messages) - first
	each := max(1500, room/n)
	cut := false
	for i := first; i < len(s.Messages); i++ {
		lim := each
		if refused {
			lim = min(each, max(1500, len(s.Messages[i].Content)/2))
		}
		// A result already cut to the floor stays as it is: cutting it again would report a
		// cut every time and the step would be retried for ever.
		if c := s.Messages[i].Content; len(c) > lim && !(lim <= 1500 && strings.Contains(c, cutNote)) {
			s.Messages[i].Content = trimTo(c, lim) + "\n\n" + cutNote
			cut = true
		}
	}
	return cut
}

const cutNote = "[Cut to fit the model's memory: read a smaller part (start_line and max_lines), or use find_definition.]"

// lastTools holds each connector's last good tool list (mcpTools).
var lastTools = struct {
	mu sync.Mutex
	m  map[string][]MCPTool
}{m: map[string][]MCPTool{}}

// ---------- asking the model ----------

func (st *sessionStore) apiMessages(s *Session) []map[string]any {
	out := []map[string]any{{"role": "system", "content": st.taskSystem(s)}}
	s.mu.Lock()
	defer s.mu.Unlock()
	lastPic := -1 // only the newest picture is sent: each one costs many tokens
	for i, m := range s.Messages {
		if len(m.Images) > 0 {
			lastPic = i
		}
	}
	// Every call the model made gets a result, in its place: a task stopped partway through
	// a step, or Potluck restarting while a question was open, leaves calls without one, and
	// a call with no result is refused by some engines and confuses the model.
	var pending []string
	answered := map[string]bool{}
	closeStep := func() {
		for _, id := range pending {
			if !answered[id] {
				out = append(out, map[string]any{"role": "tool", "tool_call_id": id, "content": "Stopped before it ran."})
			}
		}
		pending = nil
	}
	for i, m := range s.Messages {
		if m.Role != "tool" {
			closeStep()
		}
		switch m.Role {
		case "user":
			if len(m.Images) > 0 {
				if i != lastPic {
					out = append(out, map[string]any{"role": "user", "content": m.Content + " (an earlier screenshot was here)"})
					continue
				}
				parts := []map[string]any{{"type": "text", "text": m.Content}}
				for _, p := range m.Images {
					if uri, err := imageDataURI(p); err == nil {
						parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": uri}})
					}
				}
				out = append(out, map[string]any{"role": "user", "content": parts})
				continue
			}
			out = append(out, map[string]any{"role": "user", "content": m.Content})
		case "assistant":
			a := map[string]any{"role": "assistant", "content": m.Content}
			// Earlier thinking is not sent back. Measured on Inkling 2 Q6_K (2026-11-25): with
			// it, a follow-up read 11 new tokens; without it, 19 (only the last answer is read
			// again), while every kept thought would fill the task's memory for good.
			if len(m.Calls) > 0 {
				var calls []map[string]any
				for _, c := range m.Calls {
					calls = append(calls, map[string]any{"id": c.ID, "type": "function", "function": map[string]string{"name": c.Name, "arguments": c.Args}})
					pending = append(pending, c.ID)
				}
				a["tool_calls"] = calls
			}
			if m.Content == "" && len(m.Calls) == 0 {
				continue
			}
			out = append(out, a)
		case "tool":
			answered[m.CallID] = true
			out = append(out, map[string]any{"role": "tool", "tool_call_id": m.CallID, "content": m.Content})
		}
	}
	closeStep()
	return out
}

var sessionHTTP = &http.Client{Timeout: 0} // a long answer from a slow model can take an hour

// complete asks the model for its next message, streaming it to the session's watchers.
func (st *sessionStore) complete(ctx context.Context, s *Session) (SMsg, error) {
	s.mu.Lock()
	thinking := s.Policy.Thinking
	s.mu.Unlock()
	model, _ := st.taskModel(s)
	if s.Kind == "helper" {
		thinking = false // the helper's own small model, answering at once
		// Its model may still be downloading the first time: wait for it rather than fail.
		st.host.EnsureHelper()
		for st.host.HelperStatus().Phase != "ready" {
			if p := st.host.HelperStatus(); p.Phase == "error" {
				return SMsg{}, errors.New("the Potluck helper could not start: " + p.Note)
			}
			select {
			case <-ctx.Done():
				return SMsg{}, ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
	}
	body := map[string]any{
		"model": model, "stream": true, "messages": st.apiMessages(s), "tools": st.tools(ctx, s),
		"stream_options": map[string]bool{"include_usage": true},
		"thinking":       thinkingFor(s, thinking), // Potluck's one switch (thinking.go)
	}
	if lvl := thinkingFor(s, thinking); lvl != "off" && s.Kind != "helper" {
		_, ctxTok := st.taskModel(s)
		s.mu.Lock()
		used := s.nextPrompt()
		s.mu.Unlock()
		body["reasoning_budget_tokens"] = stepThinkBudget(ctxTok, used, lvl)
	}
	b, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://127.0.0.1:"+strconv.Itoa(portChat)+"/v1/chat/completions", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	res, err := sessionHTTP.Do(req)
	if err != nil {
		return SMsg{}, fmt.Errorf("could not reach the model: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.NewDecoder(res.Body).Decode(&e)
		if e.Error.Message == "" {
			e.Error.Message = res.Status
		}
		return SMsg{}, errors.New(strings.TrimPrefix(e.Error.Message, "Potluck: "))
	}
	msg := SMsg{Role: "assistant"}
	calls := map[int]*SToolCall{}
	var order []int
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	ended := false // the engine said the answer is complete ([DONE] or a finish reason)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			ended = true
			continue
		}
		var ch struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					Reasoning string `json:"reasoning_content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				Finish *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				Prompt int `json:"prompt_tokens"`
			} `json:"usage"`
			Timings *struct {
				CacheN    int     `json:"cache_n"`
				PromptN   int     `json:"prompt_n"`
				PromptMs  float64 `json:"prompt_ms"`
				PredictN  int     `json:"predicted_n"`
				PredictMs float64 `json:"predicted_ms"`
				DraftN    int     `json:"draft_n"`
				DraftOK   int     `json:"draft_n_accepted"`
			} `json:"timings"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(data), &ch) != nil {
			continue
		}
		// The engine can fail partway (out of memory, context full, a crash on a helper):
		// it says so in the stream, and the task must stop with that, not carry on with half
		// an answer as if it were whole.
		if ch.Error != nil {
			return SMsg{}, errors.New("the model stopped partway: " + strings.TrimPrefix(ch.Error.Message, "Potluck: "))
		}
		if len(ch.Choices) > 0 && ch.Choices[0].Finish != nil && *ch.Choices[0].Finish != "" {
			ended = true
			msg.cut = *ch.Choices[0].Finish == "length"
		}
		if t := ch.Timings; t != nil {
			msg.Stats = &StepStats{Read: t.PromptN, Cached: t.CacheN, Wrote: t.PredictN, ReadMs: t.PromptMs, WriteMs: t.PredictMs, Guessed: t.DraftN, Kept: t.DraftOK}
		}
		if ch.Usage != nil {
			s.mu.Lock()
			s.lastPrompt, s.lastPromptN = ch.Usage.Prompt, len(s.Messages)
			s.mu.Unlock()
		}
		if len(ch.Choices) == 0 {
			continue
		}
		d := ch.Choices[0].Delta
		if d.Content != "" || d.Reasoning != "" {
			msg.Content += d.Content
			msg.Reasoning += d.Reasoning
			s.emit(SEvent{Type: "delta", Text: d.Content, Reasoning: d.Reasoning})
		}
		for _, tc := range d.ToolCalls {
			c := calls[tc.Index]
			if c == nil {
				c = &SToolCall{}
				calls[tc.Index] = c
				order = append(order, tc.Index)
			}
			if tc.ID != "" {
				c.ID = tc.ID
			}
			c.Name += tc.Function.Name
			c.Args += tc.Function.Arguments
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return SMsg{}, fmt.Errorf("the answer broke off: %w", err)
	}
	if !ended && ctx.Err() == nil {
		return SMsg{}, errors.New("the answer broke off before the model finished (the connection to the model closed)")
	}
	for _, i := range order {
		c := calls[i]
		if c.ID == "" {
			c.ID = "call_" + randomHex(4)
		}
		msg.Calls = append(msg.Calls, *c)
	}
	args := 0
	for _, c := range msg.Calls {
		args += len(c.Args)
	}
	// What a step wrote, by part: a step that fills the memory shows here whether it thought,
	// answered or wrote a long tool call (the session itself may be deleted afterwards).
	log.Printf("task %s step: thinking %d chars, answer %d chars, %d tool calls with %d chars of arguments, budget %v",
		s.ID, len(msg.Reasoning), len(msg.Content), len(msg.Calls), args, body["reasoning_budget_tokens"])
	return msg, ctx.Err()
}

// contextFull says whether the engine refused a request for being longer than its memory.
func contextFull(err error) bool {
	e := strings.ToLower(err.Error())
	return strings.Contains(e, "exceeds the available context") || strings.Contains(e, "context size") || strings.Contains(e, "context length")
}

// thinkingFor is how hard the model thinks at each step. A review and its checks think at
// medium: high allows 8,192 tokens of thinking a step, half an hour at home-computer speeds,
// and medium is what the review yardstick was measured at.
func thinkingFor(s *Session, on bool) string {
	if !on {
		return "off"
	}
	s.mu.Lock()
	r := s.Mode == "review" || s.Kind == "verify"
	ex := s.Kind == "explore"
	s.mu.Unlock()
	if ex {
		return "low" // a helper finds and reports; the main model does the deciding
	}
	if r {
		return "medium"
	}
	return "high"
}

// taskModel is the model a task talks to and the size of its conversation memory.
func (st *sessionStore) taskModel(s *Session) (string, int) {
	if s.Kind == "helper" {
		return "potluck-helper", helperCtx
	}
	if s.Kind == "explore" {
		return "crew:" + s.crew, max(s.crewCtx, 4096)
	}
	st.host.mu.Lock()
	c := st.host.lastCtx
	st.host.mu.Unlock()
	if c <= 0 {
		c = 8192
	}
	return "potluck", c
}

// nextPrompt estimates what the model will read next: what it read last time plus what was
// added since (a tool can return a whole file at once), at about 3 characters a token.
// The caller holds s.mu.
func (s *Session) nextPrompt() int {
	used, n := s.lastPrompt, len(s.Messages)
	for _, m := range s.Messages[min(s.lastPromptN, n):] {
		used += (len(m.Content) + len(m.Reasoning)) / 3
		for _, c := range m.Calls {
			used += len(c.Args) / 3
		}
	}
	return used
}

// stepThinkBudget is how many tokens a task step may think. The engine's own backstop is
// 8,192 (thinking.go), but a step must leave room for its answer and for the next step:
// seen on Monolith (2026-11-27), a review step at 10,741 tokens thought 5,205 more (21
// minutes at 4 a second), filling the 16,384-token memory, so every step forced a summary
// and an 8-minute re-read, and four hours ended with no findings. So a step gets half of
// what is left after 1,536 tokens for its answer, and at most 2,048 at medium (a review)
// or 4,096 at high. The engine ends the thinking at the budget and lets the model answer
// (llama.cpp b12728 common/reasoning-budget.cpp; per request: server-common.cpp:1674).
func stepThinkBudget(ctxTok, used int, level string) int {
	limit := map[string]int{"minimal": 512, "low": 1024, "medium": 2048}[level]
	if limit == 0 {
		limit = 4096
	}
	return max(256, min(limit, (ctxTok-used-1536)/2))
}

// compactIfNeeded summarises the older part of a long session so it fits the context again.
func (st *sessionStore) compactIfNeeded(ctx context.Context, s *Session) error {
	model, ctxTok := st.taskModel(s)
	s.mu.Lock()
	used, n := s.nextPrompt(), len(s.Messages)
	s.mu.Unlock()
	// Summarise early enough that the summary can still be asked within the conversation
	// (summarise needs about 4,000 tokens of room for it): at 16,384 tokens, from 10,240.
	if used < max(ctxTok/2, min(ctxTok*3/4, ctxTok-6144)) {
		return nil
	}
	if n < 8 {
		st.shrinkLatest(s, ctxTok, false) // too young to summarise: make the newest results fit
		return nil
	}
	s.emit(SEvent{Type: "status", Status: "working", Error: "Summarising the earlier part of this task to make room"})
	s.mu.Lock()
	cut := compactCut(s.Messages[:n])
	old := append([]SMsg(nil), s.Messages[:cut]...)
	s.mu.Unlock()
	if cut < 2 {
		return nil // the latest step is all there is: nothing older to summarise
	}
	text, err := st.summarise(ctx, s, model, old, ctxTok, used)
	if err != nil {
		return err
	}
	s.mu.Lock()
	rest := s.Messages[cut:] // with anything added while the summary was written
	s.Messages = append([]SMsg{{Role: "user", Content: summaryHead + text + planText(s.Plan), At: time.Now()}}, rest...)
	s.lastPrompt, s.lastPromptN = 0, 0
	fitKept(s.Messages[1:], ctxTok)
	s.mu.Unlock()
	return nil
}

// fitKept cuts the tool results kept after a summary to about a quarter of the model's
// memory between them (3 characters a token, at least 1,500 characters each). Kept whole,
// a review's last few file reads filled the memory again at the very next step: seen on
// Monolith, a 16,384-token task summarised every step for four hours (each round re-reading
// 13,000 tokens at 10 a second) and never moved on.
func fitKept(ms []SMsg, ctxTok int) {
	budget := ctxTok / 4 * 3
	var tools []int
	for i, m := range ms {
		if m.Role == "tool" {
			tools = append(tools, i)
		} else {
			budget -= len(m.Content) + len(m.Reasoning)
		}
	}
	if len(tools) == 0 {
		return
	}
	each := max(1500, budget/len(tools))
	for _, i := range tools {
		if c := ms[i].Content; len(c) > each {
			ms[i].Content = trimTo(c, each) + "\n\n[Cut to fit the model's memory after a summary: read a smaller part again if you need it (start_line and max_lines), or use find_definition.]"
		}
	}
}

// summaryHead opens the summary that replaces the log. Seen 2026-11-28: after a summary the
// model re-read the files it covered "to verify the summary's claims", the same reads again at
// 13 tokens a second, and a 3-hour research task never reached its answer.
const summaryHead = "Summary of the work so far (it replaces the earlier log). It is accurate: do not read " +
	"again the files or run again the searches it covers. If it already answers the task, write the final answer now.\n\n"

// answerNudge says when a long task is reminded to finish: at step 20 and every 15 after.
// Without it a task that had what it needed kept reading until it was stopped, with no answer.
func answerNudge(step int) bool { return step >= 20 && (step-20)%15 == 0 }

const nudgeText = "(That was step %d. If the task is done, or what you have found answers it, finish now " +
	"with your answer. Otherwise do only what is still missing, the most important part first.)"

const summaryAsk = "Before carrying on: summarise the work so far for the assistant that continues it, " +
	"because the earlier part of this conversation is about to be replaced by your summary. In at most 400 words, " +
	"starting with the answer so far (what you would tell the person if you had to stop now): " +
	"the task, what you found (facts with file names, function names and line numbers, not the code line by line), files changed, " +
	"decisions, and what is left. No preamble and no repetition. Do not call any tool; answer with the summary only."

// summaryThink and summaryWords bound a summary. Writing is the slow part (4.5 tokens a
// second on Monolith): seen 2026-11-28, a 3-hour task summarised six times, each summary
// thinking up to 4,096 tokens and writing up to 4,951 in all (8 to 18 minutes each), so two
// thirds of the task went on summaries and the re-reads after them. A summary needs facts,
// not deep thought: it thinks at most 256 tokens and writes at most about 400 words.
const (
	summaryThink  = 256
	summaryTokens = 900
)

// summarise writes the summary that replaces the older part of a task. It is asked as one
// more turn of the task's own conversation, with the same instructions, tools and thinking
// setting, so the engine reuses everything it already holds and reads only the request: at
// about 11 tokens a second, re-reading a 20,000-token log as a separate conversation took
// half an hour. If that fails (the conversation no longer fits, say), the log is summarised
// on its own as before.
func (st *sessionStore) summarise(ctx context.Context, s *Session, model string, old []SMsg, ctxTok, used int) (string, error) {
	s.mu.Lock()
	thinking := s.Policy.Thinking && s.Kind != "helper" // as complete sends it
	s.mu.Unlock()
	// The turn has to fit with room for the thinking and the summary itself: when the newest
	// results already filled the memory it can only be refused (seen every time on a review),
	// so go straight to summarising the log on its own.
	if used+4096 > ctxTok {
		return st.summariseLog(ctx, model, old, ctxTok)
	}
	msgs := st.apiMessages(s)
	msgs = append(msgs, map[string]any{"role": "user", "content": summaryAsk})
	body := map[string]any{"model": model, "messages": msgs, "tools": st.tools(ctx, s),
		"thinking": thinkingFor(s, thinking)}
	body["max_tokens"] = summaryTokens
	if lvl := thinkingFor(s, thinking); lvl != "off" {
		body["reasoning_budget_tokens"] = min(summaryThink, stepThinkBudget(ctxTok, used+200, lvl))
		body["max_tokens"] = summaryTokens + summaryThink
	}
	text, err := st.askOnce(ctx, body)
	var cut errCutOff
	if errors.As(err, &cut) && strings.TrimSpace(cut.text) != "" {
		return cut.text + "\n(The summary was cut off here.)", nil
	}
	if err == nil && strings.TrimSpace(text) != "" {
		return text, nil
	} else if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return st.summariseLog(ctx, model, old, ctxTok)
}

// summariseLog summarises the older part of a task as a conversation of its own.
func (st *sessionStore) summariseLog(ctx context.Context, model string, old []SMsg, ctxTok int) (string, error) {
	body := map[string]any{"model": model, "messages": []map[string]string{
		{"role": "system", "content": "Summarise this work log for the assistant that continues it, in at most 400 words: the task, what was found (facts with file names, function names and line numbers), files changed, decisions, and what is left. No preamble; it replaces the log."},
		{"role": "user", "content": compactLog(old, ctxTok*3/2)},
	}, "thinking": "off", "max_tokens": summaryMaxTokens}
	text, err := st.askOnce(ctx, body)
	var cut errCutOff
	if errors.As(err, &cut) && strings.TrimSpace(cut.text) != "" {
		// Cut off at its limit: what it wrote is still the best account of the work there is
		// (failing here ended a task on Monolith, 2026-11-28, 80 minutes in).
		return cut.text + "\n(The summary was cut off here.)", nil
	}
	if err != nil {
		return "", fmt.Errorf("could not summarise the task to make room: %v", err)
	}
	return text, nil
}

// summaryMaxTokens bounds a summary written on its own (about 400 words, as summaryTokens).
const summaryMaxTokens = summaryTokens

// errCutOff is an answer the engine ended at its length limit, with what it wrote so far.
type errCutOff struct{ text string }

func (errCutOff) Error() string { return "the answer was cut off at the length limit" }

// askOnce sends one request to the model and returns its answer's text.
func (st *sessionStore) askOnce(ctx context.Context, body map[string]any) (string, error) {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://127.0.0.1:"+strconv.Itoa(portChat)+"/v1/chat/completions", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	res, err := sessionHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			Finish string `json:"finish_reason"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return "", err
	}
	if len(out.Choices) > 0 && out.Choices[0].Finish == "length" {
		return "", errCutOff{out.Choices[0].Message.Content}
	}
	if out.Error != nil {
		return "", errors.New(out.Error.Message)
	}
	if res.StatusCode != 200 || len(out.Choices) == 0 {
		return "", errors.New(res.Status)
	}
	return out.Choices[0].Message.Content, nil
}

// ---------- running tools ----------

func (st *sessionStore) runTool(ctx context.Context, s *Session, call SToolCall) SMsg {
	res := SMsg{Role: "tool", CallID: call.ID, Name: call.Name}
	var args map[string]any
	if call.Args != "" && json.Unmarshal([]byte(call.Args), &args) != nil {
		res.State, res.Content = "error", "The tool request was not valid JSON."
		return res
	}
	if args == nil {
		args = map[string]any{}
	}
	str := func(k string) string { v, _ := args[k].(string); return v }
	num := func(k string) int { v, _ := args[k].(float64); return int(v) }
	if call.Name == "report_finding" {
		s.mu.Lock()
		review := s.Mode == "review"
		s.mu.Unlock()
		if review {
			out, err := st.reportFinding(s, args)
			if err != nil {
				res.State, res.Content = "error", err.Error()
			} else {
				res.State, res.Content = "ok", out
			}
			return res
		}
	}
	s.mu.Lock()
	inReview := s.Mode == "review"
	s.mu.Unlock()
	if inReview && !reviewTools[call.Name] {
		res.State, res.Content = "denied", "A review only reads the code; it does not run commands or change anything."
		return res
	}
	if (s.Kind == "verify" || s.Kind == "explore") && call.Name != "read_file" && call.Name != "list_files" && call.Name != "code_map" && call.Name != "search_files" && call.Name != "outline_file" &&
		call.Name != "find_definition" && call.Name != "find_references" {
		res.State, res.Content = "denied", "Only reading the code is possible here."
		return res
	}
	no, err := st.allowed(ctx, s, call, args)
	if err != nil {
		res.State, res.Content = "denied", "Stopped."
		return res
	}
	if no != "" {
		res.State, res.Content = "denied", no
		return res
	}
	s.mu.Lock()
	proj := s.Project
	s.mu.Unlock()
	root := ""
	if proj != nil {
		root = proj.Root
	}
	out, err := func() (string, error) {
		if s.Kind == "helper" && call.Name != "ask_user" {
			return st.runHelperTool(ctx, s, call.Name, args)
		}
		switch call.Name {
		case "run_command", "run_applescript":
			kind, cmd := "shell", str("command")
			if call.Name == "run_applescript" {
				kind, cmd = "applescript", str("script")
			}
			r, err := runCommand(ctx, RunReq{Kind: kind, Command: cmd, Dir: st.commandDir(s, str("folder")), Timeout: num("timeout_seconds")}, st.host.agentDir())
			if err != nil {
				return "", err
			}
			t := fmt.Sprintf("Exit code %d, %.1f s, in %s", r.Exit, r.Seconds, r.Dir)
			if r.TimedOut {
				t += " (stopped: it ran past its time limit)"
			}
			_, ctxTok := st.taskModel(s)
			return t + "\n" + clipOutput(r.Output, commandLimit(ctxTok)), nil
		case "list_files", "read_file", "search_files", "edit_file", "write_file":
			op := strings.TrimSuffix(strings.TrimSuffix(call.Name, "_files"), "_file")
			if out, ok, err := st.readTaskOutput(s, op, args); ok {
				return out, err // the task's own saved results, with or without a project
			}
			if root == "" {
				return "", errors.New("this task has no project folder")
			}
			if op == "edit" || op == "write" {
				// Kept as it was before this task first changes it, for the changes view and undo.
				if err := st.backupBefore(s, root, str("path")); err != nil {
					return "", fmt.Errorf("could not keep a copy of %s before changing it: %w", str("path"), err)
				}
			}
			b, _ := args["all"].(bool)
			maxLines := num("max_lines")
			if op == "read" {
				_, ctxTok := st.taskModel(s)
				limit := readLimit(ctxTok)
				if num("start_line") <= 0 && maxLines <= 0 {
					if out, ok := readStart(root, str("path"), limit); ok {
						return out, nil
					}
				}
				if maxLines <= 0 || maxLines > limit {
					maxLines = limit
				}
			}
			return projectFS(FSReq{Op: op, Root: root, Path: str("path"), Glob: str("pattern"), Query: str("query"), Start: num("start_line"), Max: maxLines, Content: str("content"), Old: str("old"), New: str("new"), All: b})
		case "code_map", "outline_file", "find_definition", "find_references":
			if root == "" {
				return "", errors.New("this task has no project folder")
			}
			switch call.Name {
			case "code_map":
				return codeMap(root, str("path"), 0)
			case "outline_file":
				return codeOutline(root, str("path"))
			case "find_definition":
				_, ctxTok := st.taskModel(s)
				return codeDefinition(root, str("name"), readLimit(ctxTok))
			}
			return codeReferences(root, str("name"))
		case "update_plan":
			return st.updatePlan(s, call.Args)
		case "remember":
			return remember(st.host.a.dir, root, str("scope"), str("note"))
		case "use_skill":
			return readSkill(st.host.a.dir, str("name"))
		case "browser_open", "browser_read", "browser_click", "browser_type", "browser_back", "browser_screenshot":
			return browserTool(ctx, st.host.a.dir, s.ID, call.Name, args)
		case "screen_look", "screen_click", "screen_type", "screen_key", "screen_scroll":
			text, pic, err := screenTool(ctx, st.host.a.dir, call.Name, args)
			if pic != "" {
				res.Images = []string{pic}
			}
			return text, err
		case "ask_user":
			if s.Kind == "helper" {
				ans, err := st.ask(ctx, s, "ask", str("question"), "")
				if err != nil {
					return "", err
				}
				return "The person answered: " + ans, nil
			}
			ans, err := st.ask(ctx, s, "ask", str("question"), "")
			if err != nil {
				return "", err
			}
			return "The user answered: " + ans, nil
		case "request_permissions":
			return st.requestPermissions(ctx, s, args)
		case "delegate":
			s.mu.Lock()
			proj, pol, read := s.Project, s.Policy, s.Grants.Read
			s.mu.Unlock()
			if proj != nil {
				// A crew member reads the project freely, on another computer: not for a task
				// that asks the person before each read.
				if pol.Files == "ask" && !read {
					return "", errors.New("a crew member would read the project's files freely, and this task asks the person before reading files: read what you need yourself, or ask for permission to read the project first")
				}
				return st.explore(ctx, proj, pol, str("member"), str("task"))
			}
			return st.delegate(ctx, str("member"), str("task"))
		}
		if strings.HasPrefix(call.Name, "mcp__") {
			s.mu.Lock()
			mt, ok := s.mcpByName[call.Name]
			on := s.Policy.Connectors[mt.Server]
			s.mu.Unlock()
			if ok && on {
				for _, c := range mcps.connectors(root) {
					if c.Name == mt.Server {
						raw, _ := json.Marshal(args)
						return mcps.client(c).callTool(ctx, mt.Name, raw)
					}
				}
			}
			return "", errors.New("that connector tool is not available now")
		}
		return "", fmt.Errorf("there is no tool called %s", call.Name)
	}()
	if err != nil {
		res.State, res.Content = "error", "Could not do that: "+err.Error()
	} else {
		res.State, res.Content = "ok", st.fitResult(s, call, out)
	}
	return res
}

// fitResult keeps one tool result to a quarter of the model's memory. A whole file or a long
// build log could otherwise fill it in one step: the newest steps are kept whole when a task
// is summarised, so the next request would not fit and the task would stop. The full result
// is saved with the task, and the model can read the rest in parts.
func (st *sessionStore) fitResult(s *Session, call SToolCall, out string) string {
	_, ctxTok := st.taskModel(s)
	limit := max(ctxTok*3/4, 6000) // about a quarter, at 3 characters a token
	if len(out) <= limit {
		return out
	}
	s.saveMu.Lock()
	gone := s.deleted
	s.saveMu.Unlock()
	if gone {
		return trimTo(out, limit) // deleted meanwhile: nothing more is written for it
	}
	name := safeName(call.Name+"-"+call.ID) + ".txt"
	dir := filepath.Join(st.dir, s.ID+"-output")
	saved := ""
	if os.MkdirAll(dir, 0o700) == nil && os.WriteFile(filepath.Join(dir, name), []byte(out), 0o600) == nil {
		saved = fmt.Sprintf(" The whole result is saved: read it in parts with read_file and the path %q (start_line and max_lines), or search it with search_files on that path.", taskOutputPrefix+name)
	}
	head, tail := trimTo(out, limit*2/3), out[len(out)-limit/3:]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return head + fmt.Sprintf("\n\n[… %s left out here: the result was too long for the model's memory.%s]\n\n", humanBytes(int64(len(out)-len(head)-len(tail))), saved) + tail
}

// taskEndAlertAfter: a task that ran at least this long sends an alert when it ends.
var taskEndAlertAfter = 2 * time.Minute

// taskOutputPrefix is how a task names its own saved results (fitResult) to read_file.
const taskOutputPrefix = "task-output/"

// readTaskOutput serves read_file and search_files on a task's saved results.
func (st *sessionStore) readTaskOutput(s *Session, op string, args map[string]any) (string, bool, error) {
	str := func(k string) string { v, _ := args[k].(string); return v }
	num := func(k string) int { v, _ := args[k].(float64); return int(v) }
	rel, ok := strings.CutPrefix(str("path"), taskOutputPrefix)
	if !ok || (op != "read" && op != "search") {
		return "", false, nil
	}
	out, err := projectFS(FSReq{Op: op, Root: filepath.Join(st.dir, s.ID+"-output"), Path: rel, Query: str("query"), Start: num("start_line"), Max: num("max_lines")})
	return out, true, err
}

// requestPermissions puts the model's up-front request to the person as one question.
func (st *sessionStore) requestPermissions(ctx context.Context, s *Session, args map[string]any) (string, error) {
	var items []string
	cmd, _ := args["commands"].(bool)
	files, _ := args["file_changes"].(bool)
	web, _ := args["browser"].(bool)
	scr, _ := args["screen"].(bool)
	if scr {
		items = append(items, "• look at the screen and use the mouse and keyboard without asking (macOS will ask you for Screen Recording and Accessibility now)")
	}
	if web {
		items = append(items, "• use the web browser without asking (open pages, click, type)")
	}
	if cmd {
		items = append(items, "• run commands without asking")
	}
	if files {
		items = append(items, "• change and create files without asking")
	}
	var conns, apps []string
	if v, ok := args["connectors"].([]any); ok {
		for _, x := range v {
			if n, ok := x.(string); ok && n != "" {
				conns = append(conns, n)
				items = append(items, "• use the connector "+n+" without asking")
			}
		}
	}
	if v, ok := args["apps"].([]any); ok {
		for _, x := range v {
			if n, ok := x.(string); ok && n != "" {
				apps = append(apps, n)
			}
		}
		if len(apps) > 0 {
			items = append(items, "• control these apps: "+strings.Join(apps, ", ")+" (macOS will ask you about each one now)")
		}
	}
	if len(items) == 0 {
		return "Nothing to approve.", nil
	}
	reason, _ := args["reason"].(string)
	ans, err := st.ask(ctx, s, "plan", "Approve what this task needs, up front?", strings.TrimSpace(reason)+"\n\n"+strings.Join(items, "\n")+"\n\nYes approves it for this task and keeps it for this project's next tasks. No: it asks each time instead.")
	if err != nil {
		return "", err
	}
	a := strings.ToLower(strings.TrimSpace(ans))
	if a != "yes" && a != "always" && a != "y" && a != "ok" {
		if a == "no" || a == "n" {
			return "The user did not approve these up front; each action will be asked about when it comes up.", nil
		}
		return "The user did not approve these up front, and said: " + ans, nil
	}
	s.mu.Lock()
	s.Grants.Run = s.Grants.Run || cmd
	s.Grants.Browser = s.Grants.Browser || web
	s.Grants.Screen = s.Grants.Screen || scr
	s.Grants.Write = s.Grants.Write || files
	s.Grants.Read = true
	for _, n := range conns {
		if s.Grants.Connectors == nil {
			s.Grants.Connectors = map[string]bool{}
		}
		s.Grants.Connectors[n] = true
		if s.Policy.Connectors == nil {
			s.Policy.Connectors = map[string]bool{}
		}
		s.Policy.Connectors[n] = true
	}
	g, proj := s.Grants, s.Project
	s.mu.Unlock()
	if proj != nil {
		st.keepGrants(proj.Root, &g)
	}
	// Ask macOS's own questions now, while the person is here, instead of in the middle of the night.
	if scr && runtime.GOOS == "darwin" {
		_, _, _, _ = screenshot(ctx, filepath.Join(st.host.a.dir, "screen-shots"))                                // Screen Recording
		_, _ = screenRun(ctx, "osascript", "-e", `tell application "System Events" to get name of first process`) // Accessibility / Automation
	}
	var primed []string
	if runtime.GOOS == "darwin" {
		for _, app := range apps {
			c, cancel := context.WithTimeout(ctx, 90*time.Second)
			err := exec.CommandContext(c, "osascript", "-e", `tell application "`+strings.ReplaceAll(app, `"`, ``)+`" to get name`).Run()
			cancel()
			if err == nil {
				primed = append(primed, app)
			}
		}
	}
	out := "Approved: " + strings.Join(items, "; ")
	if len(primed) > 0 {
		out += ". macOS allowed control of: " + strings.Join(primed, ", ")
	}
	if len(apps) > len(primed) && runtime.GOOS == "darwin" {
		out += ". Some apps were not allowed or did not answer; ask_user if you need them"
	}
	return out + ".", nil
}

// delegate runs one sub-task on a crew member and returns its answer.
func (st *sessionStore) delegate(ctx context.Context, member, task string) (string, error) {
	c := st.host.crewMember(member)
	if c == nil || c.Phase != "running" {
		var names []string
		for _, m := range st.host.CrewList() {
			if m.Phase == "running" {
				names = append(names, m.Name)
			}
		}
		return "", fmt.Errorf("no running crew member called %q (running: %s)", member, strings.Join(names, ", "))
	}
	body := map[string]any{"model": "crew:" + c.Name, "stream": false,
		"messages": []map[string]string{{"role": "user", "content": task}},
		"thinking": "off"}
	b, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://127.0.0.1:"+strconv.Itoa(portChat)+"/v1/chat/completions", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	res, err := sessionHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.Error.Message != "" {
		return "", errors.New(out.Error.Message)
	}
	if len(out.Choices) == 0 {
		return "", errors.New("the crew member gave no answer")
	}
	return c.Name + " answered:\n" + out.Choices[0].Message.Content, nil
}

// commandDir is the folder a task's command runs in: the folder the model named, taken from
// the project folder when it is relative (or the agent folder for a task with no project),
// and the project or agent folder itself when it named none. The approval question shows
// this same folder, so a "yes" is to what will actually run.
func (st *sessionStore) commandDir(s *Session, folder string) string {
	s.mu.Lock()
	proj := s.Project
	s.mu.Unlock()
	base := st.host.agentDir()
	if proj != nil && proj.Root != "" {
		base = proj.Root
	}
	if folder == "" {
		return base
	}
	if filepath.IsAbs(folder) {
		return filepath.Clean(folder)
	}
	return filepath.Join(base, folder)
}

// compactCut is where the kept part of a task's log starts when the older part is
// summarised: the last six messages, moved back to the step that owns them, since a tool
// result must follow the call that asked for it. Every result is then either summarised
// with its call or kept with it, never dropped.
func compactCut(ms []SMsg) int {
	cut := len(ms) - 6
	for cut > 0 && ms[cut].Role == "tool" {
		cut--
	}
	return max(cut, 0)
}

// compactLog is the older part of a task's log, as the model that summarises it reads it.
// The person's task and an earlier summary are given whole; other messages are shortened;
// when it is still too long, the oldest work in between is what is left out, never the task
// and never the most recent work.
func compactLog(old []SMsg, limit int) string {
	entry := func(m SMsg, max int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "[%s%s] %s\n", m.Role, map[bool]string{true: " " + m.Name, false: ""}[m.Name != ""], trimTo(m.Content, max))
		for _, c := range m.Calls {
			fmt.Fprintf(&b, "  (called %s %s)\n", c.Name, trimTo(c.Args, 500))
		}
		return b.String()
	}
	head, i := "", 0
	if len(old) > 0 && old[0].Role == "user" {
		head, i = entry(old[0], 24000), 1 // the task, or the summary that carries it
	}
	var parts []string
	for _, m := range old[i:] {
		parts = append(parts, entry(m, 4000))
	}
	room := limit - len(head)
	var tail []string
	for j := len(parts) - 1; j >= 0 && room > 0; j-- {
		if len(parts[j]) > room {
			break
		}
		room -= len(parts[j])
		tail = append([]string{parts[j]}, tail...)
	}
	if left := len(parts) - len(tail); left > 0 {
		head += fmt.Sprintf("… (%d older steps left out for room) …\n", left)
	}
	return head + strings.Join(tail, "")
}

// taskReport sums up one run of a task from its own log (no model asked): how long it took,
// the files it changed, the commands that failed, what it decided because nobody answered and
// what waited for approval. Shown at the top of the task and sent with its end alert.
func taskReport(msgs []SMsg, took time.Duration, status, errText string, gitFiles []string) string {
	calls := map[string]SToolCall{}
	steps := 0
	for _, m := range msgs {
		if m.Role == "assistant" {
			steps++
			for _, c := range m.Calls {
				calls[c.ID] = c
			}
		}
	}
	arg := func(c SToolCall, k string) string {
		var a map[string]any
		_ = json.Unmarshal([]byte(c.Args), &a)
		v, _ := a[k].(string)
		return v
	}
	var changed, failed, decided, waiting []string
	seen := map[string]bool{}
	commands := 0
	for _, m := range msgs {
		if m.Role != "tool" {
			continue
		}
		c := calls[m.CallID]
		switch {
		case strings.Contains(m.Content, "(No answer within") || strings.Contains(m.Content, "(No answer: the person"):
			if c.Name == "ask_user" {
				decided = append(decided, trimTo(arg(c, "question"), 160))
			} else {
				waiting = append(waiting, c.Name+" "+trimTo(firstNonEmpty(arg(c, "command"), arg(c, "path"), arg(c, "url"), c.Args), 160))
			}
		case (c.Name == "edit_file" || c.Name == "write_file") && m.State == "ok":
			if p := arg(c, "path"); p != "" && !seen[p] {
				seen[p] = true
				changed = append(changed, p)
			}
		case c.Name == "run_command" || c.Name == "run_applescript":
			commands++
			if m.State == "error" || (m.State == "ok" && !strings.HasPrefix(m.Content, "Exit code 0,")) {
				failed = append(failed, trimTo(firstNonEmpty(arg(c, "command"), arg(c, "script")), 160))
			}
		}
	}
	var b strings.Builder
	outcome := map[string]string{"idle": "Finished", "error": "Stopped with an error", "stopped": "Stopped"}[status]
	if outcome == "" {
		outcome = status
	}
	plural := func(n int, one string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %ss", n, one)
	}
	fmt.Fprintf(&b, "%s after %s, %s, %s run.", outcome, roundDur(took), plural(steps, "step"), plural(commands, "command"))
	if status == "error" && errText != "" {
		fmt.Fprintf(&b, " %s", trimTo(errText, 300))
	}
	list := func(title string, xs []string) {
		if len(xs) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n%s (%d):", title, len(xs))
		for i, x := range xs {
			if i == 12 {
				fmt.Fprintf(&b, "\n- and %d more", len(xs)-i)
				break
			}
			fmt.Fprintf(&b, "\n- %s", x)
		}
	}
	if gitFiles != nil {
		changed = gitFiles // since the task started, by any means (its git starting point)
	}
	list("Files changed", changed)
	list("Commands that failed", failed)
	list("Decided without you (nobody answered)", decided)
	list("Waiting for your approval (not done)", waiting)
	return b.String()
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if strings.TrimSpace(x) != "" {
			return x
		}
	}
	return ""
}

func roundDur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d seconds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	}
	return fmt.Sprintf("%.1f hours", d.Hours())
}

// takeInbox moves the messages the person sent while the task worked into the task, at a step
// boundary (every call of the last step has its result by then).
func (st *sessionStore) takeInbox(s *Session) {
	s.mu.Lock()
	in := s.Inbox
	s.Inbox = nil
	s.mu.Unlock()
	for _, t := range in {
		st.addMsg(s, SMsg{Role: "user", Content: t})
	}
}

func (st *sessionStore) hasInbox(s *Session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.Inbox) > 0
}

// Waiting out the model. A task runs for hours on computers that also live their lives: a
// helper's link drops, the model is reloaded, the guard stops it. One such moment used to end
// the task. Now it waits and tries the same step again; a model that was stopped is waited for
// (up to half a day) but never started by the task: starting one again by itself is how a
// computer that ran out of memory would run out again.
var (
	modelRetryBase = 30 * time.Second
	modelWaitMax   = 12 * time.Hour
)

func (st *sessionStore) waitForModel(ctx context.Context, s *Session, err error, retries *int) bool {
	msg := err.Error()
	low := strings.ToLower(msg)
	for _, lasting := range []string{"too long", "context", "exceed", "n_ctx", "invalid", "not valid", "no longer fits"} {
		if strings.Contains(low, lasting) {
			return false // the request itself is wrong: trying it again gives the same answer
		}
	}
	if *retries >= 8 {
		return false
	}
	*retries++
	wait := min(modelRetryBase<<(*retries-1), 10*time.Minute)
	s.setStatus("working", fmt.Sprintf("The model did not answer (%s); trying again in %s", trimTo(msg, 160), roundDur(wait)))
	select {
	case <-ctx.Done():
		return false
	case <-time.After(wait):
	}
	if s.Kind == "helper" {
		return true
	}
	// A model that is not running and not resting will not answer: wait until one is.
	deadline := time.Now().Add(modelWaitMax)
	for {
		h := st.host
		h.mu.Lock()
		phase, resting := h.cluster.Phase, h.asleep != nil
		h.mu.Unlock()
		if phase == "running" || phase == "starting" || resting {
			s.setStatus("working", "")
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		s.setStatus("working", "Waiting for a model to be started in Potluck; the task carries on by itself once one runs")
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(15*time.Second, max(time.Until(deadline), time.Millisecond))):
		}
	}
}

// The model is taken by one task at a time. The engine answers one request at a time and
// keeps what it read for the last one only: two tasks taking turns step by step each made it
// read the other's whole conversation again, every step. A task keeps the model for its whole
// run, lets go while it waits for the person, and after 20 steps lets a waiting task have a turn.
type modelLease struct {
	mu      sync.Mutex
	cond    *sync.Cond
	holder  string
	held    int // steps taken by the holder in this turn
	waiting map[string]int
	seq     int
}

func (st *sessionStore) leaseOf() *modelLease {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.lease == nil {
		st.lease = &modelLease{waiting: map[string]int{}}
		st.lease.cond = sync.NewCond(&st.lease.mu)
	}
	return st.lease
}

// takeModel waits until this task may use the model for its next step.
func (st *sessionStore) takeModel(ctx context.Context, s *Session) error {
	if s.Kind == "helper" {
		return nil // the Potluck helper has its own small model
	}
	l := st.leaseOf()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.holder == s.ID {
		l.held++
		if l.held <= 20 || len(l.waiting) == 0 {
			return nil
		}
		l.holder = "" // its turn is over: the one waiting longest goes next
		l.cond.Broadcast()
	}
	l.seq++
	l.waiting[s.ID] = l.seq
	defer delete(l.waiting, s.ID)
	stop := context.AfterFunc(ctx, func() { l.mu.Lock(); l.cond.Broadcast(); l.mu.Unlock() })
	defer stop()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if l.holder == "" && l.first() == s.ID {
			l.holder, l.held = s.ID, 1
			s.mu.Lock()
			was := s.Error
			s.mu.Unlock()
			if was == queuedNote {
				s.setStatus("working", "")
			}
			return nil
		}
		if l.holder != "" && l.holder != s.ID {
			s.mu.Lock()
			note := s.Error
			s.mu.Unlock()
			if note != queuedNote {
				s.setStatus("working", queuedNote)
			}
		}
		l.cond.Wait()
	}
}

const queuedNote = "Waiting for the model: another task is using it"

// first is the task waiting longest. Called with l.mu held.
func (l *modelLease) first() string {
	best, at := "", 0
	for id, n := range l.waiting {
		if best == "" || n < at {
			best, at = id, n
		}
	}
	return best
}

// giveModel lets another task use the model (the run ended, or it waits for the person).
func (st *sessionStore) giveModel(s *Session) {
	l := st.leaseOf()
	l.mu.Lock()
	if l.holder == s.ID {
		l.holder = ""
		l.cond.Broadcast()
	}
	l.mu.Unlock()
}

// mentionsWeb says whether a task's request is about the web (so it needs the browser).
// Only the first request counts: a later summary that mentions a page must not change the
// tools half-way, which would make the engine read the whole conversation again.
func (st *sessionStore) mentionsWeb(s *Session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.web != 0 {
		return s.web == 1 // decided once: a changing tool list makes the engine re-read everything
	}
	for _, m := range s.Messages {
		// The request, or (for a task loaded after a summary) the summary, which states it.
		if m.Role != "user" {
			continue
		}
		t := strings.ToLower(m.Content)
		s.web = 2
		for _, w := range []string{"http", "www.", "web", "site", "browser", "online", "internet", "page", "url", "download", "look up", "search for"} {
			if strings.Contains(t, w) {
				s.web = 1
				break
			}
		}
		return s.web == 1
	}
	return false
}
