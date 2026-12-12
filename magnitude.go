package main

// Optional single-device MoE expert-streaming backend: Magnitude.
//
// Magnitude is an Apache-2.0 single-computer inference engine for GGUF mixture-of-experts
// models that keeps shared/dense weights and hot experts in memory while streaming cold
// experts on demand from disk. Like InferSSD (stream.go), it runs on one computer without
// network pooling, exposing an OpenAI-compatible HTTP server on 127.0.0.1:<port>.
//
// Users opt in by installing Magnitude (in PATH, in <data>/runtime/magnitude*, via
// POTLUCK_MAGNITUDE_BIN, or via the Magnitude path setting in Potluck) and selecting
// "magnitude:<computer>" when starting an MoE model.

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// magnitudeArchs lists known GGUF mixture-of-experts architectures supported by Magnitude
// even when per-layer ExpertBytes are not populated (e.g. header-only mocks or summaries).
var magnitudeArchs = map[string]string{
	"qwen3moe":  "Qwen3 MoE",
	"qwen35moe": "Qwen3.5/3.6 MoE",
	"qwen4exp":  "Qwen3.8 MoE",
	"deepseek2": "DeepSeek-V2/V3 MoE",
	"dsv":       "DeepSeek-V4 MoE",
	"mixtral":   "Mixtral MoE",
	"muse":      "Muse Spark MoE",
	"glm4moe":   "GLM-4 MoE",
	"gptoss":    "GPT-OSS MoE",
	"llama4":    "Llama 4 MoE",
}

// magnitudeSupported reports whether a model is a GGUF mixture-of-experts model suitable
// for Magnitude's single-device expert streaming.
func magnitudeSupported(m *ModelInfo) (bool, string) {
	if m == nil {
		return false, "no model blueprint available"
	}
	for _, eb := range m.ExpertBytes {
		if eb > 0 {
			return true, ""
		}
	}
	if _, ok := magnitudeArchs[strings.ToLower(strings.TrimSpace(m.Arch))]; ok {
		return true, ""
	}
	return false, "Magnitude streams mixture-of-experts (MoE) models; this model is dense"
}

// magnitudeChoice parses a Start request's solo selector ("magnitude:<computer>").
func magnitudeChoice(solo string) (id string, ok bool) {
	return strings.CutPrefix(solo, "magnitude:")
}

// magnitudeBin locates an installed Magnitude executable:
//  1. Explicit cfgPath from Config.MagnitudePath
//  2. POTLUCK_MAGNITUDE_BIN environment variable
//  3. <dataDir>/runtime/magnitude* (bin/ or root)
//  4. PATH lookup for "magnitude" or "magnitude-server"
func magnitudeBin(cfgPath, dataDir string) string {
	isFile := func(p string) bool {
		p = strings.TrimSpace(p)
		if p == "" {
			return false
		}
		st, err := os.Stat(p)
		return err == nil && !st.IsDir()
	}
	if isFile(cfgPath) {
		return strings.TrimSpace(cfgPath)
	}
	if env := strings.TrimSpace(os.Getenv("POTLUCK_MAGNITUDE_BIN")); isFile(env) {
		return env
	}
	names := []string{"magnitude", "magnitude-server"}
	if runtime.GOOS == "windows" {
		names = []string{"magnitude.exe", "magnitude-server.exe"}
	}
	if dataDir != "" {
		if dirs, _ := filepath.Glob(filepath.Join(dataDir, "runtime", "magnitude*")); len(dirs) > 0 {
			sort.Strings(dirs)
			for i := len(dirs) - 1; i >= 0; i-- {
				d := dirs[i]
				for _, sub := range []string{"bin", ""} {
					for _, name := range names {
						cand := filepath.Join(d, sub, name)
						if isFile(cand) {
							return cand
						}
					}
				}
			}
		}
	}
	for _, name := range names {
		if p, err := exec.LookPath(name); err == nil && isFile(p) {
			return p
		}
	}
	return ""
}

// ---------- planning ----------

// planMagnitude lays out a mixture-of-experts model for single-device execution via Magnitude.
func planMagnitude(m *ModelInfo, n PlanNode, fileOnDisk bool) *Plan {
	p := &Plan{ModelBytes: m.TotalBytes(), Layers: m.Layers, Head: n.ID, Solo: true, Magnitude: true}
	for _, b := range m.LayerBytes {
		if b > p.LayerBytes {
			p.LayerBytes = b
		}
	}
	ok, why := magnitudeSupported(m)
	switch {
	case !ok:
		p.Reason = why + "."
		return p
	case !n.MagnitudeOK:
		p.Reason = n.Name + ": Magnitude is " + nonEmpty(n.MagnitudeWhy, "not installed (install magnitude or set its path in Potluck settings)") + "."
		return p
	case !fileOnDisk && n.DiskFree < m.FileSize+(4<<30):
		p.Reason = fmt.Sprintf("%s has %s of free disk space; this model needs %s plus a little room.", n.Name, humanBytes(n.DiskFree), humanBytes(m.FileSize))
		return p
	}
	inMemory := n.CPUBytes
	if n.Unified {
		inMemory = n.GPUBytes
	}
	if p.ModelBytes > inMemory {
		p.Overflow = p.ModelBytes - inMemory
	}
	totalOffered := n.CPUBytes + n.GPUBytes
	p.OfferedSum, p.BiggestOne = totalOffered, totalOffered
	p.Shares = []PlanShare{{ID: n.ID, Name: n.Name, Role: "head", CPULayers: m.Layers, Bytes: p.ModelBytes, Offered: totalOffered}}
	p.Machines, p.Fits = 1, true
	return p
}

// bestMagnitude picks the best single computer to run an MoE model with Magnitude
// (preferring the computer with the most combined memory that has Magnitude installed).
func (h *Host) bestMagnitude(info *ModelInfo, only string) *Plan {
	if ok, _ := magnitudeSupported(info); !ok {
		return nil
	}
	nodes := h.planNodes()
	sort.SliceStable(nodes, func(i, j int) bool {
		if nodes[i].MagnitudeOK != nodes[j].MagnitudeOK {
			return nodes[i].MagnitudeOK
		}
		return nodes[i].CPUBytes+nodes[i].GPUBytes > nodes[j].CPUBytes+nodes[j].GPUBytes
	})
	var first *Plan
	for _, n := range nodes {
		if only != "" && n.ID != only {
			continue
		}
		p := planMagnitude(info, n, only != "")
		if p.Fits {
			return p
		}
		if first == nil {
			first = p
		}
	}
	return first
}

// ---------- runner ----------

// magnitudeHome keeps Magnitude's state and caches inside Potluck's data folder.
func (a *Agent) magnitudeHome() string { return filepath.Join(a.dir, "magnitude-home") }

// magnitudeEnv isolates Magnitude's cache and config directories under magnitudeHome.
func (a *Agent) magnitudeEnv() []string {
	home := a.magnitudeHome()
	_ = os.MkdirAll(home, 0o755)
	env := []string{
		"HOME=" + home,
		"MAGNITUDE_HOME=" + home,
		"XDG_DATA_HOME=" + filepath.Join(home, "data"),
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"),
		"XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
		"XDG_STATE_HOME=" + filepath.Join(home, "state"),
	}
	if runtime.GOOS == "windows" {
		env = append(env, "USERPROFILE="+home, "LOCALAPPDATA="+filepath.Join(home, "AppData", "Local"), "APPDATA="+filepath.Join(home, "AppData", "Roaming"))
	}
	return env
}

// magnitudeArgs builds the CLI invocation for Magnitude's OpenAI-compatible server.
func magnitudeArgs(model string, port, ctx int, hostBudgetMiB int64, threads int) []string {
	args := []string{"serve", "--model", model, "--host", "127.0.0.1", "--port", strconv.Itoa(port)}
	if ctx > 0 {
		args = append(args, "--ctx-size", strconv.Itoa(ctx))
	}
	if hostBudgetMiB > 0 {
		args = append(args, "--memory-budget-mib", strconv.FormatInt(hostBudgetMiB, 10))
	}
	if threads > 0 {
		args = append(args, "--threads", strconv.Itoa(threads))
	}
	return args
}

// startMagnitude runs a GGUF MoE model on this computer alone using Magnitude.
func (a *Agent) startMagnitude(in StartHeadReq) (any, error) {
	a.procStart.Lock()
	defer a.procStart.Unlock()
	bin := magnitudeBin(a.cfg.Get().MagnitudePath, a.dir)
	if bin == "" {
		return nil, errors.New("Magnitude is not installed on this computer (install magnitude or set its path in settings)")
	}
	a.mu.Lock()
	epoch := a.procEpoch
	old, oldL := a.head, a.listeners
	a.listeners = nil
	a.vision = false
	a.mu.Unlock()
	old.Stop()
	for _, l := range oldL {
		l.Close()
	}
	model := a.modelPath(in.File)
	if _, err := os.Stat(model); err != nil {
		return nil, errors.New("the model file is not on this computer")
	}
	api, err := freePort()
	if err != nil {
		return nil, err
	}
	info := a.Info()
	if unsafe, why := metalPressureUnsafe(info); unsafe {
		return nil, errors.New(why)
	}
	cpu, gpu, unified := offer(info, 0)
	budgetBytes := cpu
	if unified {
		budgetBytes = gpu
	}
	budgetMiB := budgetBytes >> 20
	if budgetMiB < 1024 {
		budgetMiB = 1024
	}
	threads := threadsFor(info, in.AllThreads)
	a.mu.Lock()
	if a.procEpoch != epoch {
		a.mu.Unlock()
		return nil, errors.New("stopped")
	}
	a.mu.Unlock()
	p, err := a.startProc("head", filepath.Dir(bin), bin, magnitudeArgs(model, api, in.Ctx, budgetMiB, threads), false, info.Limits.Pedal < 100)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.procEpoch != epoch {
		a.mu.Unlock()
		p.Stop()
		return nil, errors.New("stopped")
	}
	a.head, a.apiPort, a.links, a.headLog = p, api, nil, p.logPath
	a.mu.Unlock()
	a.note("Loading the model with Magnitude", 0, 0)
	return map[string]int{"port": api, "threads": threads}, nil
}
