package main

import (
	"context"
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
