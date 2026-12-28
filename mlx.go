package main

// Optional solo Apple Silicon MLX inference backend.
//
// When a user has an MLX OpenAI-compatible server installed on an Apple Silicon Mac
// (mlx_lm.server, mlx-lm, or omlx), Potluck can optionally run single-device models on
// Apple Silicon unified memory using MLX while keeping the same chat and OpenAI API surface.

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

// mlxChoice parses a Start request's solo selector ("mlx:<computer>").
func mlxChoice(solo string) (id string, ok bool) {
	return strings.CutPrefix(solo, "mlx:")
}

// mlxBin locates an installed Apple Silicon MLX server executable:
//  1. Explicit cfgPath from Config.MLXPath
//  2. POTLUCK_MLX_BIN environment variable
//  3. (darwin/arm64) <dataDir>/runtime/mlx* (bin/ or root)
//  4. (darwin/arm64) PATH / Homebrew / ~/.local/bin lookup for omlx, mlx_lm.server, mlx-lm
func mlxBin(cfgPath, dataDir string) string {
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
	if env := strings.TrimSpace(os.Getenv("POTLUCK_MLX_BIN")); isFile(env) {
		return env
	}
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return ""
	}
	names := []string{"omlx", "mlx_lm.server", "mlx-lm"}
	if dataDir != "" {
		if dirs, _ := filepath.Glob(filepath.Join(dataDir, "runtime", "mlx*")); len(dirs) > 0 {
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
	home, _ := os.UserHomeDir()
	extraDirs := []string{"/opt/homebrew/bin", "/usr/local/bin"}
	if home != "" {
		extraDirs = append(extraDirs, filepath.Join(home, ".local", "bin"))
	}
	for _, name := range names {
		if p, err := exec.LookPath(name); err == nil && isFile(p) {
			return p
		}
		for _, d := range extraDirs {
			if cand := filepath.Join(d, name); isFile(cand) {
				return cand
			}
		}
	}
	return ""
}

// mlxArgs builds CLI flags for omlx, mlx_lm.server, or mlx-lm server.
func mlxArgs(bin, model string, port, ctx int) []string {
	base := strings.ToLower(filepath.Base(bin))
	switch {
	case strings.Contains(base, "omlx"):
		args := []string{"serve", "--model", model, "--host", "127.0.0.1", "--port", strconv.Itoa(port)}
		if ctx > 0 {
			args = append(args, "--max-model-len", strconv.Itoa(ctx))
		}
		return args
	case base == "mlx-lm":
		return []string{"server", "--model", model, "--host", "127.0.0.1", "--port", strconv.Itoa(port)}
	default:
		// mlx_lm.server and compatible entrypoints.
		return []string{"--model", model, "--host", "127.0.0.1", "--port", strconv.Itoa(port)}
	}
}

// planMLX lays out a model for single-device Apple Silicon execution via MLX.
func planMLX(m *ModelInfo, n PlanNode, fileOnDisk bool) *Plan {
	p := &Plan{ModelBytes: m.TotalBytes(), Layers: m.Layers, Head: n.ID, Solo: true, MLX: true}
	for _, b := range m.LayerBytes {
		if b > p.LayerBytes {
			p.LayerBytes = b
		}
	}
	switch {
	case !n.Unified:
		p.Reason = n.Name + ": MLX requires Apple Silicon unified memory."
		return p
	case !n.MLXOK:
		p.Reason = n.Name + ": MLX is " + nonEmpty(n.MLXWhy, "not installed (install omlx or mlx-lm on Apple Silicon)") + "."
		return p
	case !fileOnDisk && n.DiskFree < m.FileSize+(4<<30):
		p.Reason = fmt.Sprintf("%s has %s of free disk space; this model needs %s plus a little room.", n.Name, humanBytes(n.DiskFree), humanBytes(m.FileSize))
		return p
	}
	need := p.ModelBytes + m.ContextTotal(m.PlanCtx) + perDeviceOverhead
	if n.GPUBytes > 0 && need > n.GPUBytes {
		p.ShortBy = need - n.GPUBytes
		p.Reason = fmt.Sprintf("%s needs about %s more unified memory to run this model with MLX.", n.Name, humanBytes(p.ShortBy))
		return p
	}
	p.OfferedSum, p.BiggestOne = n.GPUBytes, n.GPUBytes
	p.Shares = []PlanShare{{ID: n.ID, Name: n.Name, Role: "head", GPULayers: m.Layers, Bytes: p.ModelBytes, Offered: n.GPUBytes}}
	p.Machines, p.Fits = 1, true
	return p
}

// bestMLX picks the best Apple Silicon computer with MLX installed for a solo MLX run.
func (h *Host) bestMLX(info *ModelInfo, only string) *Plan {
	nodes := h.planNodes()
	sort.SliceStable(nodes, func(i, j int) bool {
		if nodes[i].MLXOK != nodes[j].MLXOK {
			return nodes[i].MLXOK
		}
		return nodes[i].GPUBytes > nodes[j].GPUBytes
	})
	var first *Plan
	for _, n := range nodes {
		if !n.Unified {
			continue
		}
		if only != "" && n.ID != only {
			continue
		}
		p := planMLX(info, n, only != "")
		if p.Fits {
			return p
		}
		if first == nil {
			first = p
		}
	}
	return first
}

// startMLX runs a model on this Apple Silicon Mac alone using the configured MLX backend.
func (a *Agent) startMLX(in StartHeadReq) (any, error) {
	a.procStart.Lock()
	defer a.procStart.Unlock()
	bin := mlxBin(a.cfg.Get().MLXPath, a.dir)
	if bin == "" {
		return nil, errors.New("MLX is not installed on this Mac (install omlx or mlx-lm, or set its path in settings)")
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
	a.mu.Lock()
	if a.procEpoch != epoch {
		a.mu.Unlock()
		return nil, errors.New("stopped")
	}
	a.mu.Unlock()
	p, err := a.startProc("head", filepath.Dir(bin), bin, mlxArgs(bin, model, api, in.Ctx), false, info.Limits.Pedal < 100)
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
	a.note("Loading the model with MLX", 0, 0)
	return map[string]int{"port": api}, nil
}
