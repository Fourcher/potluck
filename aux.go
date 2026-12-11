package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Extra engines on a computer, separate from the main model's engine: the Potluck helper's
// small model ("helper") and crew members (crew.go), each in its own named slot with its own
// llama-server, so several models can run on several computers at once.
//
// The helper runs on the processor only (no graphics memory taken from the main model, and
// none of the Metal out-of-memory risk on Macs), at low priority, with few threads. A crew
// member may use the graphics card when the plan says so (NGL).

type StartAuxReq struct {
	Name    string `json:"name,omitempty"` // "" = "helper"
	File    string `json:"file"`
	Ctx     int    `json:"ctx"`
	NGL     int    `json:"ngl,omitempty"`     // layers on the graphics card; 0 = processor only
	Threads int    `json:"threads,omitempty"` // 0 = a few (helper) or the same as the main model (crew)
	// Placement, KV quantization, op-offload, MTP, and batching flags mirroring the main model.
	ExpertCPU []int    `json:"expertCPU,omitempty"`
	KVKeyQ8   bool     `json:"kvKeyQ8,omitempty"`
	KVValQ8   bool     `json:"kvValQ8,omitempty"`
	OpOffload bool     `json:"opOffload,omitempty"`
	MTP       bool     `json:"mtp,omitempty"`
	UBatch    int      `json:"ubatch,omitempty"`
	OutputCPU bool     `json:"outputCPU,omitempty"`
	Sampling  []string `json:"sampling,omitempty"` // as for the main model (sampling.go)
}

type AuxStatus struct {
	Name    string `json:"name,omitempty"`
	Running bool   `json:"running"`
	Ready   bool   `json:"ready"`
	File    string `json:"file"`
	Ctx     int    `json:"ctx,omitempty"` // its conversation memory (0 from helpers before 1.13)
	Log     string `json:"log,omitempty"`
	Guarded bool   `json:"guarded,omitempty"` // the memory guard stopped it (guard.go)
}

type auxEngine struct {
	proc    *proc
	port    int
	file    string
	ctx     int
	guarded bool // the memory guard stopped it: never started again by itself
}

var auxNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

func auxName(n string) string {
	if n == "" {
		return "helper"
	}
	return n
}

func (a *Agent) startAux(in StartAuxReq) (any, error) {
	name := auxName(in.Name)
	if !auxNameRe.MatchString(name) {
		return nil, errors.New("a slot name is lowercase letters, digits and dashes")
	}
	a.auxStart.Lock()
	defer a.auxStart.Unlock()
	a.mu.Lock()
	rt, gpuDev := a.auxRtDir, a.auxGPUDev
	if rt == "" {
		rt, gpuDev = a.rtDir, a.gpuDev
	}
	old := a.aux[name]
	epoch := a.auxEpoch
	a.mu.Unlock()
	if rt == "" {
		return nil, errors.New("the AI engine is not installed yet")
	}
	model := a.modelPath(in.File)
	if _, err := os.Stat(model); err != nil {
		return nil, errors.New("that model is not on this computer")
	}
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	if old != nil {
		old.proc.Stop()
		a.mu.Lock()
		if a.aux[name] == old {
			delete(a.aux, name)
		}
		a.mu.Unlock()
	}
	if in.Ctx <= 0 {
		in.Ctx = 16384
	}
	info := a.Info()
	threads := in.Threads
	if threads <= 0 {
		if name == "helper" {
			// The helper stays small so the computer's own work and the main model keep going.
			threads = max(2, min(4, info.Cores/2))
		} else {
			threads = threadsFor(info, true) // a crew member runs alone on its computer, like the measured one-computer case
		}
	}
	args := a.auxArgs(in, model, rt, gpuDev, name, port, threads)
	p, err := a.startProc("aux-"+name, rt, findBin(rt, "llama-server"), args, true, true)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.auxEpoch != epoch {
		a.mu.Unlock()
		p.Stop()
		return nil, errors.New("stopped while starting")
	}
	if a.aux == nil {
		a.aux = map[string]*auxEngine{}
	}
	a.aux[name] = &auxEngine{proc: p, port: port, file: in.File, ctx: in.Ctx}
	a.mu.Unlock()
	return map[string]int{"port": port}, nil
}

// auxArgs builds the llama-server arguments for a crew or helper slot, giving crew engines
// the same KVValQ8, OpOffload, MTP, UBatch, OutputCPU, and SSD slot-cache capabilities as the main model.
func (a *Agent) auxArgs(in StartAuxReq, model, rt, gpuDev, name string, port, threads int) []string {
	if in.Ctx <= 0 {
		in.Ctx = 16384
	}
	args := []string{"-m", model, "-c", strconv.Itoa(in.Ctx), "-np", "1", "-t", strconv.Itoa(threads),
		"--host", "127.0.0.1", "--port", strconv.Itoa(port), "-fit", "off", "-lv", "4", "--jinja", "--no-webui",
		"--alias", name}
	if in.UBatch > 0 {
		args = append(args, "-ub", strconv.Itoa(in.UBatch))
	}
	args = append(args, placementArgs(in.NGL, in.ExpertCPU, in.KVKeyQ8, in.KVValQ8, in.OpOffload)...)
	if in.OutputCPU && in.NGL > 0 {
		args = append(args, "-ot", `^output\.weight$=CPU`)
	}
	args = append(args, safeSampling(in.Sampling)...)
	if in.MTP {
		args = append(args, "--spec-type", "draft-mtp")
	}
	if slotDir := a.slotCacheDir(); slotDir != "" {
		sub := filepath.Join(slotDir, name)
		_ = os.MkdirAll(sub, 0o700)
		args = append(args, "--slot-save-path", sub)
	}
	if in.NGL == 0 {
		args = append(args, "-dev", "none")
	} else if gpuDev != "" {
		args = append(args, "-dev", gpuDev)
	}
	return args
}

func (a *Agent) stopAux(name string) {
	name = auxName(name)
	// Cancel any in-flight download/runtime jobs immediately before waiting for auxStart.
	a.mu.Lock()
	for k, c := range a.jobs {
		if a.jobOwner[k] == "aux:"+name {
			c()
			delete(a.jobs, k)
			delete(a.jobOwner, k)
		}
	}
	a.mu.Unlock()

	a.auxStart.Lock()
	a.mu.Lock()
	e := a.aux[name]
	delete(a.aux, name)
	a.mu.Unlock()
	a.auxStart.Unlock()
	if e != nil {
		e.proc.Stop()
	}
}

func (a *Agent) stopAllAux() {
	a.mu.Lock()
	a.auxEpoch++
	for k, c := range a.jobs {
		if strings.HasPrefix(a.jobOwner[k], "aux:") {
			c()
			delete(a.jobs, k)
			delete(a.jobOwner, k)
		}
	}
	a.mu.Unlock()

	a.auxStart.Lock()
	a.mu.Lock()
	all := a.aux
	a.aux = nil
	a.mu.Unlock()
	a.auxStart.Unlock()
	for _, e := range all {
		e.proc.Stop()
	}
}

func (a *Agent) auxStatus(name string) AuxStatus {
	name = auxName(name)
	a.mu.Lock()
	e := a.aux[name]
	a.mu.Unlock()
	st := AuxStatus{Name: name}
	if e == nil {
		return st
	}
	a.mu.Lock()
	st.Guarded = e.guarded
	a.mu.Unlock()
	st.Running, st.File, st.Ctx = e.proc.Running(), e.file, e.ctx
	if st.Running {
		res, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://127.0.0.1:" + strconv.Itoa(e.port) + "/health")
		if err == nil {
			st.Ready = res.StatusCode == 200
			res.Body.Close()
		}
	} else {
		st.Log = lastLogLine(tailFile(e.proc.logPath, 4000))
	}
	return st
}

// auxPortLocked is where a named slot's engine answers, for tunnels ("aux" is the helper).
// The caller holds a.mu (localPort does).
func (a *Agent) auxPortLocked(target string) (int, bool) {
	name := "helper"
	if rest, ok := strings.CutPrefix(target, "aux:"); ok {
		name = rest
	} else if target != "aux" {
		return 0, false
	}
	if e := a.aux[name]; e != nil && e.proc.Running() {
		return e.port, true
	}
	return 0, false
}

// handleAux answers the main computer's requests about the extra engines.
func (a *Agent) handleAux(method string, raw json.RawMessage) (any, bool, error) {
	var in struct {
		Name string `json:"name"`
	}
	switch method {
	case "start_aux":
		var req StartAuxReq
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, true, err
		}
		r, err := a.startAux(req)
		return r, true, err
	case "stop_aux":
		_ = json.Unmarshal(raw, &in)
		a.stopAux(in.Name)
		return nil, true, nil
	case "stop_all_aux":
		a.stopAllAux()
		return nil, true, nil
	case "aux_status":
		_ = json.Unmarshal(raw, &in)
		return a.auxStatus(in.Name), true, nil
	}
	return nil, false, nil
}
