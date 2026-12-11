package main

// Explore helpers: the way a capable coding agent keeps its own memory small. When a task
// works on a project and hands a question to a crew member (delegate), the crew member does
// not just get text: it gets the project's reading tools (search, code map, definitions,
// callers, files) and works the question itself, in a conversation of its own on its own
// computer, then reports back in a few paragraphs. All its reading stays out of the main
// model's memory, which on a home computer is small (16,384 tokens on Monolith) and slow to
// fill (about 10 tokens a second): one helper's report of 300 words stands in for the
// thousands of tokens of code it read to write it, and several helpers work at once.
//
// Helpers run only on crew members, never on the main model: the main engine holds the
// task's conversation, and switching it to another conversation would throw away what it
// has read, to be read again at the same slow rate.

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const exploreInstructions = "You are a helper exploring a software project for another assistant, which gave you one question. " +
	"Use the tools to find the answer in the code: code_map and search_files to find your way, find_definition and find_references " +
	"to follow a function to its callers and the code it calls, read_file for the parts that matter (read parts, not whole files). " +
	"Keep going until you can answer from what the code says, not from guesses. Then answer without calling any tool: " +
	"the answer first, then the evidence as file paths with line numbers and the few lines of code that show it. " +
	"Keep the answer under 400 words; the other assistant has little room. Do not change anything; you can only read."

func exploreToolSpecs() []toolSpec {
	t := []toolSpec{
		spec("code_map", "A short map of the project's code: each file and the functions and types it defines. Give a folder to see just that part.", `{"type":"object","properties":{"path":{"type":"string"}}}`),
		spec("list_files", "List the project's files.", `{"type":"object","properties":{"path":{"type":"string"},"pattern":{"type":"string","description":"e.g. *.go"}}}`),
	}
	for _, v := range verifyToolSpecs() {
		if v.Function.Name != "verdict" {
			t = append(t, v)
		}
	}
	return t
}

// delegateHelp describes delegate: with a project, crew members explore it themselves.
func delegateHelp(project bool) string {
	if project {
		return "Hand a question about the project to a crew member: another model on another of the user's computers. " +
			"It can search and read the project's code itself (it cannot change anything) and answers in a few paragraphs with " +
			"file and line evidence, so your own memory stays free for deciding and editing. Ask one clear question each " +
			"(\"how does X work and where\", \"what calls Y and with what\", \"which files would a change to Z touch\"). " +
			"Call delegate several times in one step to have several crew members work at the same time."
	}
	return "Hand a self-contained sub-task to a crew member: another model running on another of the user's computers. It gets only the text you give it (no tools, no files), so include everything it needs. Call delegate several times in one step to have several crew members work at the same time."
}

// explore runs one question on a crew member with the project's reading tools and returns
// its answer. Its conversation is never stored or shown, like a finding's check.
func (st *sessionStore) explore(ctx context.Context, proj *ProjectRef, pol Policy, member, question string) (string, error) {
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
	x := &Session{ID: "explore-" + randomHex(4), Kind: "explore", Project: proj, Status: "working",
		Policy: Policy{Files: "read", Commands: "ask", Thinking: pol.Thinking, ThinkLevel: pol.ThinkLevel, ThinkBudget: pol.ThinkBudget, ExtraRoots: pol.ExtraRoots},
		subs:   map[chan SEvent]bool{},
		crew:   c.Name, crewCtx: c.Ctx}
	x.deleted = true
	x.Messages = []SMsg{{Role: "user", At: time.Now(), Content: question}}
	_, ctxTok := st.taskModel(x)
	pressed, shrinks := false, 0
	for step := 0; step < 30; step++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		x.mu.Lock()
		used := x.nextPrompt()
		x.mu.Unlock()
		if used > ctxTok*2/3 {
			if pressed {
				return c.Name + " read more than fits in its memory before answering; ask it a narrower question.", nil
			}
			pressed = true
			x.mu.Lock()
			x.Messages = append(x.Messages, SMsg{Role: "user", At: time.Now(), Content: "You have read enough: answer now with what you found, without calling a tool."})
			x.mu.Unlock()
		}
		msg, err := st.complete(ctx, x)
		if err != nil && ctx.Err() == nil && contextFull(err) && shrinks < 3 {
			shrinks++
			if st.shrinkLatest(x, ctxTok, true) {
				step--
				continue
			}
		}
		if err != nil {
			return "", fmt.Errorf("%s could not finish: %w", c.Name, err)
		}
		shrinks = 0
		msg.At = time.Now()
		x.mu.Lock()
		x.Messages = append(x.Messages, msg)
		x.mu.Unlock()
		if len(msg.Calls) == 0 {
			if strings.TrimSpace(msg.Content) == "" {
				x.mu.Lock()
				x.Messages = append(x.Messages, SMsg{Role: "user", At: time.Now(), Content: "Give your answer now."})
				x.mu.Unlock()
				continue
			}
			return fmt.Sprintf("%s answered (after %d steps of reading):\n%s", c.Name, step+1, msg.Content), nil
		}
		for _, call := range msg.Calls {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			res := st.runTool(ctx, x, call)
			res.At = time.Now()
			x.mu.Lock()
			x.Messages = append(x.Messages, res)
			x.mu.Unlock()
		}
	}
	return c.Name + " ran out of steps before answering; ask it a narrower question.", nil
}
