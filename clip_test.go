package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestClipOutputKeepsStartAndEnd(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 2000; i++ {
		b.WriteString("line of output that goes on\n")
	}
	b.WriteString("FAIL TestSomething\n")
	out := clipOutput(b.String(), commandLimit(16384))
	if len(out) > commandLimit(16384)+200 {
		t.Fatalf("clipped to %d characters, want about %d", len(out), commandLimit(16384))
	}
	if !strings.HasPrefix(out, "line of output") || !strings.Contains(out, "FAIL TestSomething") || !strings.Contains(out, "lines left out") {
		t.Fatalf("lost the start, the end or the note:\n%s", out[len(out)-300:])
	}
	if short := "ok\n"; clipOutput(short, 4000) != short {
		t.Fatal("a short output must be kept whole")
	}
}

// A result already cut to the smallest size is not cut again: otherwise a refused step was
// retried for ever (review of 1.13).
func TestShrinkLatestStopsAtTheFloor(t *testing.T) {
	st := &sessionStore{}
	s := &Session{Messages: []SMsg{{Role: "assistant"}, {Role: "tool", Content: strings.Repeat("x", 9000)}}}
	s.lastPrompt = 20000
	if !st.shrinkLatest(s, 16384, true) {
		t.Fatal("a long result was not cut")
	}
	for i := 0; i < 3; i++ {
		if st.shrinkLatest(s, 16384, true) && len(s.Messages[1].Content) <= 1500+len(cutNote)+10 {
			t.Fatalf("cut again at the floor (%d characters)", len(s.Messages[1].Content))
		}
	}
}

func TestAnswerNudgeSteps(t *testing.T) {
	// Default (NudgeEvery == 0): never injects nagging nudges.
	for i := 1; i <= 100; i++ {
		if answerNudgeEvery(i, 0) {
			t.Fatalf("unexpected nudge at step %d when disabled", i)
		}
	}
	// Opt-in NudgeEvery > 0 fires at multiples of every.
	var got []int
	for i := 1; i <= 60; i++ {
		if answerNudgeEvery(i, 20) {
			got = append(got, i)
		}
	}
	if fmt.Sprint(got) != "[20 40 60]" {
		t.Fatalf("nudges at %v, want [20 40 60]", got)
	}
}

func TestSpeedLimitAndThrottled(t *testing.T) {
	out := "Note: No thermal warning level has been recorded\n\tCPU_Scheduler_Limit \t= 100\n\tCPU_Available_CPUs \t= 12\n\tCPU_Speed_Limit \t= 20\n"
	if v := speedLimit(out); v != 20 {
		t.Fatalf("speedLimit = %d, want 20", v)
	}
	if speedLimit("no such line") != 0 {
		t.Fatal("want 0 when pmset says nothing")
	}
	if (NodeInfo{Name: "mb", SpeedLimit: 20}).throttled() == "" {
		t.Fatal("20% should count as throttled")
	}
	if (NodeInfo{Name: "mb", SpeedLimit: 100}).throttled() != "" || (NodeInfo{}).throttled() != "" {
		t.Fatal("full speed or unknown should not count")
	}
}
