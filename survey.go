package main

// The survey: how a project task uses every computer from its first second. Left to the main
// model, the crew sat idle: told to hand out questions in its first step, it read the files
// itself instead (seen 2026-11-28 on a 3-hour research task: no delegate call in 26 steps,
// while two crew members waited), one read after another at 13 tokens a second. Now Potluck
// itself sends the task to each running crew member as soon as the task starts, each looking
// from a different side, while the main model begins its own work. Each crew member explores
// with the project's reading tools in a conversation of its own (explore), and its report of a
// few hundred words joins the main conversation when it is done, in place of the thousands of
// tokens of code it read.

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// surveyAngles are the sides the crew looks from, one per member in turn.
var surveyAngles = []string{
	"Find the code this task is about: the functions, types and files that do it, with line numbers, and how they work, in a few sentences each.",
	"Find what surrounds the code this task is about: what calls it and with what, the tests that check it (test names and files), and the constants and settings it uses.",
	"Find what the obvious places would miss: other code that does something similar or depends on the same thing, and every place a change for this task would also have to touch.",
}

// surveyNote tells the main model about the survey (or, for a task that asks before reading,
// to hand out questions itself).
func surveyNote(pol Policy) string {
	if pol.Files == "ask" {
		return "Delegate questions only once the user has let you read the project."
	}
	return "As the task starts, Potluck itself sends it to each crew member, each looking from a different side (the code it is about; its callers, tests and settings; what else a change would touch). " +
		"Their reports reach you as a message while you work: use them and do not read again what they already show. Delegate any further question that needs more than a read or two."
}

type surveyReport struct{ text string }

// surveyOn lets a test that scripts the crew's every answer run without the survey.
var surveyOn = true

// startSurvey sends a new project task to the running crew, one angle each, and returns where
// the reports arrive (nil when there is no survey).
func (st *sessionStore) startSurvey(ctx context.Context, s *Session) chan surveyReport {
	s.mu.Lock()
	proj, pol, kind, steps := s.Project, s.Policy, s.Kind, s.Steps
	var task string
	users := 0
	for _, m := range s.Messages {
		if m.Role == "user" && !isGitContext(m) {
			users++
			task = m.Content
		}
	}
	s.mu.Unlock()
	if !surveyOn || proj == nil || kind != "" && kind != "task" || steps > 0 || users != 1 || pol.Files == "ask" || st.host == nil {
		return nil
	}
	var members []string
	for _, c := range st.host.CrewList() {
		if c.Phase == "running" {
			members = append(members, c.Name)
		}
	}
	if len(members) == 0 {
		return nil
	}
	out := make(chan surveyReport, len(members))
	for i, name := range members {
		angle := surveyAngles[i%len(surveyAngles)]
		q := "The task another assistant is working on:\n\n" + trimTo(task, 6000) + "\n\nYour part, research only: " + angle
		go func(name, q string) {
			began := time.Now()
			ans, err := st.explore(ctx, proj, pol, name, q)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				ans = fmt.Sprintf("%s could not finish its part: %v", name, err)
			}
			out <- surveyReport{text: fmt.Sprintf("(A report from your crew, who explored the project for this task in parallel, %d minutes' work:)\n%s",
				int(time.Since(began).Minutes()+0.5), strings.TrimSpace(ans))}
		}(name, q)
	}
	return out
}

// takeFound adds the reports that have arrived to the conversation, and says how many.
func takeFound(st *sessionStore, s *Session, found chan surveyReport) int {
	if found == nil {
		return 0
	}
	n := 0
	for {
		select {
		case r := <-found:
			st.addMsg(s, SMsg{Role: "user", Content: r.text})
			n++
		default:
			return n
		}
	}
}

// surveyLateWait is how long a task that ends its turn waits for a crew report still on its
// way: the model may stop to wait for them (it was told they would come), and ending the run
// would cancel the crew's work and leave the task with no answer.
var surveyLateWait = 20 * time.Minute

// awaitFound waits for one more report (or the wait's end) and adds it, with a note asking
// for the answer again, corrected if the report changes it.
func awaitFound(ctx context.Context, st *sessionStore, s *Session, found chan surveyReport) bool {
	t := time.NewTimer(surveyLateWait)
	defer t.Stop()
	select {
	case r := <-found:
		st.addMsg(s, SMsg{Role: "user", Content: r.text + "\n\n(This report arrived after your last message. Use it to finish the task: if you had already answered, give the full answer again, corrected where the report changes it.)"})
		return true
	case <-t.C:
	case <-ctx.Done():
	}
	return false
}
