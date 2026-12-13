package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// DownloadJob tracks one non-destructive background download (pre-fetch, .part resume, or PirateFace)
// so a user can fetch models while the active model keeps serving chat and API requests.
type DownloadJob struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"` // prefetch | resume | pirate
	Node      string    `json:"node"`
	NodeName  string    `json:"nodeName"`
	File      string    `json:"file"`
	Repo      string    `json:"repo,omitempty"`
	Status    string    `json:"status"` // downloading | done | cancelled | error
	Msg       string    `json:"msg,omitempty"`
	Error     string    `json:"error,omitempty"`
	Done      int64     `json:"done"`
	Total     int64     `json:"total"`
	StartedAt time.Time `json:"startedAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	cancel    context.CancelFunc
}

func (h *Host) Downloads() []DownloadJob {
	h.dlMu.Lock()
	defer h.dlMu.Unlock()
	out := make([]DownloadJob, 0, len(h.downloads))
	cutoff := time.Now().Add(-30 * time.Minute)
	for id, j := range h.downloads {
		if j.Status != "downloading" && j.UpdatedAt.Before(cutoff) {
			delete(h.downloads, id)
			continue
		}
		out = append(out, *j)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Status == "downloading") != (out[j].Status == "downloading") {
			return out[i].Status == "downloading"
		}
		return out[i].StartedAt.After(out[j].StartedAt)
	})
	return out
}

func (h *Host) CancelDownload(id string) bool {
	h.dlMu.Lock()
	j := h.downloads[id]
	if j == nil {
		// Also match by file basename if caller passed node/file or bare file.
		for _, cand := range h.downloads {
			if cand.Status == "downloading" && (cand.File == id || cand.Node+"/"+cand.File == id) {
				j = cand
				break
			}
		}
	}
	if j == nil || j.Status != "downloading" {
		h.dlMu.Unlock()
		return false
	}
	cancel := j.cancel
	j.Status = "cancelled"
	j.Msg = "Paused (partial download kept for resume)"
	j.UpdatedAt = time.Now()
	h.dlMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return true
}

func (h *Host) StartPrefetch(ctx context.Context, nodeID string, m ModelRef) (*DownloadJob, error) {
	if nodeID == "" {
		// Prefer the configured head choice or main/biggest online node.
		h.mu.Lock()
		if hc := h.cfg.Get().HeadChoice; hc != "" {
			if n := h.nodes[hc]; n != nil && n.Online {
				nodeID = hc
			}
		}
		if nodeID == "" {
			var bestOffer int64 = -1
			for id, n := range h.nodes {
				if n.Online && n.Offer > bestOffer {
					nodeID, bestOffer = id, n.Offer
				}
			}
		}
		if nodeID == "" {
			nodeID = h.id.FP
		}
		h.mu.Unlock()
	}
	if err := resolveModel(ctx, &m); err != nil {
		return nil, err
	}
	if m.Source == "local" {
		return nil, errors.New("that model is already on disk")
	}
	h.cfg.Update(func(c *Config) {
		if c.Known == nil {
			c.Known = map[string]ModelRef{}
		}
		c.Known[m.File] = m
	})
	return h.launchFetchJob("prefetch", nodeID, m)
}

func (h *Host) ResumeDownload(ctx context.Context, nodeID, file string) (*DownloadJob, error) {
	file = filepath.Base(strings.TrimSpace(file))
	if file == "" {
		return nil, errors.New("missing model filename")
	}
	known, ok := h.cfg.Get().Known[file]
	if !ok {
		return nil, errors.New("Potluck does not have the download source for " + file + " anymore; re-select it from the model library")
	}
	if known.Unchecked != "" || known.URL == "" {
		if err := resolveModel(ctx, &known); err != nil {
			return nil, err
		}
		h.cfg.Update(func(c *Config) {
			if c.Known == nil {
				c.Known = map[string]ModelRef{}
			}
			c.Known[known.File] = known
		})
	}
	if nodeID == "" {
		nodeID = h.id.FP
	}
	return h.launchFetchJob("resume", nodeID, known)
}

func (h *Host) launchFetchJob(kind, nodeID string, m ModelRef) (*DownloadJob, error) {
	jobID := nodeID + "/" + filepath.Base(m.File)
	h.dlMu.Lock()
	if h.downloads == nil {
		h.downloads = map[string]*DownloadJob{}
	}
	if cur := h.downloads[jobID]; cur != nil && cur.Status == "downloading" {
		cp := *cur
		h.dlMu.Unlock()
		return &cp, nil
	}
	jctx, cancel := context.WithCancel(context.Background())
	now := time.Now()
	job := &DownloadJob{
		ID:        jobID,
		Kind:      kind,
		Node:      nodeID,
		NodeName:  h.nodeName(nodeID),
		File:      filepath.Base(m.File),
		Repo:      m.Repo,
		Status:    "downloading",
		Msg:       "Starting background download",
		Total:     m.Size,
		StartedAt: now,
		UpdatedAt: now,
		cancel:    cancel,
	}
	h.downloads[jobID] = job
	cp := *job
	h.dlMu.Unlock()

	go func() {
		defer cancel()
		req := FetchModelReq{
			URL:        m.URL,
			File:       m.File,
			Size:       m.Size,
			SHA256:     m.SHA256,
			Parts:      m.Parts,
			Vision:     m.Vision,
			For:        "prefetch:" + filepath.Base(m.File),
			HFKey:      currentHFKey(),
			Unchecked:  m.Unchecked,
			Background: true,
		}
		// Poll disk storage progress periodically while fetch_model runs in background.
		stopPoll := make(chan struct{})
		go func() {
			t := time.NewTicker(2 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-stopPoll:
					return
				case <-jctx.Done():
					return
				case <-t.C:
					var rep StorageReport
					if h.call(nodeID, "storage", nil, &rep, 10*time.Second) == nil {
						for _, mf := range rep.Models {
							if mf.File == filepath.Base(m.File) {
								h.dlMu.Lock()
								if job.Status == "downloading" {
									if mf.Complete {
										job.Done = mf.Size
									} else if mf.DoneBytes > 0 {
										job.Done = mf.DoneBytes
									}
									if mf.Size > 0 && job.Total == 0 {
										job.Total = mf.Size
									}
									job.Msg = "Downloading in background"
									job.UpdatedAt = time.Now()
								}
								h.dlMu.Unlock()
								break
							}
						}
					}
				}
			}
		}()

		err := h.callCtx(jctx, nodeID, "fetch_model", req, nil, 24*time.Hour)
		close(stopPoll)

		h.dlMu.Lock()
		defer h.dlMu.Unlock()
		job.UpdatedAt = time.Now()
		if err != nil {
			if jctx.Err() != nil || job.Status == "cancelled" {
				job.Status = "cancelled"
				job.Msg = "Paused (partial download kept for resume)"
			} else {
				job.Status = "error"
				job.Error = err.Error()
				job.Msg = "Download failed"
			}
			return
		}
		job.Status = "done"
		job.Done = job.Total
		job.Msg = "Ready on " + job.NodeName
	}()

	return &cp, nil
}

func (h *Host) StartPirateDownloadAsync(magnet, repo, expectedSHA256 string) (*DownloadJob, error) {
	mi, err := parseMagnet(magnet)
	if err != nil {
		return nil, err
	}
	if expectedSHA256 != "" && !shaHex.MatchString(expectedSHA256) {
		return nil, errors.New("expected SHA-256 must be 64 hex characters")
	}
	fileName := mi.DisplayName
	if fileName == "" && repo != "" {
		fileName = filepath.Base(repo)
	}
	if fileName == "" {
		fileName = "pirateface-" + mi.InfoHash[:min(12, len(mi.InfoHash))] + ".gguf"
	}
	jobID := "pirate:" + mi.InfoHash[:min(16, len(mi.InfoHash))]

	h.dlMu.Lock()
	if h.downloads == nil {
		h.downloads = map[string]*DownloadJob{}
	}
	if cur := h.downloads[jobID]; cur != nil && cur.Status == "downloading" {
		cp := *cur
		h.dlMu.Unlock()
		return &cp, nil
	}
	jctx, cancel := context.WithCancel(context.Background())
	now := time.Now()
	job := &DownloadJob{
		ID:        jobID,
		Kind:      "pirate",
		Node:      h.id.FP,
		NodeName:  h.selfName(),
		File:      fileName,
		Repo:      repo,
		Status:    "downloading",
		Msg:       "Fetching via PirateFace",
		StartedAt: now,
		UpdatedAt: now,
		cancel:    cancel,
	}
	h.downloads[jobID] = job
	cp := *job
	h.dlMu.Unlock()

	go func() {
		defer cancel()
		res, err := h.startPirateDownloadProg(jctx, magnet, repo, expectedSHA256, func(done, total int64, msg string) {
			h.dlMu.Lock()
			if job.Status == "downloading" {
				job.Done, job.Total = done, total
				if msg != "" {
					job.Msg = msg
				}
				job.UpdatedAt = time.Now()
			}
			h.dlMu.Unlock()
		})
		h.dlMu.Lock()
		defer h.dlMu.Unlock()
		job.UpdatedAt = time.Now()
		if err != nil {
			if jctx.Err() != nil || job.Status == "cancelled" {
				job.Status = "cancelled"
				job.Msg = "Paused"
			} else {
				job.Status = "error"
				job.Error = err.Error()
				job.Msg = "PirateFace download failed"
			}
			return
		}
		job.Status = "done"
		job.File = res.File
		job.Done, job.Total = res.Size, res.Size
		job.Msg = fmt.Sprintf("Downloaded via %s (%s)", res.Method, humanBytes(res.Size))
	}()

	return &cp, nil
}
