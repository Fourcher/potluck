package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A crew member asked about a project explores it with the reading tools and only its
// answer reaches the task: the code it read stays out of the task's memory.
func TestDelegateExploresWithTools(t *testing.T) {
	root := t.TempDir()
	code := "package x\n\n// get reads one value.\nfunc get(m map[string]int, k string) int {\n\treturn m[k] // SECRET-BODY\n}\n"
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}
	surveyOn = false
	defer func() { surveyOn = true }()
	f, st := withFakeModel(t,
		`call:delegate:{"member":"lab","task":"Where is get defined and what does it do?"}`,
		`call:find_definition:{"name":"get"}`,
		"text:get is defined in a.go at line 4; it returns m[k].",
		"text:The helper found it.",
	)
	st.host.crew = map[string]*CrewMember{"lab": {Name: "lab", Phase: "running", Ctx: 8192}}
	s := st.create(&ProjectRef{Root: root, Name: "x"}, Policy{Files: "read"})
	_ = st.send(s, "Explain get")
	waitStatus(t, s, "idle", "error")
	res := lastTool(s)
	if res.Name != "delegate" || !strings.Contains(res.Content, "lab answered (after 2 steps") || !strings.Contains(res.Content, "line 4") {
		t.Fatalf("delegate result: %+v", res)
	}
	s.mu.Lock()
	for _, m := range s.Messages {
		if strings.Contains(m.Content, "SECRET-BODY") {
			t.Fatal("the code the helper read reached the task's memory")
		}
	}
	s.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	// The helper's own conversation: its instructions, and the code it read.
	helper := f.seen[2]
	if sys, _ := helper[0]["content"].(string); sys != exploreInstructions {
		t.Fatalf("the helper's instructions: %v", helper[0])
	}
	found := false
	for _, m := range helper {
		if c, _ := m["content"].(string); strings.Contains(c, "SECRET-BODY") {
			found = true
		}
	}
	if !found {
		t.Fatal("the helper never saw the code it looked up")
	}
}

func TestExploreToolsOnlyRead(t *testing.T) {
	for _, tl := range exploreToolSpecs() {
		switch tl.Function.Name {
		case "edit_file", "write_file", "run_command", "verdict", "delegate":
			t.Fatalf("a helper has %s", tl.Function.Name)
		}
	}
}

func TestPlanSurvivesSummary(t *testing.T) {
	p := []PlanStep{{Step: "read the config code", Done: true}, {Step: "add the setting"}}
	got := planText(p)
	if !strings.Contains(got, "[x] read the config code") || !strings.Contains(got, "[ ] add the setting") {
		t.Fatalf("plan text: %q", got)
	}
	_, st := withFakeModel(t)
	s := st.create(nil, Policy{})
	if out, err := st.updatePlan(s, `{"steps":[{"step":"a","done":true},{"step":"b"}]}`); err != nil || !strings.Contains(out, "1 of 2") {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := st.updatePlan(s, `{"steps":[]}`); err == nil {
		t.Fatal("an empty plan was taken")
	}
}

func TestReadLimitFollowsMemory(t *testing.T) {
	for ctx, want := range map[int]int{4096: 200, 16384: 655, 32768: 1310, 131072: 5242, 262144: 10485} {
		if got := readLimit(ctx); got != want {
			t.Errorf("readLimit(%d) = %d, want %d", ctx, got, want)
		}
	}
}
