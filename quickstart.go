package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// quickPrefs is the order in which a first model's size is chosen: good quality that still
// answers quickly first, then smaller ones, then the bigger, slower ones.
var quickPrefs = []string{"Q4_K_M", "Q4_K", "Q5_K_M", "Q5_K", "Q4_K_S", "IQ4_XS", "IQ4_NL", "Q4_0", "Q6_K", "Q3_K_M", "Q3_K_L", "IQ3_M", "IQ3_XS", "Q3_K_S", "IQ2_M", "Q2_K", "IQ2_S", "IQ2_XS", "Q5_K_S", "Q8_0"}

// pickQuick chooses the file to start with: the preferred size that fits on one computer,
// or failing that the smallest that runs pooled.
func pickQuick(files []StoreFile) (StoreFile, bool) {
	rank := func(f StoreFile) int {
		for i, q := range quickPrefs {
			if strings.EqualFold(f.Quant, q) {
				return i
			}
		}
		return len(quickPrefs)
	}
	var best StoreFile
	found := false
	for _, f := range files {
		if f.Verdict == "one" && (!found || rank(f) < rank(best)) {
			best, found = f, true
		}
	}
	if found {
		return best, true
	}
	for _, f := range files {
		if f.Verdict == "pool" && (!found || f.Size < best.Size) {
			best, found = f, true
		}
	}
	return best, found
}

// QuickStart gets a new person from "installed" to "chatting" with one button: it starts a
// model that is already on one of the computers (found from LM Studio, Ollama or an earlier
// download) if one fits, and otherwise downloads the first of the recommended models that
// fits, in the size that suits these computers.
func (h *Host) QuickStart(ctx context.Context) (ModelRef, error) {
	c, err := h.quickChoice(ctx)
	if err != nil {
		return ModelRef{}, err
	}
	return c.Model, h.Start(c.Model, 0, c.Solo) // 0: the conversation memory is chosen to fit (autoCtx)
}

// QuickChoice is what the one-click start would run, said before anything is downloaded.
type QuickChoice struct {
	Model    ModelRef `json:"model"`
	Solo     string   `json:"-"`
	Local    bool     `json:"local"`    // already on one of the computers: nothing to download
	Verdict  string   `json:"verdict"`  // one | pool (StoreFile.Verdict)
	Note     string   `json:"note"`     // how it fits, in plain words
	Blurb    string   `json:"blurb"`    // why it was picked (the catalog's words)
	Download int64    `json:"download"` // bytes to download, 0 when local
}

// tierRepos orders candidate model repos for QuickStart based on hardware tier:
//   - Constrained single laptops (<8 GiB offered on biggest node, <10 GiB total): small 4B/8B
//     models first so 8 GB laptops start quickly and never dead-end.
//   - Pooled clusters (multiple nodes, biggest <20 GiB, total >=20 GiB): MoE/dense models that
//     pool cleanly first, pushing looped models (Inkling 2 Mini) to the back.
//   - Mid-tier 12-16 GB machines (8-20 GiB on biggest node): models sized for 8-14 GB first.
//   - Workstations (>=20 GiB on one machine): catalog order (Qwen3.6-35B-A3B-MTP first).
func tierRepos(biggest, total int64, activeNodes int, rec string, picks []CatalogPick) []string {
	var all []string
	seen := map[string]bool{}
	add := func(r string) {
		if r != "" && !seen[r] {
			seen[r] = true
			all = append(all, r)
		}
	}
	isSmall := func(r string) bool {
		l := strings.ToLower(r)
		return strings.Contains(l, "4b") || strings.Contains(l, "8b") || strings.Contains(l, "12b")
	}
	isLooped := func(r string) bool {
		return strings.Contains(strings.ToLower(r), "inkling")
	}
	const gib = int64(1) << 30
	switch {
	case biggest < 8*gib && total < 10*gib:
		// 8 GB laptop tier: smallest picks first so QuickStart never dead-ends.
		add("unsloth/Qwen3-4B-Instruct-2507-GGUF")
		add("unsloth/Qwen3-8B-GGUF")
		for _, p := range picks {
			if isSmall(p.Repo) {
				add(p.Repo)
			}
		}
		add(rec)
		for _, p := range picks {
			add(p.Repo)
		}
	case activeNodes > 1 && biggest < 20*gib && total >= 20*gib:
		// Pooled multi-machine cluster: non-looped models pool cleanly; Inkling's loop core
		// forces layers 6-17 onto one machine and slows dramatically when split over Wi-Fi.
		if !isLooped(rec) {
			add(rec)
		}
		for _, p := range picks {
			if !isLooped(p.Repo) {
				add(p.Repo)
			}
		}
		add(rec)
		for _, p := range picks {
			add(p.Repo)
		}
	case biggest < 20*gib:
		// Mid-tier 12-16 GB laptop/Mac: models that run well on one 12-16 GB device first.
		for _, p := range picks {
			l := strings.ToLower(p.Repo)
			if strings.Contains(l, "inkling-2-mini-uncensored") || isSmall(p.Repo) {
				add(p.Repo)
			}
		}
		add("unsloth/Qwen3-8B-GGUF")
		add("unsloth/Qwen3-4B-Instruct-2507-GGUF")
		add(rec)
		for _, p := range picks {
			add(p.Repo)
		}
	default:
		// Workstation / large single machine (>=20 GiB offered): keep catalog order.
		add(rec)
		for _, p := range picks {
			add(p.Repo)
		}
	}
	return all
}

// quickChoice picks the model QuickStart runs (see there).
func (h *Host) quickChoice(ctx context.Context) (QuickChoice, error) {
	if m, verdict, ok := h.quickLocal(ctx); ok {
		return QuickChoice{Model: m, Local: true, Verdict: verdict, Note: "Already on " + h.nodeName(m.Node) + ", so nothing to download."}, nil
	}
	var picks []CatalogPick
	if c := h.catalog(); c != nil {
		picks = c.Picks
	}
	var biggest, total int64
	nodes := h.planNodes()
	for _, n := range nodes {
		c := n.CPUBytes + n.GPUBytes
		if n.Unified {
			c = n.GPUBytes
		}
		total += c
		if c > biggest {
			biggest = c
		}
	}
	repos := tierRepos(biggest, total, len(nodes), h.recommended(), picks)
	unique := make([]string, 0, len(repos))
	seen := map[string]bool{}
	for _, repo := range repos {
		if !seen[repo] {
			seen[repo] = true
			unique = append(unique, repo)
		}
	}
	// Prefetch Hugging Face file lists for the top candidate repos in parallel so QuickStart
	// answers in ~1-2s instead of waiting serially on early misses, while still evaluating
	// strictly in tier priority order.
	type hfPrefetch struct {
		files []StoreFile
		err   error
	}
	prefetchN := len(unique)
	if prefetchN > 6 {
		prefetchN = 6
	}
	prefetched := make([]hfPrefetch, prefetchN)
	var wg sync.WaitGroup
	for i := 0; i < prefetchN; i++ {
		wg.Add(1)
		go func(idx int, repo string) {
			defer wg.Done()
			fs, err := hfFilesCtx(ctx, repo)
			prefetched[idx] = hfPrefetch{files: fs, err: err}
		}(i, unique[i])
	}
	wg.Wait()

	reached, fitted := false, false
	var smallest int64
	var lastErr error // a lookup that failed for a model that would have fitted
	var planErr error // the planner turned down a model that fitted by size
	for i, repo := range unique {
		if ctx.Err() != nil {
			break
		}
		var files []StoreFile
		var err error
		if i < prefetchN {
			files, err = prefetched[i].files, prefetched[i].err
		} else {
			files, err = hfFilesCtx(ctx, repo)
		}
		if err != nil {
			continue
		}
		reached = true
		h.judge(files)
		for _, f := range files {
			if smallest == 0 || f.Size < smallest {
				smallest = f.Size
			}
		}
		f, ok := pickQuick(files)
		if !ok {
			continue
		}
		fitted = true
		m := ModelRef{Source: "hf", Repo: repo, File: f.File}
		if err := resolveModel(ctx, &m); err != nil {
			lastErr = err
			continue
		}
		info, err := h.modelInfo(ctx, &m)
		if err != nil {
			lastErr = err
			continue
		}
		info.PlanCtx = 8192 // judged at the usual size; the start picks the size that fits
		solo := ""
		verdict := f.Verdict
		if verdict == "one" {
			if p := h.bestSolo(info, ""); p != nil {
				solo = p.Head
			} else if p := h.plan(info, ""); p.Fits {
				verdict = "pool"
			} else {
				planErr = errors.New(p.Reason)
				continue
			}
		} else if p := h.plan(info, ""); !p.Fits {
			// The size check only adds memory up; the planner knows what cannot be split (a
			// looped model's repeated layers stay on one computer). Try the next pick.
			planErr = errors.New(p.Reason)
			continue
		}
		blurb := ""
		if c := h.catalog(); c != nil {
			for _, p := range c.Picks {
				if p.Repo == repo {
					blurb = p.Blurb
				}
			}
		}
		return QuickChoice{Model: m, Solo: solo, Verdict: verdict, Note: f.Note, Blurb: blurb, Download: m.Size}, nil
	}
	if ctx.Err() != nil {
		return QuickChoice{}, errors.New("looking for a model that fits took too long; try again")
	}
	if fitted && lastErr == nil && planErr != nil {
		return QuickChoice{}, fmt.Errorf("the recommended models that fit by size cannot be laid out on the computers connected now: %w", planErr)
	}
	if fitted && lastErr != nil {
		return QuickChoice{}, fmt.Errorf("a model that fits was found, but could not be read: %w", lastErr)
	}
	if !reached {
		return QuickChoice{}, errors.New("could not reach Hugging Face to fetch the model list. Check the internet connection and try again")
	}
	return QuickChoice{}, fmt.Errorf("none of the recommended models fits the computers connected now (the smallest needs about %s of free memory). Add another computer under Computers, or close other apps and try again", humanBytes(smallest+smallest/5))
}

// quickLocal is a model already on one of the computers that runs well as it is: the last one
// used if it is still there, otherwise the largest that fits without the disk.
func (h *Host) quickLocal(ctx context.Context) (ModelRef, string, bool) {
	var best ModelRef
	var bestVerdict string
	var bestSize int64
	last, known := h.cfg.Get().LastModel, h.cfg.Get().Known
	for _, c := range h.chatModels() {
		if strings.HasPrefix(c.Node, "ext:") || c.Node == "" {
			continue
		}
		m := ModelRef{Source: "local", File: c.File, Node: c.Node, Title: c.Title, Size: c.Size}
		if k, ok := known[c.File]; ok {
			m = k // one Potluck downloaded: started the way it was first started (see chatSwitch)
		}
		info, err := h.modelInfo(ctx, &m)
		if err != nil {
			continue
		}
		info.PlanCtx = 8192
		p := h.planFor(info, "", c.Node)
		if !p.Fits || p.Overflow > 0 {
			continue
		}
		verdict := "one"
		if len(p.Shares) > 1 {
			verdict = "pool"
		}
		if last != nil && last.File == c.File {
			return m, verdict, true
		}
		if c.Size > bestSize {
			best, bestVerdict, bestSize = m, verdict, c.Size
		}
	}
	return best, bestVerdict, bestSize > 0
}
