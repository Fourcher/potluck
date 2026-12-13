package main

// The crew: several models at once, each on one computer, working in tandem.
//
// Pooling one model across computers only pays when it is too big for any one of them (each
// extra computer adds a network hand-off to every word). When it is not, the other computers
// do more good running models of their own. The main model keeps working as before; crew
// members are extra models in their own engine slots (aux.go). A request names the one it
// wants with "model": "crew:<name>"; a task hands sub-tasks to crew members with the delegate
// tool (sessions), so one supervisor on the strongest model spreads work over every computer.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

type CrewMember struct {
	Name     string    `json:"name"` // what requests and tasks call it, e.g. "llmos-inkling"
	Node     string    `json:"node"`
	NodeName string    `json:"nodeName"`
	Model    ModelRef  `json:"model"`
	Ctx      int       `json:"ctx"`
	Phase    string    `json:"phase"` // starting | running | error
	Note     string    `json:"note,omitempty"`
	Error    string    `json:"error,omitempty"`
	Since    time.Time `json:"since"`
	Guarded  bool      `json:"guarded,omitempty"` // the memory guard stopped it: started again only by the person
	bytes    int64     // memory it holds on its computer
	cancel   context.CancelFunc
}

// CrewSaved is a crew member as kept in the settings, so it comes back when Potluck or its
// computer restarts (engines stop with Potluck; the person's choice of crew should not).
type CrewSaved struct {
	Name  string   `json:"name"`
	Node  string   `json:"node"`
	Model ModelRef `json:"model"`
	Ctx   int      `json:"ctx"`
	// The memory guard stopped it: it is not brought back by itself, even after a restart,
	// until the person starts it again.
	Guarded bool `json:"guarded,omitempty"`
}

var errCrewStopped = errors.New("stopped")

var crewNameClean = regexp.MustCompile(`[^a-z0-9]+`)

func crewSlotName(s string) string {
	s = strings.Trim(crewNameClean.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 40 {
		s = s[:40]
	}
	if s == "" || s == "helper" {
		s = "crew"
	}
	return s
}

// crewReserveLocked is the memory crew members hold on a computer (called with h.mu held).
func (h *Host) crewReserveLocked(node string) int64 {
	var n int64
	for _, c := range h.crew {
		if c.Node == node && (c.Phase == "starting" || c.Phase == "running") {
			n += c.bytes
		}
	}
	return n
}

// CrewList returns the crew members, sorted by name.
func (h *Host) CrewList() []CrewMember {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]CrewMember, 0, len(h.crew))
	for _, c := range h.crew {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (h *Host) crewMember(name string) *CrewMember {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.crew[name]; c != nil {
		cp := *c
		return &cp
	}
	return nil
}

// StartCrew loads a model on one computer as a crew member. It returns at once; the member's
// phase says how far it got.
func (h *Host) StartCrew(name, node string, model ModelRef, ctxSize int) (string, error) {
	h.mu.Lock()
	n := h.nodes[node]
	if n == nil || !n.Online {
		h.mu.Unlock()
		return "", errors.New("that computer is not connected")
	}
	if !n.Info.Limits.ActiveNow(time.Now()) {
		h.mu.Unlock()
		return "", fmt.Errorf("%s isn't lending its memory now (its switch or hours)", n.Info.Name)
	}
	if n.Role != "" && h.cluster.Phase != "idle" {
		// Allow co-locating a crew model alongside the main model when spare memory remains.
		cpu, gpu, _ := offer(n.Info, 0)
		cpu, gpu = h.capByCeiling(node, cpu, gpu)
		if r := h.helperReserveLocked(node) + h.crewReserveLocked(node); r > 0 {
			if r > cpu {
				gpu = max(0, gpu-(r-cpu))
			}
			cpu = max(0, cpu-r)
		}
		if cpu+gpu <= 0 {
			h.mu.Unlock()
			return "", fmt.Errorf("%s is busy with the main model and has no spare memory for a crew member", n.Info.Name)
		}
	}
	ignoreThermal := h.cfg != nil && h.cfg.Get().IgnoreThermal
	if !ignoreThermal {
		if why := n.Info.throttled(); why != "" {
			h.mu.Unlock()
			return "", errors.New(why)
		}
	}
	if name == "" {
		name = n.Info.Name + "-" + strings.TrimSuffix(model.File, ".gguf")
	}
	name = crewSlotName(name)
	if old := h.crew[name]; old != nil && (old.Phase == "starting" || old.Phase == "running") {
		h.mu.Unlock()
		return "", fmt.Errorf("a crew member called %s is already running", name)
	}
	// ctxSize == 0 means pick automatically with autoCtx once the model header is read.
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	c := &CrewMember{Name: name, Node: node, NodeName: n.Info.Name, Model: model, Ctx: ctxSize, Phase: "starting", Note: "Reading the model's blueprint", Since: time.Now(), cancel: cancel}
	if h.crew == nil {
		h.crew = map[string]*CrewMember{}
	}
	h.crew[name] = c
	h.mu.Unlock()
	h.cfg.Update(func(cf *Config) {
		cf.Crew = slices.DeleteFunc(cf.Crew, func(s CrewSaved) bool { return s.Name == name })
		cf.Crew = append(cf.Crew, CrewSaved{Name: name, Node: node, Model: model, Ctx: ctxSize})
	})
	go func() {
		defer cancel()
		err := h.startCrew(ctx, c)
		h.mu.Lock()
		if err != nil {
			c.Phase, c.Error, c.Note = "error", err.Error(), ""
		} else {
			c.Phase, c.Note = "running", ""
		}
		h.mu.Unlock()
	}()
	return name, nil
}

func (h *Host) crewNote(c *CrewMember, s string) {
	h.mu.Lock()
	c.Note = s
	h.mu.Unlock()
}

// startCrew gets a member running. It ends early when the member is stopped (ctx), and an
// engine it started for a member stopped meanwhile is stopped again, never left running
// outside every plan.
func (h *Host) startCrew(ctx context.Context, c *CrewMember) error {
	current := func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.crew[c.Name] == c && ctx.Err() == nil
	}
	model := c.Model
	if err := resolveModel(ctx, &model); err != nil {
		return err
	}
	if model.Source == "local" && model.Node == "" {
		model.Node = c.Node
	}
	if model.Source == "local" && model.Node != c.Node {
		return errors.New("that model file is on another computer; pick the computer that has it, or a model from Hugging Face")
	}
	info, err := h.modelInfo(ctx, &model)
	if err != nil {
		return fmt.Errorf("could not read the model: %w", err)
	}
	auto := c.Ctx <= 0
	// An engine of this name may still be running on that computer from before Potluck
	// restarted here (extra engines outlive the main computer's Potluck). The same model at
	// the same size is taken over as it is; anything else is stopped first, so its memory is
	// not counted against the new one.
	var old AuxStatus
	if h.call(c.Node, "aux_status", map[string]string{"name": c.Name}, &old, 20*time.Second) == nil && old.Running {
		if old.Ready && old.File == model.File && (auto || old.Ctx == c.Ctx || old.Ctx == 0) && current() {
			useCtx := c.Ctx
			if useCtx <= 0 {
				useCtx = max(old.Ctx, 16384)
			}
			h.mu.Lock()
			var kv int64
			for _, b := range info.ContextBytes(useCtx) {
				kv += b
			}
			c.Ctx, c.Model, c.bytes = useCtx, model, info.FileSize+kv
			h.mu.Unlock()
			return nil
		}
		h.crewNote(c, "Stopping the engine left from before")
		_ = h.call(c.Node, "stop_aux", map[string]string{"name": c.Name}, nil, 30*time.Second)
		if !h.waitFreed(ctx, c.Node, old.Name) {
			return errCrewStopped
		}
	}
	pn := h.crewPlanNode(c.Node)
	if pn == nil {
		return errors.New("that computer is not available right now")
	}
	ctxSize := c.Ctx
	if auto {
		ctxSize = h.autoCtxSoloNode(info, model.File, *pn)
		h.mu.Lock()
		c.Ctx = ctxSize
		h.mu.Unlock()
	}
	info.PlanCtx = ctxSize
	if h.cfg != nil {
		info.WorkSeen = h.cfg.Get().WorkSeen[workKey(model.File, ctxSize)]
	}
	plan := planSolo(info, *pn)
	if !plan.Fits && !info.KVKeyQ8 && info.ContextTotal(max(info.PlanCtx, 1)) > 0 {
		sq := *info
		sq.KVKeyQ8 = true
		if q := planSolo(&sq, *pn); q.Fits {
			q.KVKeyQ8 = true
			plan = q
		}
	}
	if !plan.Fits {
		return errors.New(plan.Reason)
	}
	h.mu.Lock()
	var kv int64
	for _, b := range info.ContextBytes(ctxSize) {
		kv += b
	}
	c.Model, c.bytes = model, info.FileSize+kv
	n := h.nodes[c.Node]
	if n == nil {
		h.mu.Unlock()
		return errors.New("that computer was removed")
	}
	ni := n.Info
	h.mu.Unlock()
	h.crewNote(c, "Getting the AI engine ready")
	spec, err := h.runtimeSpec(ni, true)
	if err != nil {
		return err
	}
	spec.Solo, spec.For = true, "aux:"+c.Name
	if err := h.call(c.Node, "ensure_runtime", spec, nil, 2*time.Hour); err != nil {
		return err
	}
	if !current() {
		return errCrewStopped
	}
	if model.Source != "local" {
		h.crewNote(c, "Downloading "+humanBytes(model.Size))
		if err := h.call(c.Node, "fetch_model", FetchModelReq{URL: model.URL, File: model.File, Size: model.Size, SHA256: model.SHA256, Parts: model.Parts, For: "aux:" + c.Name, HFKey: currentHFKey(), Unchecked: model.Unchecked}, nil, 24*time.Hour); err != nil {
			return err
		}
	}
	if !current() {
		return errCrewStopped
	}
	ngl := plan.NGL
	if ngl > info.EngineLayers() {
		ngl = 999
	}
	fitReq := StartHeadReq{
		File:        model.File,
		Ctx:         ctxSize,
		NGL:         ngl,
		ExpertCPU:   plan.ExpertCPU,
		KVKeyQ8:     plan.KVKeyQ8,
		Sampling:    samplingArgs(info),
		MTP:         info.MTP,
		OpOffloadOK: versionAtLeast(ni.Version, "1.13.0"),
		AllThreads:  plan.Overflow == 0,
	}
	if fitReq.MTP && info.NextN > 0 {
		for l := max(0, info.Layers-info.NextN); l < info.Layers && l < len(info.LayerBytes); l++ {
			eb := info.expertBytes(l)
			trunk := info.LayerBytes[l] - eb
			if eb > 0 && len(fitReq.ExpertCPU) > 0 {
				if !slices.Contains(fitReq.ExpertCPU, l) {
					fitReq.ExpertCPU = append(slices.Clone(fitReq.ExpertCPU), l)
				}
				fitReq.MTPHostMiB += eb >> 20
			} else if ngl > 0 {
				fitReq.MTPCardMiB += eb >> 20
			} else {
				fitReq.MTPHostMiB += eb >> 20
			}
			if ngl > 0 {
				fitReq.MTPCardMiB += trunk >> 20
			} else {
				fitReq.MTPHostMiB += trunk >> 20
			}
		}
	}
	if ngl > 0 {
		h.crewNote(c, "Checking that it fits on the graphics card")
		budget := map[string]int64{c.Node: (pn.CPUBytes + pn.GPUBytes) >> 20}
		if plan.Overflow == 0 {
			if pn.Unified {
				budget[unifiedBudget] = pn.GPUBytes >> 20
			} else {
				budget[hostBudget] = pn.CPUBytes >> 20
			}
		}
		var allExperts []int
		for l := 0; l < info.Layers; l++ {
			if info.expertBytes(l) > 0 {
				allExperts = append(allExperts, l)
			}
		}
		f := fitStartCtx(ctx, h.measureOnCtx, c.Node, fitReq, auto, 0, allExperts, budget)
		if ctx.Err() != nil {
			return errCrewStopped
		}
		fitReq.Ctx, fitReq.UBatch, fitReq.ExpertCPU, fitReq.OutputCPU, fitReq.OpOffload, fitReq.KVValQ8 = f.Ctx, f.UBatch, f.ExpertCPU, f.OutputCPU, f.OpOffload, f.KVValQ8
		if f.Ctx != ctxSize {
			ctxSize = f.Ctx
			h.mu.Lock()
			c.Ctx = ctxSize
			h.mu.Unlock()
		}
		if f.Measured && f.Short > 0 {
			return fmt.Errorf("it does not fit on %s (%s short)", c.NodeName, humanBytes(f.Short<<20))
		}
	}
	h.crewNote(c, "Loading the model")
	// Stopped while loading, or before this start was sent: take its engine down again (the
	// stop may have reached the computer before the start did).
	stopIt := func() error {
		_ = h.call(c.Node, "stop_aux", map[string]string{"name": c.Name}, nil, 30*time.Second)
		return errCrewStopped
	}
	// From here on, a start that does not end ready takes its engine down: extra engines
	// restart themselves, and one left behind holds memory the next plan gives to others.
	ready := false
	defer func() {
		if !ready {
			_ = stopIt()
		}
	}()
	auxReq := StartAuxReq{
		Name:      c.Name,
		File:      model.File,
		Ctx:       fitReq.Ctx,
		NGL:       ngl,
		ExpertCPU: fitReq.ExpertCPU,
		KVKeyQ8:   fitReq.KVKeyQ8,
		KVValQ8:   fitReq.KVValQ8,
		OpOffload: fitReq.OpOffload,
		MTP:       fitReq.MTP,
		UBatch:    fitReq.UBatch,
		OutputCPU: fitReq.OutputCPU,
		Sampling:  fitReq.Sampling,
	}
	if err := h.call(c.Node, "start_aux", auxReq, nil, time.Minute); err != nil {
		return err
	}
	var offlineSince time.Time
	for deadline := time.Now().Add(30 * time.Minute); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
		if !current() {
			return errCrewStopped
		}
		var st AuxStatus
		if err := h.call(c.Node, "aux_status", map[string]string{"name": c.Name}, &st, 20*time.Second); err != nil {
			if offlineSince.IsZero() {
				offlineSince = time.Now()
			} else if time.Since(offlineSince) > 60*time.Second {
				return fmt.Errorf("lost contact with %s while loading: %w", h.nodeName(c.Node), err)
			}
			continue
		}
		offlineSince = time.Time{}
		if st.Ready {
			if !current() {
				return errCrewStopped
			}
			ready = true
			return nil
		}
		if !st.Running {
			return errors.New("the engine stopped while loading: " + st.Log)
		}
	}
	return errors.New("loading took too long")
}

// StopCrew unloads a crew member.
func (h *Host) StopCrew(name string) error {
	h.mu.Lock()
	c := h.crew[name]
	delete(h.crew, name)
	h.mu.Unlock()
	if c != nil && c.cancel != nil {
		c.cancel() // a start still under way ends, and stops anything it started
	}
	h.cfg.Update(func(cf *Config) {
		cf.Crew = slices.DeleteFunc(cf.Crew, func(s CrewSaved) bool { return s.Name == name })
	})
	if c == nil {
		return errors.New("no crew member by that name")
	}
	if err := h.call(c.Node, "stop_aux", map[string]string{"name": c.Name}, nil, 30*time.Second); err != nil {
		// Seen 2026-11-28: a stop that met a dropped connection was forgotten here while the
		// engine kept running on the computer, holding 4 GB. Keep asking until it answers.
		go h.retryStopAux(c.Node, c.Name)
	}
	return nil
}

// retryStopAux keeps asking a computer to stop a crew engine, every 20 seconds for up to an
// hour, unless a member of that name is started again meanwhile.
func (h *Host) retryStopAux(node, name string) {
	for i := 0; i < 180; i++ {
		time.Sleep(20 * time.Second)
		h.mu.Lock()
		_, again := h.crew[name]
		h.mu.Unlock()
		if again {
			return
		}
		if h.call(node, "stop_aux", map[string]string{"name": name}, nil, 30*time.Second) == nil {
			return
		}
	}
}

// crewChatModels lists running crew members for the chat's model menu and /v1/models.
func (h *Host) crewChatModels() []chatModel {
	var out []chatModel
	for _, c := range h.CrewList() {
		if c.Phase != "running" {
			continue
		}
		out = append(out, chatModel{Title: c.Name + " (" + strings.TrimSuffix(c.Model.File, ".gguf") + ")", File: "crew:" + c.Name, Size: c.Model.Size, Node: "crew:" + c.Name, NodeName: c.NodeName + " (crew)", Ctx: c.Ctx})
	}
	return out
}

// crewWatch notices a crew member whose engine has stopped (the guard ended it, it crashed
// for good, its computer restarted) and says so, instead of listing it as running.
func (h *Host) crewWatch() {
	for range time.Tick(15 * time.Second) {
		for _, c := range h.CrewList() {
			if c.Phase != "running" {
				continue
			}
			var st AuxStatus
			if err := h.call(c.Node, "aux_status", map[string]string{"name": c.Name}, &st, 20*time.Second); err != nil {
				continue // the computer may be briefly unreachable; its own status shows that
			}
			if st.Running {
				continue
			}
			why := "its engine stopped"
			if st.Log != "" {
				why += ": " + st.Log
			}
			if st.Guarded {
				why += ". It ran out of memory, so Potluck will not start it again by itself: start it with a smaller conversation size, or on another computer"
			}
			h.mu.Lock()
			if m := h.crew[c.Name]; m != nil && m.Phase == "running" {
				m.Phase, m.Error, m.Guarded = "error", why, st.Guarded
			}
			h.mu.Unlock()
			if st.Guarded {
				h.cfg.Update(func(cf *Config) {
					for i := range cf.Crew {
						if cf.Crew[i].Name == c.Name {
							cf.Crew[i].Guarded = true
						}
					}
				})
			}
		}
	}
}

// crewKeep brings saved crew members back: after Potluck restarts, after their computer
// restarts, or when their computer comes back to lending. A member that fails three times in a
// row (out of memory, a broken file) is left stopped with its error, not retried forever; it
// gets three more tries when its computer reconnects.
func (h *Host) crewKeep() {
	type tries struct {
		fails int
		seen  time.Time // the failure already counted (by when that start began)
		last  time.Time
	}
	state := map[string]*tries{}
	online := map[string]bool{}
	time.Sleep(30 * time.Second)
	for {
		h.mu.Lock()
		yielded := h.yielded
		h.mu.Unlock()
		if yielded {
			time.Sleep(30 * time.Second)
			continue
		}
		nextOnline := map[string]bool{}
		for _, s := range h.cfg.Get().Crew {
			t := state[s.Name]
			if t == nil {
				t = &tries{}
				state[s.Name] = t
			}
			h.mu.Lock()
			n := h.nodes[s.Node]
			up := n != nil && n.Online
			if up && !online[s.Node] {
				t.fails = 0 // the computer came (back) online: worth trying again
			}
			nextOnline[s.Node] = up
			var phase string
			var since time.Time
			guarded := s.Guarded
			if c := h.crew[s.Name]; c != nil {
				phase, since = c.Phase, c.Since
				guarded = guarded || c.Guarded
			}
			h.mu.Unlock()
			switch {
			case guarded:
				// It ran out of memory: starting it again would do the same (that is how the
				// Mac mini froze). The person starts it again, with less.
				continue
			case phase == "running" && time.Since(since) > time.Hour:
				t.fails = 0
				continue
			case phase == "starting" || phase == "running":
				continue
			case phase == "error" && !since.Equal(t.seen):
				t.fails++
				t.seen = since
			}
			if !up || t.fails >= 3 || time.Since(t.last) < 2*time.Minute {
				continue
			}
			t.last = time.Now()
			_, _ = h.StartCrew(s.Name, s.Node, s.Model, s.Ctx) // a refusal (busy, not lending) is tried again later
		}
		for nodeID, up := range nextOnline {
			online[nodeID] = up
		}
		time.Sleep(30 * time.Second)
	}
}

// waitFreed waits (up to a minute) until a stopped engine is gone and the computer has
// reported its memory since, so the next plan sees that memory as free.
func (h *Host) waitFreed(ctx context.Context, node, name string) bool {
	gone := time.Time{}
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Second):
		}
		if gone.IsZero() {
			var st AuxStatus
			if h.call(node, "aux_status", map[string]string{"name": name}, &st, 20*time.Second) == nil && !st.Running {
				gone = time.Now()
			}
			continue
		}
		h.mu.Lock()
		n := h.nodes[node]
		fresh := n != nil && n.LastSeen.After(gone.Add(time.Second))
		h.mu.Unlock()
		if fresh {
			return true
		}
	}
	return true
}

// crewRoster is the crew as the person set it up (the saved members), whether or not each is
// running this minute. A task's instructions and tools list it: built from who happened to
// be running, they changed when a member finished loading part-way through a task, and the
// engine then had to read the whole conversation again (its saved reading starts with them).
func (h *Host) crewRoster() []CrewMember {
	if h.cfg == nil {
		return h.CrewList()
	}
	saved := h.cfg.Get().Crew
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []CrewMember
	for _, s := range saved {
		c := CrewMember{Name: s.Name, Node: s.Node, Model: s.Model, Ctx: s.Ctx}
		if n := h.nodes[s.Node]; n != nil {
			c.NodeName = n.Info.Name
		}
		if r := h.crew[s.Name]; r != nil {
			c.NodeName, c.Phase = r.NodeName, r.Phase
		}
		if c.NodeName == "" {
			c.NodeName = "another computer"
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// crewPlanNode computes a single node's available memory for starting a crew member.
// Unlike planNodes (which adds back the running main model's Held bytes because a new main
// model would replace it), crewPlanNode keeps the main model's memory reserved when the node
// is co-locating crew + main.
func (h *Host) crewPlanNode(id string) *PlanNode {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.nodes[id]
	if n == nil || !n.Online || !n.Info.Limits.ActiveNow(time.Now()) {
		return nil
	}
	info := n.Info
	if h.cfg != nil && h.cfg.Get().Single && id == h.id.FP {
		info = roomForOne(info)
	}
	held := n.Held
	if n.Role != "" && h.cluster.Phase != "idle" {
		held = 0 // main model stays resident; crew only uses remaining spare memory
	}
	cpu, gpu, uni := offer(info, held)
	cpu, gpu = h.capByCeiling(id, cpu, gpu)
	if r := h.helperReserveLocked(id) + h.crewReserveLocked(id); r > 0 {
		if r > cpu {
			gpu = max(0, gpu-(r-cpu))
		}
		cpu = max(0, cpu-r)
	}
	pn := PlanNode{
		ID: id, Name: n.Info.Name, CPUBytes: cpu, GPUBytes: gpu, Unified: uni,
		Cores: n.Info.Cores, TwoDev: twoDev(n.Info), HasGPU: n.Info.usableGPU() != nil,
		RAMTotal: int64(n.Info.RAMTotal), LinkMs: n.LinkMs, DiskFree: int64(n.Info.DiskFree),
	}
	pn.StreamVariant, pn.StreamWhy = streamVariant(n.Info)
	if n.NoGPU && !uni {
		pn.GPUBytes, pn.TwoDev, pn.HasGPU = 0, false, false
	}
	return &pn
}

// autoCtxSoloNode picks the largest context size that fits cleanly on a single crew node
// without losing placement, respecting info.CtxTrain without an arbitrary ceiling.
func (h *Host) autoCtxSoloNode(info *ModelInfo, file string, pn PlanNode) int {
	const floor = 32768
	try := func(c int) *Plan {
		m := *info
		m.PlanCtx = c
		if h.cfg != nil {
			m.WorkSeen = h.cfg.Get().WorkSeen[workKey(file, c)]
		}
		p := planSolo(&m, pn)
		if !p.Fits && !m.KVKeyQ8 && m.ContextTotal(max(m.PlanCtx, 1)) > 0 {
			sq := m
			sq.KVKeyQ8 = true
			if q := planSolo(&sq, pn); q.Fits {
				q.KVKeyQ8 = true
				return q
			}
		}
		return p
	}
	good := func(p *Plan) bool { return p.Fits && p.Overflow == 0 }
	limit := info.CtxTrain
	if limit <= 0 {
		limit = floor
	}
	best, bestPlan := 0, (*Plan)(nil)
	for _, c := range []int{floor, 16384, 8192} {
		if c > limit {
			continue
		}
		if p := try(c); good(p) {
			best, bestPlan = c, p
			break
		}
	}
	if best == 0 {
		return min(8192, limit)
	}
	if best < floor {
		return best
	}
	for c := floor * 2; c <= limit; c *= 2 {
		p := try(c)
		if !good(p) || !samePlacement(p, bestPlan) {
			break
		}
		best = c
	}
	return best
}
