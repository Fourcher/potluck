package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// HTTP for agent sessions, on the chat address. Only this computer's own chat page (and,
// through phone.go, paired phones) may use them.
//
//	GET  /potluck/sessions                    list (newest first, without messages)
//	POST /potluck/sessions                    {project:{root,name}, policy, text} -> new session, started
//	GET  /potluck/sessions/<id>               one session with its messages
//	POST /potluck/sessions/<id>/message       {text}
//	POST /potluck/sessions/<id>/answer        {question, answer}  answer: yes | no | always | own words
//	POST /potluck/sessions/<id>/stop
//	POST /potluck/sessions/<id>/policy        {policy}
//	POST /potluck/sessions/<id>/forget-grants  give back what was kept for its project
//	POST /potluck/sessions/<id>/delete
//	GET  /potluck/sessions/<id>/events        server-sent events (SEvent)
//	GET  /potluck/questions                   every open question, for phones and alerts

type sessionSummary struct {
	ID       string      `json:"id"`
	Title    string      `json:"title"`
	Project  *ProjectRef `json:"project,omitempty"`
	Status   string      `json:"status"`
	Error    string      `json:"error,omitempty"`
	Updated  time.Time   `json:"updated"`
	Question *Question   `json:"question,omitempty"`
	Steps    int         `json:"steps"`
}

func (st *sessionStore) handle(w http.ResponseWriter, r *http.Request, mutate bool) {
	if r.Method != http.MethodGet && (!mutate || r.Header.Get("X-Potluck") != "1" || !sameOrigin(r)) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "send X-Potluck: 1 from this computer"})
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/potluck/")
	if path == "questions" {
		writeJSON(w, map[string]any{"questions": st.questions()})
		return
	}
	parts := strings.Split(strings.TrimPrefix(path, "sessions"), "/")
	if len(parts) > 0 && parts[0] == "" {
		parts = parts[1:]
	}
	if len(parts) == 0 || parts[0] == "" {
		if r.Method == http.MethodGet {
			st.mu.Lock()
			out := make([]sessionSummary, 0, len(st.sessions))
			for _, s := range st.sessions {
				s.mu.Lock()
				out = append(out, sessionSummary{s.ID, s.Title, s.Project, s.Status, s.Error, s.Updated, s.Question, s.Steps})
				s.mu.Unlock()
			}
			st.mu.Unlock()
			sort.Slice(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
			writeJSON(w, map[string]any{"sessions": out})
			return
		}
		var in struct {
			Project *ProjectRef `json:"project"`
			Policy  Policy      `json:"policy"`
			Text    string      `json:"text"`
			Images  []string    `json:"images,omitempty"`
			Kind    string      `json:"kind"` // "helper": the Potluck helper
			Mode    string      `json:"mode"` // "review": a code review (review.go)
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&in); err != nil {
			fail(w, err)
			return
		}
		if in.Project != nil {
			if _, err := projectInfo(st.host.a.dir, in.Project.Root); err != nil {
				fail(w, err)
				return
			}
		}
		if in.Kind == "helper" {
			in.Project = nil
			st.host.EnsureHelper()
		}
		if in.Mode != "" && (in.Mode != "review" || in.Project == nil) {
			fail(w, errors.New("a review needs a project folder"))
			return
		}
		s := st.create(in.Project, in.Policy)
		if in.Mode == "review" {
			s.mu.Lock()
			s.Mode = "review"
			if s.Policy.Files == "edit" {
				s.Policy.Files = "read" // a review changes nothing
			}
			s.mu.Unlock()
		}
		if in.Kind == "helper" {
			s.mu.Lock()
			s.Kind, s.Title = "helper", "Potluck helper"
			s.mu.Unlock()
		}
		if in.Mode == "review" || in.Kind == "helper" {
			st.save(s)
		}
		if strings.TrimSpace(in.Text) != "" || len(in.Images) > 0 {
			if err := st.sendWithImages(s, in.Text, in.Images); err != nil {
				fail(w, err)
				return
			}
		}
		s.mu.Lock()
		b, _ := json.Marshal(s)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(append(b, '\n'))
		return
	}
	s := st.get(parts[0])
	if s == nil {
		http.NotFound(w, r)
		return
	}
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}
	var in struct {
		Text     string   `json:"text"`
		Images   []string `json:"images,omitempty"`
		Question string   `json:"question"`
		Answer   string   `json:"answer"`
		Policy   Policy   `json:"policy"`
		Path     string   `json:"path"` // revert: one file ("" = all)
	}
	// Only reading the task and following it may be a GET: every action changes something,
	// so it must come as a POST, which carries the chat page's header check above.
	if action != "" && action != "events" && action != "changes" && r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "send this as a POST"})
		return
	}
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&in); err != nil && (action == "message" || action == "answer" || action == "policy") {
			fail(w, errors.New("could not read the request: "+err.Error()))
			return
		}
	}
	var err error
	switch {
	case action == "" && r.Method == http.MethodGet:
		s.mu.Lock()
		b, _ := json.Marshal(s)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
		return
	case action == "events":
		st.events(w, r, s)
		return
	case action == "changes" && r.Method == http.MethodGet:
		ch, err := st.changes(s)
		if err != nil {
			fail(w, err)
			return
		}
		if ch == nil {
			ch = []TaskChange{}
		}
		s.mu.Lock()
		gitted := s.GitBase != ""
		s.mu.Unlock()
		note := "Changes this task made with its file tools. Changes made by commands it ran (builds, scripts) are not kept here."
		if gitted {
			note = "Everything that differs from where the task started (git), however it was changed. Undo puts files back as they were then; commits it made stay."
		}
		writeJSON(w, map[string]any{"changes": ch, "note": note})
		return
	case action == "revert":
		n, err := st.revert(s, in.Path)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "files": n})
		return
	case action == "message":
		err = st.sendWithImages(s, in.Text, in.Images)
	case action == "answer":
		err = st.answer(s, in.Question, in.Answer)
	case action == "stop":
		st.stop(s)
	case action == "policy":
		s.mu.Lock()
		if s.Mode == "review" {
			if in.Policy.Files == "edit" {
				in.Policy.Files = "read"
			}
			in.Policy.All = false
		}
		s.Policy = in.Policy
		s.mu.Unlock()
		st.save(s)
	case action == "forget-grants":
		s.mu.Lock()
		s.Grants = Grants{}
		p := s.Project
		s.mu.Unlock()
		if p != nil {
			st.keepGrants(p.Root, nil)
		}
		st.save(s)
	case action == "delete":
		st.stop(s)
		s.mu.Lock()
		runDone := s.runDone
		s.mu.Unlock()
		if runDone != nil {
			select {
			case <-runDone:
			case <-time.After(10 * time.Second):
			}
		}
		st.mu.Lock()
		delete(st.sessions, s.ID)
		st.mu.Unlock()
		s.saveMu.Lock()
		s.deleted = true // the run still ending saves nothing more
		err = removeFile(st.dir, s.ID+".json")
		_ = os.RemoveAll(filepath.Join(st.dir, s.ID+"-output")) // its saved long results
		_ = os.RemoveAll(st.backupDir(s))                       // and the files it kept for undo
		st.removeSlotFile(s)                                    // and its saved SSD KV slot cache
		s.mu.Lock()
		gitBase, proj := s.GitBase, s.Project
		s.mu.Unlock()
		if gitBase != "" && proj != nil {
			gitForget(proj.Root, s.ID) // and its git starting point
		}
		s.saveMu.Unlock()
	default:
		err = errors.New("unknown action")
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// events streams a session's progress as server-sent events until the client goes away.
func (st *sessionStore) events(w http.ResponseWriter, r *http.Request, s *Session) {
	fl, ok := w.(http.Flusher)
	if !ok {
		fail(w, errors.New("streaming is not available"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	ch := make(chan SEvent, 256)
	s.mu.Lock()
	s.subs[ch] = true
	status, errText, q := s.Status, s.Error, s.Question
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}()
	send := func(ev SEvent) bool {
		b, _ := json.Marshal(ev)
		if _, err := w.Write(append(append([]byte("data: "), b...), '\n', '\n')); err != nil {
			return false
		}
		fl.Flush()
		return true
	}
	send(SEvent{Type: "status", Status: status, Error: errText})
	if q != nil {
		send(SEvent{Type: "question", Question: q})
	}
	tick := time.NewTicker(25 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			if !send(ev) {
				return
			}
		case <-tick.C: // keep the connection open through proxies and idle timers
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			fl.Flush()
		}
	}
}
