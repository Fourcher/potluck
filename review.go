package main

// Code review as a task: the model reviews a project by following leads through it with the
// code map tools, and notes each suspected bug with report_finding (kept with the task on
// disk, so a summary of a long review loses none of them). When it is done, Potluck checks
// every finding on its own, in a fresh conversation that sees only that finding: the checker
// must decide whether the bug is real and prove it by quoting the exact lines that show it,
// and Potluck compares every quote with the file. A finding whose quotes are not in the file,
// or that the checker cannot back up, is left out of the result.
//
// Why: asked to review pieces of code one at a time, the local model reported about four
// false findings for every real one (2026-11-25), and missed bugs whose cause and effect sat
// in different pieces. Following references links the pieces; checking each finding apart,
// with proof, is what removes the false ones. Every check starts with exactly the same
// instructions and tools, so the engine reads those once and only each finding is new.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Finding is a suspected bug noted during a review.
type Finding struct {
	N       int     `json:"n"`
	File    string  `json:"file"`
	Line    int     `json:"line"`
	Title   string  `json:"title"`
	Why     string  `json:"why"`
	Verdict string  `json:"verdict,omitempty"` // "" (not checked yet) | confirmed | rejected | unproven
	Reason  string  `json:"reason,omitempty"`  // the checker's reason
	Proof   []Quote `json:"proof,omitempty"`   // the quotes that matched the file
}

// Quote is a passage of a file the checker points to as proof.
type Quote struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

// maxFindings optionally bounds findings per review when > 0; 0 means uncapped.
var maxFindings = 0

// reviewTools are the default read-only tools for a code review when neither Policy.All nor
// Policy.AllowCommands is enabled.
var reviewTools = map[string]bool{"read_file": true, "list_files": true, "search_files": true, "code_map": true, "outline_file": true,
	"find_definition": true, "find_references": true, "report_finding": true, "ask_user": true}

const reviewInstructions = "This task is a code review: find real bugs, the kind that make the program do the wrong thing " +
	"(crashes, races and deadlocks, data loss, security holes, wrong results, resources never freed, errors swallowed). " +
	"Not style, naming, missing comments or ideas for features.\n\n" +
	"How to work: read code_map once to see the project. Then go area by area. When code calls a function, uses a type or " +
	"shares state with other code, follow it: find_definition shows what something is, find_references shows everyone who " +
	"uses it. Many real bugs only show when you look at both sides: who locks and who unlocks, who starts and who stops, " +
	"what one function promises and what its callers assume. Read only the parts you need (outline_file gives line ranges).\n\n" +
	"Each time you find a bug you are confident is real, call report_finding at once with the file, the line, a one-line " +
	"title and why it is a bug (what input or timing makes it go wrong, and what happens). Do not report what you only " +
	"suspect without having read the code involved. Do not change any file. When you have covered what you were asked " +
	"to review, finish with a short summary of what you looked at."

const verifyInstructions = "You check one reported bug in a code project. It may be real or a false alarm: many reports are " +
	"wrong. Read the code involved with read_file, find_definition, find_references, outline_file and search_files, " +
	"including the code that calls it and what it calls, until you are sure.\n\n" +
	"Then call verdict once. real is true only if the bug happens as described (or in a closely related way you can show). " +
	"In quotes, give the exact lines of code that show it, copied from read_file without the line numbers, each with its " +
	"file and the line number it starts at; give the lines that prove it, not just where it is. Potluck checks every quote " +
	"against the file. If the code guards against the problem somewhere, the report is not real: quote the lines that guard " +
	"against it. reason is one or two sentences."

func verifyToolSpecs() []toolSpec {
	return []toolSpec{
		spec("read_file", "Read a file from the project, with line numbers.", `{"type":"object","properties":{"path":{"type":"string"},"start_line":{"type":"integer"},"max_lines":{"type":"integer"}},"required":["path"]}`),
		spec("search_files", "Find lines in the project's files containing some text, or matching /a regular expression/.", `{"type":"object","properties":{"query":{"type":"string"},"pattern":{"type":"string"}},"required":["query"]}`),
		spec("outline_file", "List what a file defines, with the line range of each.", `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
		spec("find_definition", "Show where a function, method, type or variable is defined, with its code. Use Type.method for a method.", `{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`),
		spec("find_references", "List every place in the project's code that uses a name, each with the function it is in.", `{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`),
		spec("verdict", "Give your decision on the reported bug, with the exact lines that prove it.",
			`{"type":"object","properties":{"real":{"type":"boolean"},"quotes":{"type":"array","items":{"type":"object","properties":{"file":{"type":"string"},"line":{"type":"integer","description":"The line the quote starts at"},"text":{"type":"string","description":"The exact lines, without line numbers"}},"required":["file","line","text"]}},"reason":{"type":"string"}},"required":["real","quotes","reason"]}`),
	}
}

func reportFindingSpec() toolSpec {
	return spec("report_finding", "Note a bug you found and are confident is real. It is kept with the task and checked separately when the review ends.",
		`{"type":"object","properties":{"file":{"type":"string"},"line":{"type":"integer"},"title":{"type":"string","description":"One line: what is wrong"},"why":{"type":"string","description":"What input or timing makes it go wrong, and what then happens"}},"required":["file","line","title","why"]}`)
}

// reportFinding notes a finding (report_finding).
func (st *sessionStore) reportFinding(s *Session, args map[string]any) (string, error) {
	str := func(k string) string { v, _ := args[k].(string); return strings.TrimSpace(v) }
	line := 0
	if v, ok := args["line"].(float64); ok {
		line = int(v)
	}
	f := Finding{File: str("file"), Line: line, Title: str("title"), Why: str("why")}
	if f.File == "" || f.Title == "" {
		return "", fmt.Errorf("give at least the file and a title")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := s.Policy.MaxFindings
	if limit <= 0 {
		limit = maxFindings
	}
	if limit > 0 && len(s.Findings) >= limit {
		return fmt.Sprintf("%d findings is as many as this review is configured to check. Finish the review now with a short summary; start another review for the rest.", limit), nil
	}
	normFile := func(p string) string { return filepath.ToSlash(filepath.Clean(strings.TrimSpace(p))) }
	fNorm := normFile(f.File)
	for _, o := range s.Findings {
		if normFile(o.File) == fNorm && (o.Line == f.Line && f.Line > 0 || strings.EqualFold(o.Title, f.Title)) {
			return fmt.Sprintf("Already noted as finding %d. Carry on with the review.", o.N), nil
		}
	}
	f.N = len(s.Findings) + 1
	s.Findings = append(s.Findings, f)
	return fmt.Sprintf("Noted as finding %d (%d so far). It is checked separately when the review ends; carry on.", f.N, len(s.Findings)), nil
}

// verifyFindings checks every finding not checked yet, each in a fresh conversation, and
// adds the result to the task.
func (st *sessionStore) verifyFindings(ctx context.Context, s *Session) {
	s.mu.Lock()
	var todo []int
	for i, f := range s.Findings {
		if f.Verdict == "" {
			todo = append(todo, i)
		}
	}
	proj, pol := s.Project, s.Policy
	s.mu.Unlock()
	if len(todo) == 0 || proj == nil {
		return
	}
	for k, i := range todo {
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		f := s.Findings[i]
		s.mu.Unlock()
		s.emit(SEvent{Type: "status", Status: "working", Error: fmt.Sprintf("Checking finding %d of %d: %s", k+1, len(todo), trimTo(f.Title, 80))})
		verdict, reason, proof := st.checkFinding(ctx, s, proj, pol, f)
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		s.Findings[i].Verdict, s.Findings[i].Reason, s.Findings[i].Proof = verdict, reason, proof
		s.mu.Unlock()
		st.save(s)
	}
	st.addMsg(s, SMsg{Role: "assistant", Content: reviewResult(s)})
}

// checkFinding runs one check. The checker's conversation is a session of its own that is
// never stored or shown: the finding, the reading it does, its verdict.
func (st *sessionStore) checkFinding(ctx context.Context, parent *Session, proj *ProjectRef, pol Policy, f Finding) (string, string, []Quote) {
	c := &Session{ID: "check-" + randomHex(4), Kind: "verify", Project: proj, Status: "working",
		Policy: Policy{Files: "read", Commands: "ask", Thinking: pol.Thinking, ThinkLevel: pol.ThinkLevel, ThinkBudget: pol.ThinkBudget, ExtraRoots: pol.ExtraRoots},
		subs:   map[chan SEvent]bool{}}
	c.deleted = true // nothing of it is written to disk (fitResult)
	c.Messages = []SMsg{{Role: "user", At: time.Now(), Content: fmt.Sprintf("The reported bug, in %s at line %d:\n%s\n\n%s", f.File, f.Line, f.Title, f.Why)}}
	_, ctxTok := st.taskModel(c)
	misses, pressed, shrinks := 0, false, 0
	for step := 0; step < 64; step++ {
		if c.lastPrompt > ctxTok*2/3 {
			// Its conversation is filling up: it decides with what it has read.
			if pressed {
				return "unproven", "The check read more than fits in the model's memory before deciding.", nil
			}
			pressed = true
			c.Messages = append(c.Messages, SMsg{Role: "user", At: time.Now(), Content: "You have read enough: call verdict now with what you found."})
		}
		// The review's turn on the model, like any of its steps: another task waiting gets
		// the model in between (takeModel), rather than waiting for every check.
		if err := st.takeModel(ctx, parent); err != nil {
			return "unproven", "The check could not finish: " + err.Error(), nil
		}
		msg, err := st.complete(ctx, c)
		if err != nil && ctx.Err() == nil && contextFull(err) && shrinks < 3 {
			shrinks++
			if st.shrinkLatest(c, ctxTok, true) {
				step--
				continue
			}
		}
		if err != nil {
			return "unproven", "The check could not finish: " + err.Error(), nil
		}
		shrinks = 0
		msg.At = time.Now()
		c.Messages = append(c.Messages, msg)
		if len(msg.Calls) == 0 {
			c.Messages = append(c.Messages, SMsg{Role: "user", At: time.Now(), Content: "Call verdict with your decision and the lines that prove it."})
			continue
		}
		for _, call := range msg.Calls {
			res := SMsg{Role: "tool", CallID: call.ID, Name: call.Name, At: time.Now()}
			if call.Name != "verdict" {
				res = st.runTool(ctx, c, call)
				res.At = time.Now()
				c.Messages = append(c.Messages, res)
				continue
			}
			var v struct {
				Real   bool    `json:"real"`
				Quotes []Quote `json:"quotes"`
				Reason string  `json:"reason"`
			}
			if json.Unmarshal([]byte(call.Args), &v) != nil {
				res.Content = "That verdict was not valid JSON. Call verdict again."
				c.Messages = append(c.Messages, res)
				continue
			}
			var good []Quote
			var bad []string
			for _, q := range v.Quotes {
				if at, ok := quoteInFileRoots(proj.Root, pol.ExtraRoots, q); ok {
					q.Line = at
					good = append(good, q)
				} else {
					bad = append(bad, fmt.Sprintf("%s line %d", q.File, q.Line))
				}
			}
			quoted := 0
			for _, q := range good {
				quoted += len(strings.Join(strings.Fields(q.Text), " "))
			}
			if len(good) > 0 && len(bad) == 0 && quoted >= 40 {
				if !v.Real {
					return "rejected", v.Reason, good
				}
				return "confirmed", v.Reason, good
			}
			if misses++; misses >= 2 {
				return "unproven", v.Reason + " (It could not quote the code that decides it.)", good
			}
			if len(v.Quotes) == 0 || len(bad) == 0 {
				res.Content = "A verdict needs the exact lines that decide it: for a real bug the lines that cause it, for a false alarm the lines that guard against it (a full statement or more, not a fragment). Read them and call verdict again."
			} else {
				res.Content = "These quotes are not in the file at that place: " + strings.Join(bad, "; ") +
					". Read those lines again and quote them exactly (without line numbers), or decide the bug is not real."
			}
			c.Messages = append(c.Messages, res)
		}
	}
	return "unproven", "The check ran out of steps before deciding.", nil
}

// quoteInFile finds a quote in its file near the line given (within 15 lines, comparing each
// line with spaces trimmed) and returns the line it starts at.
func quoteInFile(root string, q Quote) (int, bool) {
	return quoteInFileRoots(root, nil, q)
}

func quoteInFileRoots(root string, extra []string, q Quote) (int, bool) {
	p, err := inRoots(root, extra, false, q.File)
	if err != nil {
		return 0, false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return 0, false
	}
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	var want []string
	for _, l := range strings.Split(q.Text, "\n") {
		// A quote copied with read_file's line numbers still counts: "   123\tcode".
		t := strings.TrimLeft(l, " ")
		if i := strings.IndexByte(t, '\t'); i > 0 {
			if _, err := strconv.Atoi(t[:i]); err == nil {
				l = t[i+1:]
			}
		}
		if n := norm(l); n != "" {
			want = append(want, n)
		}
	}
	if len(want) == 0 {
		return 0, false
	}
	lines := strings.Split(string(b), "\n")
	var have []string
	var at []int
	for i, l := range lines {
		if n := norm(l); n != "" {
			have = append(have, n)
			at = append(at, i+1)
		}
	}
	bestAt, bestDist := 0, -1
	for i := 0; i+len(want) <= len(have); i++ {
		ok := true
		for j, w := range want {
			h := have[i+j]
			// The first and last lines may be part of a line.
			if !(h == w || (j == 0 || j == len(want)-1) && len(w) >= 12 && strings.Contains(h, w)) {
				ok = false
				break
			}
		}
		if ok {
			dist := abs(at[i] - q.Line)
			if dist <= 15 {
				return at[i], true
			}
			// Fallback: match elsewhere in the same file (preferring nearest line) when line
			// numbers shifted slightly, as long as the quote is substantial (>= 2 lines or >= 30 chars).
			if (len(want) >= 2 || len(want[0]) >= 30) && (bestDist < 0 || dist < bestDist) {
				bestAt, bestDist = at[i], dist
			}
		}
	}
	if bestDist >= 0 {
		return bestAt, true
	}
	return 0, false
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// reviewResult is the review's result as the person reads it.
func reviewResult(s *Session) string {
	s.mu.Lock()
	fs := append([]Finding(nil), s.Findings...)
	s.mu.Unlock()
	count := map[string]int{}
	for _, f := range fs {
		count[f.Verdict]++
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**Review checked.** %d %s noted; each was checked on its own against the code. %d confirmed with proof, %d judged not real, %d could not be proven.\n",
		len(fs), map[bool]string{true: "finding", false: "findings"}[len(fs) == 1], count["confirmed"], count["rejected"], count["unproven"])
	if count["confirmed"] > 0 {
		b.WriteString("\n**Confirmed bugs**\n")
		for _, f := range fs {
			if f.Verdict != "confirmed" {
				continue
			}
			fmt.Fprintf(&b, "\n%d. **%s** (%s:%d)\n   %s\n", f.N, f.Title, f.File, f.Line, f.Reason)
			for _, q := range f.Proof {
				fmt.Fprintf(&b, "   Proof, %s line %d:\n```\n%s\n```\n", q.File, q.Line, trimTo(strings.TrimSpace(q.Text), 800))
			}
		}
	}
	if count["unproven"] > 0 {
		b.WriteString("\n**Not proven** (may still be worth a look)\n")
		for _, f := range fs {
			if f.Verdict == "unproven" {
				fmt.Fprintf(&b, "- %s (%s:%d): %s\n", f.Title, f.File, f.Line, f.Reason)
			}
		}
	}
	if count["rejected"] > 0 {
		b.WriteString("\n**Judged not real**\n")
		for _, f := range fs {
			if f.Verdict == "rejected" {
				fmt.Fprintf(&b, "- %s (%s:%d): %s\n", f.Title, f.File, f.Line, f.Reason)
			}
		}
	}
	return b.String()
}
