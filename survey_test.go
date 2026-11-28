package main

import (
	"context"
	"testing"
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
