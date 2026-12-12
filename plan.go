package main

// The task's plan (update_plan): its list of steps, kept on the session rather than only in
// the conversation. A long task on a home computer is summarised many times (its memory
// holds 16,384 tokens); a plan that lived only in the conversation was summarised with it
// and could lose steps. Kept here, it is written back whole after every summary.

import (
	"encoding/json"
	"fmt"
	"strings"
)

type PlanStep struct {
	Step string `json:"step"`
	Done bool   `json:"done,omitempty"`
}

func (st *sessionStore) updatePlan(s *Session, args string) (string, error) {
	var in struct {
		Steps []PlanStep `json:"steps"`
	}
	if err := json.Unmarshal([]byte(args), &in); err != nil || len(in.Steps) == 0 {
		return "", fmt.Errorf("give the whole plan as steps, each with step and done")
	}
	if len(in.Steps) > 40 {
		in.Steps = in.Steps[:40]
	}
	s.mu.Lock()
	s.Plan = in.Steps
	cp := append([]PlanStep(nil), in.Steps...)
	s.mu.Unlock()
	st.save(s)
	s.emit(SEvent{Type: "plan", Plan: cp})
	left := 0
	for _, p := range in.Steps {
		if !p.Done {
			left++
		}
	}
	if left == 0 {
		return "Plan saved: every step is done.", nil
	}
	return fmt.Sprintf("Plan saved: %d of %d steps left.", left, len(in.Steps)), nil
}

// planText is the plan as it is written back after a summary ("" when there is none).
func planText(p []PlanStep) string {
	if len(p) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nYour plan (kept by update_plan; update it as you go):\n")
	for _, x := range p {
		mark := "[ ]"
		if x.Done {
			mark = "[x]"
		}
		fmt.Fprintf(&b, "%s %s\n", mark, x.Step)
	}
	return b.String()
}
