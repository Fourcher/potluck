package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ModelRef names one downloadable model file.
type ModelRef struct {
	Source string      `json:"source"` // hf | url | local
	Repo   string      `json:"repo"`
	File   string      `json:"file"`
	URL    string      `json:"url"`
	Size   int64       `json:"size"`
	SHA256 string      `json:"sha256"`
	Title  string      `json:"title"`
	Parts  []ModelPart `json:"parts,omitempty"` // every file, when the model comes as several
	Node   string      `json:"node,omitempty"`  // local: the computer whose disk holds the file
	// Vision is the model's image add-on (an "mmproj" file from the same repository), loaded
	// with it on the computer running the model so it can see pictures and screenshots.
	Vision *ModelPart `json:"vision,omitempty"`
	// Unchecked says why the model's files could not be looked up on Hugging Face (so its
	// checksum and its other pieces are unknown). A file already downloaded and verified
	// still runs; a new download waits until they can be looked up.
	Unchecked string `json:"unchecked,omitempty"`
}

// ModelPart is one file of a model that is split across several.
type ModelPart struct {
	File   string `json:"file"`
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// StoreFile is one quantisation of a model, with a verdict for this set of computers.
type StoreFile struct {
	File    string `json:"file"`
	Quant   string `json:"quant"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	Parts   int    `json:"parts"`   // >1: the model comes as several files
	Verdict string `json:"verdict"` // one | pool | stream | no
	// Estimates: expected speed for each way it can run, from the computers' benchmarks.
	// Measured: the speed seen when it actually ran here, when it has.
	Estimates []Estimate `json:"estimates,omitempty"`
	Measured  *Measured  `json:"measured,omitempty"`
	Note      string     `json:"note"`
}

// StoreModel is one entry in the model store.
type StoreModel struct {
	Source    string      `json:"source"` // hf | pirateface
	Repo      string      `json:"repo"`
	Downloads int64       `json:"downloads"`
	Likes     int64       `json:"likes"`
	Blurb     string      `json:"blurb,omitempty"`
	SizeNote  string      `json:"sizeNote,omitempty"`
	SizeBytes int64       `json:"sizeBytes,omitempty"`
	Seeds     int         `json:"seeds,omitempty"`
	Magnet    string      `json:"magnet,omitempty"`
	InfoHash  string      `json:"infoHash,omitempty"`
	Verdict   string      `json:"verdict,omitempty"`
	Note      string      `json:"note,omitempty"`
	Files     []StoreFile `json:"files,omitempty"`
	// Recommended marks the model Potluck suggests trying first.
	Recommended bool `json:"recommended,omitempty"`
	// Section groups the starting shelf: pick | trending | new | popular.
	Section string   `json:"section,omitempty"`
	GoodFor []string `json:"goodFor,omitempty"`
	Sources []string `json:"sources,omitempty"`
	Created string   `json:"created,omitempty"`
}

// recommended is the model Potluck suggests first: the daily catalog's pick when it has one.
func (h *Host) recommended() string {
	if c := h.catalog(); c != nil && len(c.Picks) > 0 {
		return c.Picks[0].Repo
	}
	return recommendedRepo
}

// recommendedRepo is the model Potluck suggests first when no catalog can be read at all; the
// catalog built into Potluck (catalog/models-v2.json, made from catalog/picks.json) always has
// picks, so this is a last resort, not a second list to keep in step.
const recommendedRepo = "AtomicChat/Inkling-2-Mini-Uncensored-GGUF"

var (
	treeCache   = map[string]treeEntry{}
	treeCacheMu sync.Mutex
)

// A repository's file list is kept for ten minutes: a file uploaded again under the same
// name (a new quantisation) has a new checksum, and an old one would fail every download.
const treeFor = 10 * time.Minute

type treeEntry struct {
	files []hfEntry
	at    time.Time
}

// forgetTree drops a repository's file list, after a download did not match it.
func forgetTree(repo string) {
	treeCacheMu.Lock()
	delete(treeCache, repo)
	treeCacheMu.Unlock()
}

type hfEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	LFS  *struct {
		OID string `json:"oid"`
	} `json:"lfs"`
}

func hfTree(repo string) ([]hfEntry, error) {
	return hfTreeCtx(context.Background(), repo)
}

func hfTreeCtx(ctx context.Context, repo string) ([]hfEntry, error) {
	treeCacheMu.Lock()
	if t, ok := treeCache[repo]; ok && time.Since(t.at) < treeFor {
		treeCacheMu.Unlock()
		return t.files, nil
	}
	treeCacheMu.Unlock()
	var t []hfEntry
	if err := httpGetJSONCtx(ctx, "https://huggingface.co/api/models/"+repo+"/tree/main?recursive=true", &t); err != nil {
		return nil, err
	}
	treeCacheMu.Lock()
	treeCache[repo] = treeEntry{files: t, at: time.Now()}
	treeCacheMu.Unlock()
	return t, nil
}

var (
	splitRe = regexp.MustCompile(`-(\d{5})-of-(\d{5})\.gguf$`)
	shaHex  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	quantRe = regexp.MustCompile(`(?i)[-.]((?:UD-)?(?:IQ\d[_A-Z0-9]*|Q\d[_A-Z0-9]*|BF16|F16|F32|MXFP4[_A-Z0-9]*))\.gguf$`)
)

// hfFiles lists the model files of a Hugging Face repository, smallest first.
func hfFiles(repo string) ([]StoreFile, error) {
	return hfFilesCtx(context.Background(), repo)
}

func hfFilesCtx(ctx context.Context, repo string) ([]StoreFile, error) {
	tree, err := hfTreeCtx(ctx, repo)
	if err != nil {
		return nil, err
	}
	byKey := map[string]*StoreFile{}
	var order []string
	for _, e := range tree {
		low := strings.ToLower(e.Path)
		base := low[strings.LastIndex(low, "/")+1:]
		if !strings.HasSuffix(low, ".gguf") || strings.Contains(low, "mmproj") || strings.Contains(low, "imatrix") || strings.HasPrefix(base, "mtp-") || strings.Contains(low, "lora") {
			continue // helper files (vision projector, calibration data, speculative head, adapter), not the model itself
		}
		key, parts := e.Path, 1
		if m := splitRe.FindStringSubmatch(e.Path); m != nil {
			key = splitRe.ReplaceAllString(e.Path, ".gguf")
			parts, _ = strconv.Atoi(m[2])
		}
		f := byKey[key]
		if f == nil {
			f = &StoreFile{File: e.Path, Parts: parts}
			if m := quantRe.FindStringSubmatch(key); m != nil {
				f.Quant = strings.ToUpper(m[1])
			} else {
				f.Quant = strings.TrimSuffix(key[strings.LastIndex(key, "/")+1:], ".gguf")
			}
			// A gated repository shows the checksum only to an account allowed to download it
			// (otherwise "****…"); without it the file is not checked, so take only a real one.
			if e.LFS != nil && shaHex.MatchString(e.LFS.OID) {
				f.SHA256 = e.LFS.OID
			}
			byKey[key] = f
			order = append(order, key)
		}
		f.Size += e.Size
	}
	var out []StoreFile
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	// Names with no standard size in them (e.g. "Model-Mix-16G"): show what tells them apart.
	var plain []*StoreFile
	for i := range out {
		if quantRe.FindStringSubmatch(out[i].File) == nil {
			plain = append(plain, &out[i])
		}
	}
	if len(plain) > 1 {
		pre := plain[0].Quant
		for _, f := range plain[1:] {
			for !strings.HasPrefix(f.Quant, pre) {
				pre = pre[:len(pre)-1]
			}
		}
		if i := strings.LastIndexAny(pre, "-_."); i > 0 {
			for _, f := range plain {
				f.Quant = f.Quant[i+1:]
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Size < out[j].Size })
	// Drop stray small files that sit beside the real model (anything under a tenth of the biggest).
	if n := len(out); n > 1 {
		kept := out[:0]
		for _, f := range out {
			if f.Size*10 >= out[n-1].Size || f.Size > 2<<30 {
				kept = append(kept, f)
			}
		}
		out = kept
	}
	return out, nil
}

// judge marks every file with what this set of computers can do with it.
func (h *Host) judge(files []StoreFile) {
	nodes := h.planNodes()
	cfg := h.cfg.Get()
	profiles, measured := cfg.Profiles, cfg.Measured
	var sum, biggest int64
	for _, n := range nodes {
		c := n.CPUBytes + n.GPUBytes
		if n.Unified {
			c = n.GPUBytes
		}
		sum += c
		if c > biggest {
			biggest = c
		}
	}
	// The biggest model a computer could stream from its disk, for the families InferSSD knows.
	var streamName string
	var streamDisk int64
	for _, n := range nodes {
		if n.StreamVariant != "" && n.DiskFree > streamDisk {
			streamName, streamDisk = n.Name, n.DiskFree
		}
	}
	for i := range files {
		f := &files[i]
		need := f.Size + f.Size/25 + perDeviceOverhead // a little room for working memory
		switch {
		case need <= biggest:
			f.Verdict, f.Note = "one", "Fits on one of your computers."
		case need+int64(len(nodes))*perDeviceOverhead <= sum:
			f.Verdict, f.Note = "pool", "Too big for any one computer. Runs across your computers together."
		case streamName != "" && streamNamePattern.MatchString(f.File) && f.Size+(4<<30) <= streamDisk:
			f.Verdict, f.Note = "stream", fmt.Sprintf("Too big for your computers' memory, but %s may run it by streaming from its disk. Checked when you set it up.", streamName)
		default:
			short := need + int64(len(nodes))*perDeviceOverhead - sum
			if short <= 0 {
				short = need - biggest
			}
			if short <= 0 {
				short = perDeviceOverhead
			}
			f.Verdict, f.Note = "no", fmt.Sprintf("Needs about %s more memory than your computers offer.", humanBytes(short))
		}
		if f.Verdict != "no" {
			f.Estimates = estimateFile(*f, nodes, profiles)
			for i := range measured {
				if measured[i].File == f.File {
					f.Measured = &measured[i]
					break
				}
			}
		}
	}
}

// storeSearch looks for models on Hugging Face or PirateFace.
func (h *Host) storeSearch(source, q string) ([]StoreModel, error) {
	return h.storeSearchCtx(context.Background(), source, q)
}

func (h *Host) storeSearchCtx(ctx context.Context, source, q string) ([]StoreModel, error) {
	q = strings.TrimSpace(q)
	if source == "pirateface" {
		models, err := pirateSearch(q)
		if err != nil {
			return nil, err
		}
		h.judgePirate(models)
		return models, nil
	}
	if q == "" {
		// The starting shelf: the catalog's picks (checked against these computers), then
		// what is trending, new and popular on Hugging Face (sizes checked when opened).
		cat := h.catalog()
		rec := h.recommended()
		var out []StoreModel
		for _, p := range cat.Picks {
			out = append(out, StoreModel{Source: "hf", Repo: p.Repo, Blurb: p.Blurb, GoodFor: p.GoodFor, Sources: p.Sources, Section: "pick", Recommended: p.Repo == rec})
		}
		var wg sync.WaitGroup
		for i := range out {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if files, err := hfFilesCtx(ctx, out[i].Repo); err == nil {
					h.judge(files)
					out[i].Files = files
				}
			}(i)
		}
		wg.Wait()
		for _, l := range []struct {
			name string
			list []CatalogEntry
		}{{"trending", cat.Trending}, {"new", cat.New}, {"popular", cat.Popular}} {
			for _, e := range l.list {
				out = append(out, StoreModel{Source: "hf", Repo: e.Repo, Downloads: e.Downloads, Likes: e.Likes, Created: e.Created, Section: l.name})
			}
		}
		return out, nil
	}
	var res []struct {
		ID        string `json:"id"`
		Downloads int64  `json:"downloads"`
		Likes     int64  `json:"likes"`
	}
	u := "https://huggingface.co/api/models?filter=gguf&sort=downloads&direction=-1&limit=24&search=" + url.QueryEscape(q)
	if err := httpGetJSONCtx(ctx, u, &res); err != nil {
		return nil, fmt.Errorf("could not reach Hugging Face: %w", err)
	}
	out := make([]StoreModel, 0, len(res))
	for _, r := range res {
		out = append(out, StoreModel{Source: "hf", Repo: r.ID, Downloads: r.Downloads, Likes: r.Likes, Recommended: r.ID == h.recommended()})
	}
	// Concurrently inspect top search results (bounded 8s deadline, max 6 in flight) so search
	// results immediately display fit badges and "Set up best fit" buttons.
	inspectN := len(out)
	if inspectN > 10 {
		inspectN = 10
	}
	if inspectN > 0 {
		fetchCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		sem := make(chan struct{}, 6)
		filesByIdx := make([][]StoreFile, inspectN)
		var wg sync.WaitGroup
		for i := 0; i < inspectN; i++ {
			wg.Add(1)
			go func(idx int, repo string) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-fetchCtx.Done():
					return
				}
				if fs, err := hfFilesCtx(fetchCtx, repo); err == nil {
					filesByIdx[idx] = fs
				}
			}(i, out[i].Repo)
		}
		wg.Wait()
		for i := 0; i < inspectN; i++ {
			if len(filesByIdx[i]) > 0 {
				h.judge(filesByIdx[i])
				out[i].Files = filesByIdx[i]
			}
		}
	}
	return out, nil
}

var pirateLine = regexp.MustCompile(`^(\S+/\S+)\s+([\d.]+\s*[KMGT]i?B)\s+(\d+)\s+seeds?\s+(magnet:\S+)`)
var pirateBaseURL = "https://pirateface.co"

// MagnetInfo holds parsed fields from a BitTorrent magnet URI (v1 btih or v2 btmh).
type MagnetInfo struct {
	Raw         string   `json:"raw"`
	InfoHash    string   `json:"infoHash"`
	DisplayName string   `json:"displayName,omitempty"`
	Trackers    []string `json:"trackers,omitempty"`
	WebSeeds    []string `json:"webSeeds,omitempty"`
}

// PirateDownloadResult reports the outcome of a PirateFace magnet/torrent download.
type PirateDownloadResult struct {
	File     string `json:"file"`
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256,omitempty"`
	Verified bool   `json:"verified"`
	Method   string `json:"method"` // webseed | aria2c | transmission-cli | webtorrent
	InfoHash string `json:"infoHash,omitempty"`
}

// parseHumanSize converts human-readable sizes like "18.4 GB", "750 MB", "1.2 TiB" into bytes.
func parseHumanSize(s string) int64 {
	s = strings.TrimSpace(strings.ToUpper(s))
	if s == "" {
		return 0
	}
	var unit int64 = 1
	for _, u := range []struct {
		suf  string
		mult int64
	}{
		{"TIB", 1 << 40}, {"TB", 1 << 40},
		{"GIB", 1 << 30}, {"GB", 1 << 30},
		{"MIB", 1 << 20}, {"MB", 1 << 20},
		{"KIB", 1 << 10}, {"KB", 1 << 10},
		{"B", 1},
	} {
		if strings.HasSuffix(s, u.suf) {
			unit = u.mult
			s = strings.TrimSpace(strings.TrimSuffix(s, u.suf))
			break
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return int64(v * float64(unit))
}

var (
	btihHexRe    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	btihBase32Re = regexp.MustCompile(`^[a-z2-7]{32}$`)
	btmhHexRe    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// allowPrivateWebSeeds is only enabled by unit tests running local httptest web-seeds.
	allowPrivateWebSeeds = false
)

func isPublicHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return false
	}
	if ip := net.ParseIP(h); ip != nil {
		return !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() && !ip.IsUnspecified() && !ip.IsMulticast()
	}
	ips, err := net.LookupIP(h)
	if err != nil || len(ips) == 0 {
		return false
	}
	for _, ip := range ips {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
			return false
		}
	}
	return true
}

func safeWebSeedURL(raw string) bool {
	pu, err := url.Parse(raw)
	if err != nil || pu.Host == "" {
		return false
	}
	if allowPrivateWebSeeds {
		return pu.Scheme == "https" || pu.Scheme == "http"
	}
	if pu.Scheme != "https" {
		return false
	}
	return isPublicHost(pu.Hostname())
}

// parseMagnet parses and validates a magnet URI, extracting infohash, display name, trackers, and web seeds.
func parseMagnet(raw string) (MagnetInfo, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "magnet") {
		return MagnetInfo{}, errors.New("not a valid magnet link")
	}
	q := u.Query()
	var hash string
	for _, xt := range q["xt"] {
		low := strings.ToLower(strings.TrimSpace(xt))
		if h, ok := strings.CutPrefix(low, "urn:btih:"); ok && (btihHexRe.MatchString(h) || btihBase32Re.MatchString(h)) {
			hash = h
			break
		}
		if h, ok := strings.CutPrefix(low, "urn:btmh:1220"); ok && btmhHexRe.MatchString(h) {
			hash = h
			break
		}
	}
	if hash == "" {
		return MagnetInfo{}, errors.New("magnet link has no valid BitTorrent infohash (xt=urn:btih:... or urn:btmh:...)")
	}
	info := MagnetInfo{
		Raw:         raw,
		InfoHash:    hash,
		DisplayName: strings.TrimSpace(q.Get("dn")),
		Trackers:    q["tr"],
	}
	for _, ws := range q["ws"] {
		ws = strings.TrimSpace(ws)
		if safeWebSeedURL(ws) {
			info.WebSeeds = append(info.WebSeeds, ws)
		}
	}
	return info, nil
}

// judgePirate runs Potluck's cluster fit check (judge) on every PirateFace search result
// so users see whether each torrent fits on one computer, pooled, or via disk streaming.
func (h *Host) judgePirate(models []StoreModel) {
	if len(models) == 0 {
		return
	}
	files := make([]StoreFile, len(models))
	for i, m := range models {
		name := filepath.Base(m.Repo)
		if !strings.HasSuffix(strings.ToLower(name), ".gguf") {
			name += ".gguf"
		}
		files[i] = StoreFile{File: name, Quant: m.SizeNote, Size: m.SizeBytes}
	}
	h.judge(files)
	for i := range models {
		if models[i].SizeBytes <= 0 {
			continue
		}
		models[i].Verdict = files[i].Verdict
		models[i].Note = files[i].Note
		models[i].Files = []StoreFile{files[i]}
	}
}

// pirateSearch reads PirateFace's plain-text search.
func pirateSearch(q string) ([]StoreModel, error) {
	if q == "" {
		q = "gguf"
	}
	req, err := http.NewRequest("GET", strings.TrimRight(pirateBaseURL, "/")+"/s/"+url.PathEscape(q), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	res, err := apiClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach PirateFace: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("PirateFace answered %s", res.Status)
	}
	body, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	var out []StoreModel
	for _, line := range strings.Split(string(body), "\n") {
		m := pirateLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		seeds, _ := strconv.Atoi(m[3])
		sz := parseHumanSize(m[2])
		var ih string
		if mi, err := parseMagnet(m[4]); err == nil {
			ih = mi.InfoHash
		}
		out = append(out, StoreModel{
			Source: "pirateface", Repo: m[1], SizeNote: m[2], SizeBytes: sz,
			Seeds: seeds, Magnet: m[4], InfoHash: ih,
		})
		if len(out) >= 200 {
			break
		}
	}
	return out, nil
}

// StartPirateDownload downloads a PirateFace magnet into the main computer's models directory,
// using an embedded HTTP web-seed (ws=) if present or an installed BitTorrent CLI (aria2c,
// transmission-cli, webtorrent), and verifies expectedSHA256 when provided.
func (h *Host) StartPirateDownload(ctx context.Context, magnet, repo, expectedSHA256 string) (*PirateDownloadResult, error) {
	return h.startPirateDownloadProg(ctx, magnet, repo, expectedSHA256, nil)
}

func (h *Host) startPirateDownloadProg(ctx context.Context, magnet, repo, expectedSHA256 string, prog Progress) (*PirateDownloadResult, error) {
	mi, err := parseMagnet(magnet)
	if err != nil {
		return nil, err
	}
	if h == nil || h.a == nil || h.a.dir == "" {
		return nil, errors.New("no local model directory configured")
	}
	modelsDir := filepath.Join(h.a.dir, "models")
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		return nil, err
	}
	expectedSHA256 = strings.ToLower(strings.TrimSpace(expectedSHA256))
	if expectedSHA256 != "" && !shaHex.MatchString(expectedSHA256) {
		return nil, errors.New("expected SHA-256 must be 64 hex characters")
	}

	// 1. Prefer direct HTTP/HTTPS web-seed (BEP 19) when present in the magnet URI.
	// Download into a .part file first so a failed or cancelled fetch never leaves a corrupt
	// .gguf in models/. If web-seeds fail and a BitTorrent CLI is available, fall back to it.
	var webSeedErr error
	if len(mi.WebSeeds) > 0 {
		name := mi.DisplayName
		if name == "" {
			name = filepath.Base(repo)
		}
		name = filepath.Base(strings.TrimSpace(name))
		if name == "" || name == "." || name == "/" {
			name = "pirateface-" + mi.InfoHash[:min(12, len(mi.InfoHash))] + ".gguf"
		}
		if !strings.HasSuffix(strings.ToLower(name), ".gguf") {
			name += ".gguf"
		}
		dest := filepath.Join(modelsDir, name)
		part := dest + ".part"
		for _, ws := range mi.WebSeeds {
			// Prefer multi-stream resumable downloadFile when the web-seed reports Content-Length;
			// fall back to simpleDownloadHash if range probes fail.
			if sz, rerr := remoteSize(ctx, ws); rerr == nil && sz > 0 {
				if err := downloadFile(ctx, ws, dest, sz, expectedSHA256, 16, prog); err == nil {
					sum := expectedSHA256
					if sum == "" {
						sum, _ = sha256File(dest)
					}
					return &PirateDownloadResult{
						File: name, Path: dest, Size: sz, SHA256: sum,
						Verified: expectedSHA256 != "" && strings.EqualFold(sum, expectedSHA256),
						Method:   "webseed", InfoHash: mi.InfoHash,
					}, nil
				} else if strings.Contains(err.Error(), "download is damaged") || strings.Contains(err.Error(), "checksum mismatch") || ctx.Err() != nil {
					webSeedErr = err
					break
				}
			}
			_ = os.Remove(part)
			if sum, err := simpleDownloadHash(ctx, ws, part, expectedSHA256); err == nil {
				if err := os.Rename(part, dest); err != nil {
					_ = os.Remove(part)
					return nil, err
				}
				st, statErr := os.Stat(dest)
				if statErr != nil {
					return nil, statErr
				}
				return &PirateDownloadResult{
					File: name, Path: dest, Size: st.Size(), SHA256: sum,
					Verified: expectedSHA256 != "" && strings.EqualFold(sum, expectedSHA256),
					Method:   "webseed", InfoHash: mi.InfoHash,
				}, nil
			} else {
				_ = os.Remove(part)
				webSeedErr = err
			}
		}
		if webSeedErr != nil && (strings.Contains(webSeedErr.Error(), "checksum mismatch") || strings.Contains(webSeedErr.Error(), "download is damaged") || ctx.Err() != nil) {
			return nil, fmt.Errorf("web-seed download failed: %w", webSeedErr)
		}
	}

	// 2. Otherwise use an installed BitTorrent CLI into a deterministic staging subdir so
	// interrupted torrent downloads can resume instead of starting over.
	btTool := ""
	for _, cand := range []string{"aria2c", "transmission-cli", "webtorrent"} {
		if findTool(cand) != "" {
			btTool = cand
			break
		}
	}
	if btTool == "" {
		if webSeedErr != nil {
			return nil, fmt.Errorf("web-seed download failed: %w", webSeedErr)
		}
		return nil, fmt.Errorf("no BitTorrent client (aria2c, transmission-cli, or webtorrent) is installed on this computer to fetch magnet %s", mi.InfoHash)
	}
	stageDir := filepath.Join(modelsDir, ".pirate-"+mi.InfoHash[:min(12, len(mi.InfoHash))])
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return nil, err
	}
	removeStage := false
	defer func() {
		if removeStage {
			_ = os.RemoveAll(stageDir)
		}
	}()

	var method string
	var cmd *exec.Cmd
	switch btTool {
	case "aria2c":
		method = "aria2c"
		cmd = exec.CommandContext(ctx, "aria2c", "--continue=true", "--seed-time=0", "--dir", stageDir, "--bt-stop-timeout=300", mi.Raw)
	case "transmission-cli":
		method = "transmission-cli"
		cmd = exec.CommandContext(ctx, "transmission-cli", "-w", stageDir, mi.Raw)
	case "webtorrent":
		method = "webtorrent"
		cmd = exec.CommandContext(ctx, "webtorrent", "download", mi.Raw, "-o", stageDir)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("%s failed: %v (%s)", method, err, trimTo(strings.TrimSpace(string(out)), 300))
	}
	removeStage = true

	// Locate the downloaded .gguf files (preserving all shards of multi-part GGUFs) or largest file.
	var picked string
	var pickedSize int64
	var ggufs []string
	_ = filepath.WalkDir(stageDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		isGGUF := strings.HasSuffix(strings.ToLower(d.Name()), ".gguf")
		if isGGUF {
			ggufs = append(ggufs, p)
		}
		pickedGGUF := strings.HasSuffix(strings.ToLower(picked), ".gguf")
		if picked == "" || (isGGUF && !pickedGGUF) || (isGGUF == pickedGGUF && info.Size() > pickedSize) {
			picked, pickedSize = p, info.Size()
		}
		return nil
	})
	if picked == "" {
		return nil, errors.New("torrent finished but produced no model file")
	}
	sort.Strings(ggufs)
	if len(ggufs) > 0 {
		// For split GGUF torrents, pick part 1 as the primary entry file.
		for _, g := range ggufs {
			if firstPart.MatchString(filepath.Base(g)) {
				picked = g
				if st, err := os.Stat(g); err == nil {
					pickedSize = st.Size()
				}
				break
			}
		}
	}
	sum, err := sha256File(picked)
	if err != nil {
		return nil, err
	}
	if expectedSHA256 != "" && !strings.EqualFold(sum, expectedSHA256) {
		return nil, fmt.Errorf("SHA-256 mismatch for %s: got %s, want %s", filepath.Base(picked), sum, expectedSHA256)
	}
	finalName := filepath.Base(picked)
	finalPath := filepath.Join(modelsDir, finalName)
	if len(ggufs) > 1 {
		for _, g := range ggufs {
			dst := filepath.Join(modelsDir, filepath.Base(g))
			if err := os.Rename(g, dst); err != nil {
				return nil, err
			}
		}
	} else if err := os.Rename(picked, finalPath); err != nil {
		return nil, err
	}
	return &PirateDownloadResult{
		File: finalName, Path: finalPath, Size: pickedSize, SHA256: sum,
		Verified: expectedSHA256 != "", Method: method, InfoHash: mi.InfoHash,
	}, nil
}

func findTool(name string) string {
	p, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return p
}

// resolveModel fills in the download address, size and checksum.
func resolveModel(ctx context.Context, m *ModelRef) error {
	if m.Source == "local" {
		if m.Node == "" || m.File == "" {
			return errors.New("pick a model file first")
		}
		m.File = filepath.Base(m.File)
		if m.Title == "" {
			m.Title = strings.TrimSuffix(splitRe.ReplaceAllString(m.File, ".gguf"), ".gguf")
		}
		return nil
	}
	if m.URL == "" && m.Repo != "" {
		if m.File == "" {
			return errors.New("pick a model file first")
		}
		m.Source = "hf"
		m.URL = "https://huggingface.co/" + m.Repo + "/resolve/main/" + (&url.URL{Path: m.File}).EscapedPath()
		hfURL := func(path string) string {
			return "https://huggingface.co/" + m.Repo + "/resolve/main/" + (&url.URL{Path: path}).EscapedPath()
		}
		tree, err := hfTreeCtx(ctx, m.Repo)
		m.Unchecked = ""
		if err != nil {
			m.Unchecked = err.Error()
		} else {
			m.Vision = nil
			for _, pref := range []string{"f16", "bf16", ""} { // full precision first: it is small
				for _, e := range tree {
					low := strings.ToLower(e.Path)
					if m.Vision == nil && strings.Contains(low, "mmproj") && strings.HasSuffix(low, pref+".gguf") {
						sha := ""
						if e.LFS != nil && shaHex.MatchString(e.LFS.OID) {
							sha = e.LFS.OID
						}
						m.Vision = &ModelPart{File: e.Path[strings.LastIndex(e.Path, "/")+1:], URL: hfURL(e.Path), Size: e.Size, SHA256: sha}
					}
				}
			}
			key := splitRe.ReplaceAllString(m.File, ".gguf")
			split := key != m.File
			m.Parts, m.Size = nil, 0
			for _, e := range tree {
				sha := ""
				if e.LFS != nil && shaHex.MatchString(e.LFS.OID) {
					sha = e.LFS.OID
				}
				switch {
				case split && splitRe.MatchString(e.Path) && splitRe.ReplaceAllString(e.Path, ".gguf") == key:
					// One of the files of a model that comes in several pieces.
					m.Parts = append(m.Parts, ModelPart{File: e.Path[strings.LastIndex(e.Path, "/")+1:], URL: hfURL(e.Path), Size: e.Size, SHA256: sha})
					m.Size += e.Size
				case !split && e.Path == m.File:
					m.Size, m.SHA256 = e.Size, sha
				}
			}
			if split {
				if len(m.Parts) == 0 {
					return errors.New("could not find that model's files on Hugging Face")
				}
				sort.Slice(m.Parts, func(i, j int) bool { return m.Parts[i].File < m.Parts[j].File })
				m.URL, m.SHA256 = m.Parts[0].URL, ""
				if m.Title == "" {
					m.Title = strings.TrimSuffix(key[strings.LastIndex(key, "/")+1:], ".gguf")
				}
				m.File = m.Parts[0].File
			}
		}
	}
	if m.URL == "" {
		return errors.New("no download address for this model")
	}
	if u, err := url.Parse(m.URL); err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("the model address must start with https://")
	}
	if m.File == "" {
		u, _ := url.Parse(m.URL)
		m.File = u.Path[strings.LastIndex(u.Path, "/")+1:]
	}
	if !strings.HasSuffix(strings.ToLower(m.File), ".gguf") {
		return errors.New("only .gguf model files are supported")
	}
	if m.Size == 0 {
		c, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		size, err := remoteSize(c, m.URL)
		if err != nil {
			return fmt.Errorf("could not reach the model file: %w", err)
		}
		m.Size = size
	}
	if m.Title == "" {
		m.Title = strings.TrimSuffix(m.File[strings.LastIndex(m.File, "/")+1:], ".gguf")
	}
	m.File = m.File[strings.LastIndex(m.File, "/")+1:]
	return nil
}
