package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

// App ties the pieces together on one computer.
type App struct {
	mu     sync.RWMutex
	dir    string
	id     *Identity
	cfg    *ConfigStore
	agent  *Agent
	host   *Host
	helper *Helper
	token  *JoinToken

	fwMu    sync.Mutex
	fwAt    time.Time
	fwState string
}

func (app *App) getHost() *Host {
	app.mu.RLock()
	defer app.mu.RUnlock()
	return app.host
}

func (app *App) getHelper() *Helper {
	app.mu.RLock()
	defer app.mu.RUnlock()
	return app.helper
}

// setRole turns this computer into the main computer or a helper. It can be called once.
func (app *App) setRole(role string) error {
	if role == "reset" {
		// Changing this computer's job: forget the one chosen, so the next start asks again.
		// The running job cannot be swapped in place (its servers and model are in use).
		app.cfg.Update(func(c *Config) { c.Role, c.Single = "", false })
		return nil
	}
	app.mu.Lock()
	defer app.mu.Unlock()
	if app.host != nil || app.helper != nil {
		return errors.New("this computer already has a job. To change it, use Change this computer's job, then quit Potluck and open it again")
	}
	switch role {
	case "single":
		// One computer does everything: it runs the models itself, with all it can spare,
		// and lets go of a model's memory after half an hour unused.
		app.cfg.Update(func(c *Config) {
			c.Limits = defaultLimits(true)
			c.Limits.Enabled, c.Limits.Pedal = true, 100
			c.Single = true
			if c.IdleUnload == 0 {
				c.IdleUnload = 30
			}
		})
		role = "main"
		fallthrough
	case "main":
		if app.cfg.Get().Limits == (Limits{}) {
			app.cfg.Update(func(c *Config) { c.Limits = defaultLimits(true) })
		}
		h := newHost(app.agent, app.id, app.cfg)
		if err := h.Run(); err != nil {
			return err
		}
		app.host = h
	case "helper":
		if app.cfg.Get().Limits == (Limits{}) {
			app.cfg.Update(func(c *Config) { c.Limits = defaultLimits(false) })
		}
		app.helper = newHelper(app.agent, app.id, app.cfg, app.token)
		go app.helper.Run()
	default:
		return errors.New("unknown role")
	}
	app.cfg.Update(func(c *Config) { c.Role = role })
	return nil
}

func writeJSON(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Potluck could not write its answer: " + err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(append(b, '\n'))
}

func fail(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

// serveUI runs the control panel. It listens on this computer only.
func (app *App) serveUI() error {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	static := http.FileServer(http.FS(sub))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check for a newer page each time, so an upgrade is never mixed with old scripts.
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		static.ServeHTTP(w, r)
	}))

	api := func(path string, fn func(r *http.Request) (any, error)) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if !panelAllowed(r) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			out, err := fn(r)
			if err != nil {
				fail(w, err)
				return
			}
			if out == nil {
				out = map[string]bool{"ok": true}
			}
			writeJSON(w, out)
		})
	}
	apiPost := func(path string, fn func(r *http.Request) (any, error)) {
		api(path, func(r *http.Request) (any, error) {
			if r.Method != http.MethodPost {
				return nil, errors.New("send this as a POST")
			}
			return fn(r)
		})
	}
	body := func(r *http.Request, v any) error {
		return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(v)
	}
	needMain := func() (*Host, error) {
		h := app.getHost()
		if h == nil {
			return nil, errors.New("this is not the main computer")
		}
		return h, nil
	}

	api("/api/state", func(r *http.Request) (any, error) { return app.state(), nil })

	apiPost("/api/role", func(r *http.Request) (any, error) {
		var in struct{ Role string }
		if err := body(r, &in); err != nil {
			return nil, err
		}
		return nil, app.setRole(in.Role)
	})

	api("/api/node", func(r *http.Request) (any, error) {
		var in struct {
			ID     string `json:"id"`
			Limits Limits `json:"limits"`
			Name   string `json:"name"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		req := map[string]any{"limits": in.Limits, "name": in.Name}
		if app.host != nil {
			var info NodeInfo
			if err := app.host.call(in.ID, "set_limits", req, &info, 20*time.Second); err != nil {
				return nil, err
			}
			app.host.mu.Lock()
			if n := app.host.nodes[in.ID]; n != nil {
				oldL, newL := n.Info.Limits, info.Limits
				if n.Role != "" && (oldL.Pedal != newL.Pedal || oldL.FullMemory != newL.FullMemory || oldL.ReserveMiB != newL.ReserveMiB) {
					app.host.stale = true // memory limits moved under a running model
				}
				info.ID = in.ID
				n.Info = info
			}
			app.host.mu.Unlock()
			if in.Name != "" && in.ID != app.id.FP {
				app.cfg.Update(func(c *Config) { c.Trusted[in.ID] = in.Name })
			}
			return nil, nil
		}
		raw, _ := json.Marshal(req)
		_, err := app.agent.Handle("set_limits", raw)
		return nil, err
	})

	api("/api/pending", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		var in struct {
			ID      string `json:"id"`
			Approve bool   `json:"approve"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		h.mu.Lock()
		p := h.pending[in.ID]
		h.mu.Unlock()
		if p == nil {
			return nil, errors.New("that request is gone")
		}
		select {
		case p.decide <- in.Approve:
		default:
		}
		return nil, nil
	})

	api("/api/forget", func(r *http.Request) (any, error) {
		var in struct {
			ID string `json:"id"`
		}
		_ = body(r, &in)
		if app.helper != nil {
			app.helper.Forget()
			return nil, nil
		}
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		if in.ID == app.id.FP {
			return nil, errors.New("the main computer cannot be removed")
		}
		app.cfg.Update(func(c *Config) { delete(c.Trusted, in.ID) })
		h.mu.Lock()
		if n := h.nodes[in.ID]; n != nil {
			if n.peer != nil {
				n.peer.Close()
			}
			delete(h.nodes, in.ID)
		}
		h.mu.Unlock()
		return nil, nil
	})

	api("/api/manual", func(r *http.Request) (any, error) {
		var in struct{ Addr string }
		if err := body(r, &in); err != nil {
			return nil, err
		}
		if app.helper == nil {
			return nil, errors.New("only helpers connect to a main computer")
		}
		app.helper.SetManual(in.Addr)
		return nil, nil
	})

	api("/api/head", func(r *http.Request) (any, error) {
		if _, err := needMain(); err != nil {
			return nil, err
		}
		var in struct{ ID string }
		if err := body(r, &in); err != nil {
			return nil, err
		}
		app.cfg.Update(func(c *Config) { c.HeadChoice = in.ID })
		return nil, nil
	})

	api("/api/store", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		return h.storeSearchCtx(r.Context(), r.URL.Query().Get("source"), r.URL.Query().Get("q"))
	})

	api("/api/lists", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		return h.catalog().Lists, nil
	})

	api("/api/files", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		files, err := hfFiles(r.URL.Query().Get("repo"))
		if err != nil {
			return nil, errors.New("could not list that model's files on Hugging Face")
		}
		h.judge(files)
		return files, nil
	})

	api("/api/plan", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		var m ModelRef
		if err := body(r, &m); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		if err := resolveModel(ctx, &m); err != nil {
			return nil, err
		}
		info, err := h.modelInfo(ctx, &m)
		if err != nil {
			return nil, errors.New("could not read that model: " + err.Error())
		}
		if m.Vision != nil {
			info.OtherBytes += m.Vision.Size
		}
		info.PlanCtx = 8192 // the set-up sheet's usual choice; the start plans for the size picked
		if c, err := strconv.Atoi(r.URL.Query().Get("ctx")); err == nil && c > 0 {
			info.PlanCtx = c
		}
		info.WorkSeen = h.cfg.Get().WorkSeen[workKey(m.File, info.PlanCtx)]
		// Two ways to run it: pooled across the computers, and (when one computer is close
		// to big enough) on that computer alone with its disk covering the difference.
		// A third, for the model families InferSSD knows: one computer streaming the experts
		// from its disk, which reaches much bigger models than either of the others.
		return map[string]any{"model": m, "info": info, "plan": h.planFor(info, "", m.Node), "solo": h.bestSolo(info, m.Node), "stream": h.bestStream(info, m.Node), "magnitude": h.bestMagnitude(info, m.Node), "mlx": h.bestMLX(info, m.Node)}, nil
	})

	api("/api/start", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		var in struct {
			ModelRef
			Ctx  int    `json:"ctx"`
			Solo string `json:"solo"` // run on this one computer alone
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		h.mu.Lock()
		h.paused, h.pauseWhy = nil, ""
		h.mu.Unlock()
		return nil, h.Start(in.ModelRef, in.Ctx, in.Solo)
	})

	// One button from "installed" to "chatting": the recommended model, in the size that suits
	// these computers, downloaded and started.
	api("/api/quickstart", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		if r.Method == http.MethodGet {
			// What the one-click start would run, shown before anything is downloaded.
			return h.quickChoice(ctx)
		}
		m, err := h.QuickStart(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"title": m.Title, "file": m.File, "size": m.Size}, nil
	})

	// The person's other AI setups (LM Studio, Ollama, a router…): list, find, add, remove.
	api("/api/connections", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		if r.Method == http.MethodGet {
			var list []map[string]any
			for _, c := range app.cfg.Get().Connections {
				ms, err := connList(c, false)
				e := ""
				if err != nil {
					e = err.Error()
				}
				list = append(list, map[string]any{"id": c.ID, "name": c.Name, "baseURL": c.BaseURL, "hasKey": c.Key != "", "models": ms, "error": e})
			}
			return map[string]any{"connections": list, "found": h.FoundConnections()}, nil
		}
		var in struct {
			Action, ID, Name, BaseURL, Key string
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		switch in.Action {
		case "add":
			c, err := h.AddConnection(in.Name, in.BaseURL, in.Key)
			if err != nil {
				return nil, err
			}
			return map[string]string{"id": c.ID, "name": c.Name}, nil
		case "remove":
			h.RemoveConnection(in.ID)
			return map[string]bool{"ok": true}, nil
		}
		return nil, errors.New("unknown action")
	})

	// The Potluck helper's own model: where it runs and whether it is ready; start or stop it.
	api("/api/helper", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		if r.Method == http.MethodPost {
			var in struct{ Action string }
			if err := body(r, &in); err != nil {
				return nil, err
			}
			switch in.Action {
			case "start":
				h.EnsureHelper()
			case "stop":
				h.StopHelper()
			}
		}
		return h.HelperStatus(), nil
	})

	// "Ask Potluck" in the control panel (the Windows and Linux apps): a helper conversation.
	// GET ?id= reads it; POST {text, id?} sends a message (a new conversation without id);
	// POST {id, question, answer} answers its question; POST {id, stop: true} ends it.
	api("/api/ask", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		st := h.sessionStore()
		if r.Method == http.MethodGet {
			s := st.get(r.URL.Query().Get("id"))
			if s == nil {
				return nil, errors.New("no such conversation")
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.Kind != "helper" {
				return nil, errors.New("no such conversation")
			}
			return map[string]any{"id": s.ID, "status": s.Status, "error": s.Error, "messages": s.Messages, "question": s.Question, "helper": h.HelperStatus()}, nil
		}
		var in struct {
			ID, Text, Question, Answer string
			Stop                       bool
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		var s *Session
		if in.ID != "" {
			s = st.get(in.ID)
			if s == nil {
				return nil, errors.New("no such conversation")
			}
			s.mu.Lock()
			isHelper := s.Kind == "helper"
			s.mu.Unlock()
			if !isHelper {
				return nil, errors.New("no such conversation")
			}
		}
		switch {
		case s != nil && in.Stop:
			st.stop(s)
		case s != nil && in.Question != "":
			err = st.answer(s, in.Question, in.Answer)
		case strings.TrimSpace(in.Text) != "":
			if s == nil {
				h.EnsureHelper()
				s = st.create(nil, Policy{})
				s.mu.Lock()
				s.Kind, s.Title = "helper", "Potluck helper"
				s.mu.Unlock()
			}
			err = st.send(s, in.Text)
		default:
			return nil, errors.New("nothing to send")
		}
		if err != nil {
			return nil, err
		}
		return map[string]string{"id": s.ID}, nil
	})

	// The crew: extra models, each on one computer (crew.go).
	// POST {action: "start", node, repo, file, ctx, name} (repo empty: a file already on that
	// computer) or {action: "stop", name}.
	api("/api/crew", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		if r.Method == http.MethodPost {
			var in struct {
				Action, Name, Node, Repo, File string
				Ctx                            int
			}
			if err := body(r, &in); err != nil {
				return nil, err
			}
			switch in.Action {
			case "start":
				m := ModelRef{Source: "hf", Repo: in.Repo, File: in.File}
				if in.Repo == "" {
					m = ModelRef{Source: "local", File: in.File, Node: in.Node}
				}
				name, err := h.StartCrew(in.Name, in.Node, m, in.Ctx)
				if err != nil {
					return nil, err
				}
				return map[string]string{"name": name}, nil
			case "stop":
				if err := h.StopCrew(in.Name); err != nil {
					return nil, err
				}
			default:
				return nil, errors.New("unknown action")
			}
		}
		return map[string]any{"crew": h.CrewList()}, nil
	})

	api("/api/discover", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		var in struct {
			Deep bool `json:"deep"`
		}
		_ = body(r, &in)
		return h.Discover(in.Deep)
	})

	api("/api/use_found", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		var in struct {
			Path string `json:"path"`
			Run  bool   `json:"run"`
			Ctx  int    `json:"ctx"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		file, err := h.UseFound(in.Path, in.Run, in.Ctx)
		return map[string]string{"file": file}, err
	})

	api("/api/aiprompt", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		return map[string]string{"text": aiMemory(), "guide": h.aiGuide(true, false)}, nil
	})

	// Bringing an existing AI setup over (continuity.go). Works on any role: it only reads
	// this computer's own files and writes into Potluck's data folder.
	var contScan []*contFound
	var contMu sync.Mutex
	api("/api/continuity", func(r *http.Request) (any, error) {
		home, _ := os.UserHomeDir()
		if r.Method == http.MethodGet {
			return map[string]any{"have": loadContContext(app.dir), "prompt": continuityPrompt(), "folders": suggestFolders(app.dir, home)}, nil
		}
		var in struct {
			Action  string   `json:"action"` // scan | import | bundle | forget
			Folders []string `json:"folders"`
			IDs     []string `json:"ids"`
			Text    string   `json:"text"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		contMu.Lock()
		defer contMu.Unlock()
		switch in.Action {
		case "scan":
			contScan = scanContinuity(home, in.Folders)
			var out []ContSource
			for _, c := range contScan {
				out = append(out, c.count())
			}
			return map[string]any{"found": out}, nil
		case "import":
			want := map[string]bool{}
			for _, id := range in.IDs {
				want[id] = true
			}
			var pick []*contFound
			for _, c := range contScan {
				if want[c.src.ID] {
					pick = append(pick, c)
				}
			}
			if len(pick) == 0 {
				return nil, errors.New("nothing chosen to import: look for your setup first")
			}
			src, err := saveContinuity(app.dir, pick)
			return map[string]any{"sources": src}, err
		case "bundle":
			c, err := bundleFound([]byte(in.Text))
			if err != nil {
				return nil, err
			}
			src, err := saveContinuity(app.dir, []*contFound{c})
			return map[string]any{"sources": src}, err
		case "forget":
			return map[string]bool{"ok": true}, os.RemoveAll(contDir(app.dir))
		}
		return nil, errors.New("unknown action")
	})

	api("/api/phones", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		if r.Method == http.MethodGet {
			c := h.cfg.Get()
			h.mu.Lock()
			perr, testAns := h.pushErr, h.pushTestAnswer
			h.mu.Unlock()
			push := map[string]any{"set": c.Push != nil && c.Push.KeyPath != "", "error": perr, "testAnswer": testAns}
			if c.Push != nil {
				push["keyID"], push["teamID"], push["keyPath"] = c.Push.KeyID, c.Push.TeamID, c.Push.KeyPath
			}
			return map[string]any{"phones": h.Phones(), "push": push}, nil
		}
		var in struct {
			Action    string `json:"action"` // pair | stop | forget | access | rename | push | test
			ID        string `json:"id"`
			Name      string `json:"name"`
			FullOwner bool   `json:"fullOwner"`
			PushConfig
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		switch in.Action {
		case "push": // the developer account's push key, for alerts with answer buttons
			pc := in.PushConfig
			if pc.KeyPath == "" {
				h.cfg.Update(func(c *Config) { c.Push = nil })
				return map[string]bool{"ok": true}, nil
			}
			if pc.Topic == "" {
				pc.Topic = "io.github.fourcher.potluck"
			}
			if _, err := apnsToken(pc); err != nil {
				return nil, err
			}
			h.cfg.Update(func(c *Config) { c.Push = &pc })
			return map[string]bool{"ok": true}, nil
		case "test": // a Yes/No/Reply alert to every phone, answered back to the panel
			if err := h.PushTest(); err != nil {
				return nil, err
			}
			return map[string]bool{"ok": true}, nil
		case "pair":
			return h.PairingCode()
		case "stop":
			h.StopPairing()
		case "forget":
			h.ForgetPhone(in.ID)
		case "access":
			if err := h.SetPhoneAccess(in.ID, in.FullOwner); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "fullOwner": in.FullOwner}, nil
		case "rename":
			if err := h.RenamePhone(in.ID, in.Name); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "name": strings.TrimSpace(in.Name)}, nil
		default:
			return nil, errors.New("unknown action")
		}
		return nil, nil
	})

	api("/api/local", func(r *http.Request) (any, error) {
		// Settings for using Potluck on this computer: engine, model folders, idle unload,
		// one-computer mode, and where agent commands start.
		var in struct {
			EnginePath      *string   `json:"enginePath"`
			MagnitudePath   *string   `json:"magnitudePath"`
			MLXPath         *string   `json:"mlxPath"`
			SkyfallPath     *string   `json:"skyfallPath"`
			ModelDirs       *[]string `json:"modelDirs"`
			IdleUnload      *int      `json:"idleUnload"`
			Single          *bool     `json:"single"`
			AgentDir        *string   `json:"agentDir"`
			HFKey           *string   `json:"hfKey"`
			HFOAuthClientID *string   `json:"hfOAuthClientID"`
			MaxSteps        *int      `json:"maxSteps"`
			ThinkBudget     *int      `json:"thinkBudget"`
			IgnoreThermal   *bool     `json:"ignoreThermal"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		if in.EnginePath != nil && *in.EnginePath != "" && *in.EnginePath != "potluck" {
			if st, err := os.Stat(*in.EnginePath); err != nil || st.IsDir() {
				return nil, errors.New("there is no program at " + *in.EnginePath)
			}
		}
		if in.MagnitudePath != nil && strings.TrimSpace(*in.MagnitudePath) != "" {
			if st, err := os.Stat(strings.TrimSpace(*in.MagnitudePath)); err != nil || st.IsDir() {
				return nil, errors.New("there is no Magnitude program at " + strings.TrimSpace(*in.MagnitudePath))
			}
		}
		if in.MLXPath != nil && strings.TrimSpace(*in.MLXPath) != "" {
			if st, err := os.Stat(strings.TrimSpace(*in.MLXPath)); err != nil || st.IsDir() {
				return nil, errors.New("there is no MLX server program at " + strings.TrimSpace(*in.MLXPath))
			}
		}
		if in.SkyfallPath != nil && strings.TrimSpace(*in.SkyfallPath) != "" {
			if skyfallExecutableFrom(*in.SkyfallPath) == "" {
				return nil, errors.New("there is no Skyfall app or executable at " + strings.TrimSpace(*in.SkyfallPath))
			}
		}
		if in.AgentDir != nil && *in.AgentDir != "" {
			if st, err := os.Stat(*in.AgentDir); err != nil || !st.IsDir() {
				return nil, errors.New("there is no folder at " + *in.AgentDir)
			}
		}
		app.cfg.Update(func(c *Config) {
			if in.EnginePath != nil {
				c.EnginePath = *in.EnginePath
			}
			if in.MagnitudePath != nil {
				c.MagnitudePath = strings.TrimSpace(*in.MagnitudePath)
			}
			if in.MLXPath != nil {
				c.MLXPath = strings.TrimSpace(*in.MLXPath)
			}
			if in.SkyfallPath != nil {
				c.SkyfallPath = strings.TrimSpace(*in.SkyfallPath)
			}
			if in.ModelDirs != nil {
				c.ModelDirs = *in.ModelDirs
			}
			if in.IdleUnload != nil && *in.IdleUnload >= 0 {
				c.IdleUnload = *in.IdleUnload
			}
			if in.AgentDir != nil {
				c.AgentDir = *in.AgentDir
			}
			if in.HFKey != nil {
				c.HFKey = strings.TrimSpace(*in.HFKey)
				setHFKey(c.HFKey)
			}
			if in.HFOAuthClientID != nil {
				c.HFOAuthClientID = strings.TrimSpace(*in.HFOAuthClientID)
			}
			if in.MaxSteps != nil {
				c.MaxSteps = *in.MaxSteps
			}
			if in.ThinkBudget != nil && *in.ThinkBudget >= 0 {
				c.ThinkBudget = *in.ThinkBudget
				setThinkBackstop(c.ThinkBudget)
			}
			if in.IgnoreThermal != nil {
				c.IgnoreThermal = *in.IgnoreThermal
			}
			if in.Single != nil {
				c.Single = *in.Single
				if c.Single {
					c.Limits.Enabled = true
					if c.Limits.Pedal <= 50 { // the main computer's default share (50%) is not "all it can spare"
						c.Limits.Pedal = 100
					}
				}
			}
		})
		if app.host != nil && (in.Single != nil || in.MagnitudePath != nil || in.MLXPath != nil) {
			app.host.refreshNode(app.id.FP)
		}
		app.agent.mu.Lock()
		app.agent.engineChoiceAt = time.Time{}
		app.agent.mu.Unlock()
		return nil, nil
	})

	// Skyfall local macOS computer-use status & on-demand launcher (skyfall.go).
	api("/api/skyfall", func(r *http.Request) (any, error) {
		cfg := app.cfg.Get()
		st := detectSkyfall(cfg.SkyfallPath)
		if r.Method == http.MethodPost {
			var in struct {
				Action string `json:"action"` // status | open | test
			}
			if err := body(r, &in); err != nil {
				return nil, err
			}
			switch in.Action {
			case "", "status":
				return st, nil
			case "open":
				if st.AppPath == "" {
					return nil, errors.New("Skyfall.app is not installed on this Mac")
				}
				target := st.AppPath
				if idx := strings.Index(target, ".app/"); idx > 0 {
					target = target[:idx+4]
				}
				if err := exec.Command("open", "-g", target).Start(); err != nil {
					return nil, err
				}
				return detectSkyfall(cfg.SkyfallPath), nil
			case "test":
				txt, _, err := skyfallTool(r.Context(), app.dir, cfg.SkyfallPath, "panel-test", "mac_look", map[string]any{})
				if err != nil {
					return nil, err
				}
				return map[string]any{"status": st, "preview": trimTo(txt, 1500)}, nil
			default:
				return nil, errors.New("unknown action")
			}
		}
		return st, nil
	})

	// Clear or inspect memory guard ceilings (hostguard.go).
	api("/api/ceilings", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		if r.Method == http.MethodGet {
			return map[string]any{"ceilings": h.cfg.Get().Ceilings}, nil
		}
		var in struct {
			Action string `json:"action"` // clear
			ID     string `json:"id"`     // empty = clear all
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		if in.Action == "" || in.Action == "clear" {
			h.ClearCeilings(in.ID)
			return map[string]bool{"ok": true}, nil
		}
		return nil, errors.New("unknown action")
	})

	// PirateFace magnet / torrent download with optional SHA-256 verification (store.go).
	api("/api/pirate/download", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		if r.Method == http.MethodGet {
			return map[string]any{"downloads": h.Downloads()}, nil
		}
		var in struct {
			Action string `json:"action"` // "" (start) | cancel
			ID     string `json:"id"`
			Magnet string `json:"magnet"`
			Repo   string `json:"repo"`
			SHA256 string `json:"sha256"`
			Sync   bool   `json:"sync"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		if in.Action == "cancel" {
			return map[string]bool{"cancelled": h.CancelDownload(in.ID)}, nil
		}
		if in.Sync {
			return h.StartPirateDownload(r.Context(), in.Magnet, in.Repo, in.SHA256)
		}
		return h.StartPirateDownloadAsync(in.Magnet, in.Repo, in.SHA256)
	})

	// Sign in with Hugging Face (OAuth 2.0 + PKCE S256, hfkey.go).
	api("/api/hf/oauth/status", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"configured":  h.hfOAuthClientID("") != "",
			"hasKey":      h.cfg.Get().HFKey != "",
			"redirectURI": hfOAuthRedirectURI(),
		}, nil
	})

	api("/api/hf/oauth/start", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		var in struct {
			ClientID    string `json:"clientID"`
			RedirectURI string `json:"redirectURI"`
		}
		_ = body(r, &in)
		authURL, state, err := h.StartHFOAuth(in.ClientID, in.RedirectURI)
		if err != nil {
			return nil, err
		}
		redir := in.RedirectURI
		if strings.TrimSpace(redir) == "" {
			redir = hfOAuthRedirectURI()
		}
		return map[string]any{"authURL": authURL, "state": state, "redirectURI": redir}, nil
	})

	api("/api/hf/oauth/exchange", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		var in struct {
			State string `json:"state"`
			Code  string `json:"code"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		return h.CompleteHFOAuth(r.Context(), in.State, in.Code)
	})

	// Browser OAuth redirect target (loopback host + one-time cryptographic state check).
	mux.HandleFunc("/api/hf/oauth/callback", func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h := app.getHost()
		if h == nil {
			http.Error(w, "not the main computer", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if e := r.URL.Query().Get("error"); e != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("<!doctype html><html><body><h2>Hugging Face sign-in cancelled</h2><p>" + htmlEscape(firstNonEmpty(r.URL.Query().Get("error_description"), e)) + "</p></body></html>"))
			return
		}
		res, err := h.CompleteHFOAuth(r.Context(), r.URL.Query().Get("state"), r.URL.Query().Get("code"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("<!doctype html><html><body><h2>Hugging Face sign-in failed</h2><p>" + htmlEscape(err.Error()) + "</p></body></html>"))
			return
		}
		who := ""
		if res.User != "" {
			who = " as " + htmlEscape(res.User)
		}
		_, _ = w.Write([]byte("<!doctype html><html><body><h2>Signed in to Hugging Face" + who + "</h2><p>You can close this window and return to Potluck.</p></body></html>"))
	})

	apiPost("/api/stop", func(r *http.Request) (any, error) {
		var in struct {
			Sync bool `json:"sync"`
		}
		_ = body(r, &in)
		if h := app.getHost(); h != nil {
			h.mu.Lock()
			h.paused, h.pauseWhy = nil, ""
			h.mu.Unlock()
			if in.Sync {
				h.Stop()
			} else {
				go h.Stop()
			}
			return nil, nil
		}
		app.agent.Stop()
		return nil, nil
	})

	apiPost("/api/sleep", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		var in struct {
			Sync bool `json:"sync"`
		}
		_ = body(r, &in)
		if in.Sync {
			return map[string]bool{"slept": h.Sleep()}, nil
		}
		go h.Sleep()
		return map[string]bool{"ok": true}, nil
	})

	apiPost("/api/update_self", func(r *http.Request) (any, error) {
		var in SelfUpdateReq
		_ = body(r, &in)
		return app.agent.selfUpdate(in)
	})

	apiPost("/api/update_node", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		var in struct {
			ID    string `json:"id"`
			All   bool   `json:"all"`
			Force bool   `json:"force"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		var targets []Node
		h.mu.Lock()
		for _, n := range h.nodes {
			if !n.Online || n.IsMain {
				continue
			}
			if in.All || n.Info.ID == in.ID {
				targets = append(targets, *n)
			}
		}
		h.mu.Unlock()
		if len(targets) == 0 {
			return nil, errors.New("no matching online helper to update")
		}
		results := map[string]any{}
		for _, n := range targets {
			ver, dlURL, sha, err := fetchLatestReleaseAsset(r.Context(), n.Info.OS, n.Info.Arch)
			if err != nil {
				results[n.Info.ID] = map[string]any{"name": n.Info.Name, "error": err.Error()}
				continue
			}
			var res SelfUpdateResult
			err = h.call(n.Info.ID, "self_update", SelfUpdateReq{Version: ver, URL: dlURL, SHA256: sha, Force: in.Force}, &res, 5*time.Minute)
			if err != nil {
				results[n.Info.ID] = map[string]any{"name": n.Info.Name, "error": err.Error()}
			} else {
				results[n.Info.ID] = map[string]any{"name": n.Info.Name, "result": res}
			}
		}
		return map[string]any{"results": results}, nil
	})

	api("/api/bench", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		var in struct {
			ID string `json:"id"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		return h.Benchmark(in.ID)
	})

	api("/api/test", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		return nil, h.Test()
	})

	api("/api/kit", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		if r.Method == http.MethodGet {
			return map[string]any{"drives": kitDrives()}, nil
		}
		var in struct{ Path string }
		if err := body(r, &in); err != nil {
			return nil, err
		}
		dir, missing, err := h.MakeKit(in.Path)
		if err != nil {
			return nil, err
		}
		return map[string]any{"dir": dir, "missing": missing}, nil
	})

	api("/api/share", func(r *http.Request) (any, error) {
		h, err := needMain()
		if err != nil {
			return nil, err
		}
		var in struct{ On, Rotate bool }
		if err := body(r, &in); err != nil {
			return nil, err
		}
		if in.Rotate {
			h.RotateShareKey()
		} else {
			app.cfg.Update(func(c *Config) { c.ShareChat = in.On })
		}
		h.applyNetShare()
		return nil, nil
	})

	api("/api/storage", func(r *http.Request) (any, error) {
		if app.host != nil {
			if r.Method == http.MethodGet {
				return app.host.Storage(), nil
			}
			var in struct {
				Node   string `json:"node"`
				Action string `json:"action"` // delete_model | clear_cache | hash_model | prefetch | resume_model | cancel_download
				File   string `json:"file"`
				Repo   string `json:"repo"`
				URL    string `json:"url"`
				ID     string `json:"id"`
			}
			if err := body(r, &in); err != nil {
				return nil, err
			}
			switch in.Action {
			case "hash_model":
				var out map[string]string
				err := app.host.call(in.Node, in.Action, map[string]string{"file": in.File}, &out, 30*time.Minute)
				return out, err
			case "delete_model", "clear_cache":
				var rep StorageReport
				err := app.host.call(in.Node, in.Action, map[string]string{"file": in.File}, &rep, time.Minute)
				return rep, err
			case "prefetch":
				src := "hf"
				if in.URL != "" && in.Repo == "" {
					src = "url"
				}
				return app.host.StartPrefetch(r.Context(), in.Node, ModelRef{Source: src, Repo: in.Repo, File: in.File, URL: in.URL})
			case "resume_model":
				return app.host.ResumeDownload(r.Context(), in.Node, in.File)
			case "cancel_download":
				target := in.ID
				if target == "" && in.Node != "" && in.File != "" {
					target = in.Node + "/" + in.File
				}
				return map[string]bool{"cancelled": app.host.CancelDownload(target)}, nil
			}
			return nil, errors.New("unknown action")
		}
		return map[string]StorageReport{app.id.FP: app.agent.Storage()}, nil
	})

	apiPost("/api/yield", func(r *http.Request) (any, error) {
		var in struct {
			Quit         bool `json:"quit"`
			PauseLending bool `json:"pauseLending"`
		}
		_ = body(r, &in)
		var rep YieldReport
		if h := app.getHost(); h != nil {
			rep = h.Yield(in.PauseLending)
		} else {
			app.agent.Stop()
			app.agent.stopAllAux()
			rep.NodesCleared = []string{app.agent.Info().Name}
		}
		if in.Quit {
			go func() {
				app.agent.Stop()
				app.agent.stopAllAux()
				killAllEngines()
				time.Sleep(300 * time.Millisecond)
				os.Exit(0)
			}()
		}
		return rep, nil
	})

	apiPost("/api/quit", func(r *http.Request) (any, error) {
		go func() {
			if h := app.getHost(); h != nil {
				h.Yield(false)
			}
			app.agent.Stop()
			app.agent.stopAllAux()
			killAllEngines()
			time.Sleep(300 * time.Millisecond)
			os.Exit(0)
		}()
		return nil, nil
	})

	api("/api/autostart", app.autostartAPI)

	apiPost("/api/firewall", func(r *http.Request) (any, error) {
		if _, err := needMain(); err != nil {
			return nil, err
		}
		return nil, allowThroughFirewall()
	})

	api("/api/log", func(r *http.Request) (any, error) {
		var st AgentStatus
		kind := r.URL.Query().Get("kind")
		if app.host != nil {
			id := r.URL.Query().Get("node")
			if id == "" {
				app.host.mu.Lock()
				id = app.host.cluster.Head
				app.host.mu.Unlock()
			}
			if id == "" {
				return map[string]string{"log": "", "headLog": "", "workerLog": ""}, nil
			}
			if err := app.host.call(id, "status", nil, &st, 20*time.Second); err != nil {
				return nil, err
			}
		} else {
			st = app.agent.Status()
		}
		logText := st.HeadLog
		if kind == "worker" || (kind == "" && logText == "" && st.WorkerLog != "") {
			logText = st.WorkerLog
		}
		return map[string]string{"log": logText, "headLog": st.HeadLog, "workerLog": st.WorkerLog}, nil
	})

	srv := &http.Server{Addr: "127.0.0.1:" + strconv.Itoa(portUI), Handler: mux, ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 120 * time.Second}
	return srv.ListenAndServe()
}

// firewall caches the firewall check for a few seconds; it runs a system tool.
func (app *App) firewall() string {
	app.fwMu.Lock()
	defer app.fwMu.Unlock()
	if time.Since(app.fwAt) > 5*time.Second {
		app.fwState, app.fwAt = firewallState(), time.Now()
	}
	return app.fwState
}

// state is everything the control panel shows.
func (app *App) state() map[string]any {
	c := app.cfg.Get()
	out := map[string]any{"version": version, "role": c.Role, "id": app.id.FP}
	h, helper := app.getHost(), app.getHelper()
	if h != nil {
		_ = h.planNodes() // refreshes each node's offer and whether it may work now
		h.mu.Lock()
		nodes := make([]Node, 0, len(h.nodes))
		for _, n := range h.nodes {
			cp := *n
			if len(n.Info.GPUs) > 0 {
				cp.Info.GPUs = append([]GPU(nil), n.Info.GPUs...)
			}
			nodes = append(nodes, cp)
		}
		pend := make([]Pending, 0, len(h.pending))
		for _, p := range h.pending {
			pend = append(pend, *p)
		}
		cl := h.cluster
		if len(cl.Steps) > 0 {
			cl.Steps = append([]Step(nil), cl.Steps...)
		}
		pauseWhy, stale := h.pauseWhy, h.stale && h.cluster.Phase == "running"
		asleep, lastCtx := h.asleep, h.lastCtx
		h.mu.Unlock()
		sort.Slice(nodes, func(i, j int) bool {
			if nodes[i].IsMain != nodes[j].IsMain {
				return nodes[i].IsMain
			}
			return strings.ToLower(nodes[i].Info.Name) < strings.ToLower(nodes[j].Info.Name)
		})
		var total, biggest int64
		for _, n := range nodes {
			total += n.Offer
			if n.Offer > biggest {
				biggest = n.Offer
			}
		}
		ips := localIPs()
		join, shared := "", ""
		if len(ips) > 0 {
			join = "http://" + net.JoinHostPort(ips[0], strconv.Itoa(portJoin))
		}
		var shareURLs []string
		shareKey := ""
		if c.ShareChat {
			shareURLs, shareKey = h.shareURLs(), c.ShareKey
			if len(shareURLs) > 0 {
				shared = shareURLs[0]
			}
		}
		out["main"] = map[string]any{
			"nodes": nodes, "pending": pend, "cluster": cl, "queue": h.modelQueue().Snapshot(), "downloads": h.Downloads(), "joinURL": join, "addrs": ips,
			"headChoice": c.HeadChoice, "chatURL": "http://127.0.0.1:" + strconv.Itoa(portChat),
			"totalOffer": total, "biggestOffer": biggest, "lastModel": c.LastModel, "firewall": app.firewall(), "profiles": c.Profiles, "measured": c.Measured,
			"shareChat": c.ShareChat, "sharedURL": shared, "shareURLs": shareURLs, "shareKey": shareKey, "dataDir": app.dir, "pauseWhy": pauseWhy, "stale": stale,
			"lastCtx": lastCtx, "single": c.Single, "idleUnload": c.IdleUnload, "asleep": asleep, "enginePath": c.EnginePath, "magnitudePath": c.MagnitudePath, "mlxPath": c.MLXPath, "skyfallPath": c.SkyfallPath, "skyfall": detectSkyfall(c.SkyfallPath), "modelDirs": c.ModelDirs, "agentDir": app.agentDir(), "hasHFKey": c.HFKey != "",
			"hfOAuthConfigured": h.hfOAuthClientID("") != "", "hfOAuthClientID": c.HFOAuthClientID, "ceilings": c.Ceilings, "maxSteps": c.MaxSteps, "thinkBudget": c.ThinkBudget, "ignoreThermal": c.IgnoreThermal,
		}
	}
	if helper != nil {
		out["helper"] = map[string]any{"link": helper.State(), "info": app.agent.Info(), "status": app.agent.Status(), "dataDir": app.dir}
	}
	if h == nil && helper == nil {
		out["info"] = app.agent.Info()
		out["hasToken"] = app.token != nil
	}
	return out
}

func isLoopbackHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.Trim(hostport, "[]")
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// panelAllowed: only Potluck's own panel page may call the panel's API. The address must be
// this computer's (blocks a rebound domain name), and every request, reading ones included,
// must carry the X-Potluck header: a web page on another site cannot add it without the
// browser first asking this server, which never agrees. Without it any page the person opens
// could stop, unpair or quit Potluck with a plain link or image (several actions need no body).
func panelAllowed(r *http.Request) bool {
	if !isLoopbackHost(r.Host) {
		return false
	}
	if o := r.Header.Get("Origin"); o != "" {
		if !isLoopbackHost(strings.TrimPrefix(strings.TrimPrefix(o, "http://"), "https://")) {
			return false
		}
	} else if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" {
		return false
	}
	return r.Header.Get("X-Potluck") == "1"
}
