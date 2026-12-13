package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const potluckLatestReleaseAPI = "https://api.github.com/repos/Fourcher/potluck/releases/latest"

type SelfUpdateReq struct {
	Version string `json:"version,omitempty"`
	URL     string `json:"url,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
	Force   bool   `json:"force,omitempty"`
}

type SelfUpdateResult struct {
	Updated bool   `json:"updated"`
	From    string `json:"from"`
	To      string `json:"to"`
	Note    string `json:"note,omitempty"`
}

type ghReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type ghRelease struct {
	TagName string           `json:"tag_name"`
	Assets  []ghReleaseAsset `json:"assets"`
}

func platformAssetName(goos, goarch string) string {
	switch goos {
	case "windows":
		if goarch == "arm64" {
			return "potluck-windows-arm64.exe"
		}
		return "potluck-windows-amd64.exe"
	case "darwin":
		return "potluck-darwin-" + goarch
	case "linux":
		return "potluck-linux-" + goarch
	}
	return ""
}

func parseSHA256Sum(sums, assetName string) string {
	for _, line := range strings.Split(sums, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		name := strings.TrimPrefix(f[1], "*")
		if name == assetName && len(f[0]) == 64 {
			return strings.ToLower(f[0])
		}
	}
	return ""
}

func allowedUpdateURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "github.com" || host == "objects.githubusercontent.com" || host == "release-assets.githubusercontent.com"
}

func fetchLatestReleaseAsset(ctx context.Context, goos, goarch string) (ver, assetURL, sha string, err error) {
	assetName := platformAssetName(goos, goarch)
	if assetName == "" {
		return "", "", "", fmt.Errorf("no release binary for %s/%s", goos, goarch)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, potluckLatestReleaseAPI, nil)
	if err != nil {
		return "", "", "", err
	}
	req.Header.Set("User-Agent", "potluck/"+version)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", "", fmt.Errorf("GitHub release check returned %s", resp.Status)
	}
	var rel ghRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&rel); err != nil {
		return "", "", "", err
	}
	ver = strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v")
	if ver == "" {
		return "", "", "", errors.New("latest release has no version tag")
	}
	var sumsURL string
	for _, a := range rel.Assets {
		if a.Name == assetName {
			assetURL = a.BrowserDownloadURL
		} else if a.Name == "SHA256SUMS.txt" {
			sumsURL = a.BrowserDownloadURL
		}
	}
	if assetURL == "" || sumsURL == "" {
		return "", "", "", fmt.Errorf("release %s is missing %s or SHA256SUMS.txt", ver, assetName)
	}
	if !allowedUpdateURL(assetURL) || !allowedUpdateURL(sumsURL) {
		return "", "", "", errors.New("unexpected release download host")
	}
	sReq, err := http.NewRequestWithContext(ctx, http.MethodGet, sumsURL, nil)
	if err != nil {
		return "", "", "", err
	}
	sReq.Header.Set("User-Agent", "potluck/"+version)
	sResp, err := client.Do(sReq)
	if err != nil {
		return "", "", "", err
	}
	defer sResp.Body.Close()
	if sResp.StatusCode != http.StatusOK {
		return "", "", "", fmt.Errorf("SHA256SUMS.txt returned %s", sResp.Status)
	}
	sumsBytes, err := io.ReadAll(io.LimitReader(sResp.Body, 256<<10))
	if err != nil {
		return "", "", "", err
	}
	sha = parseSHA256Sum(string(sumsBytes), assetName)
	if sha == "" {
		return "", "", "", fmt.Errorf("SHA256SUMS.txt has no checksum for %s", assetName)
	}
	return ver, assetURL, sha, nil
}

func replaceExecutableFromRelease(ctx context.Context, exe string, in SelfUpdateReq, onProgress func(string), beforeReplace func()) (SelfUpdateResult, error) {
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if runtime.GOOS == "darwin" && strings.Contains(exe, ".app/Contents/") {
		return SelfUpdateResult{}, errors.New("macOS app bundle updates must be run from the Potluck app menu")
	}
	targetVer, dlURL, wantSHA := strings.TrimPrefix(strings.TrimSpace(in.Version), "v"), strings.TrimSpace(in.URL), strings.ToLower(strings.TrimSpace(in.SHA256))
	if dlURL == "" || wantSHA == "" || targetVer == "" {
		v, u, s, err := fetchLatestReleaseAsset(ctx, runtime.GOOS, runtime.GOARCH)
		if err != nil {
			return SelfUpdateResult{}, err
		}
		targetVer, dlURL, wantSHA = v, u, s
	}
	if !allowedUpdateURL(dlURL) {
		return SelfUpdateResult{}, errors.New("update download URL is not from GitHub releases")
	}
	if len(wantSHA) != 64 {
		return SelfUpdateResult{}, errors.New("update requires a verified SHA-256 checksum")
	}
	if !in.Force && versionAtLeast(version, targetVer) {
		return SelfUpdateResult{Updated: false, From: version, To: targetVer, Note: "already up to date"}, nil
	}

	if onProgress != nil {
		onProgress("Downloading Potluck " + targetVer)
	}
	client := &http.Client{Timeout: 4 * time.Minute}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return SelfUpdateResult{}, err
	}
	req.Header.Set("User-Agent", "potluck/"+version)
	resp, err := client.Do(req)
	if err != nil {
		return SelfUpdateResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return SelfUpdateResult{}, fmt.Errorf("download returned %s", resp.Status)
	}
	staged := exe + ".new"
	f, err := os.OpenFile(staged, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return SelfUpdateResult{}, err
	}
	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, 256<<20))
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(staged)
		if copyErr != nil {
			return SelfUpdateResult{}, copyErr
		}
		return SelfUpdateResult{}, closeErr
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if gotSHA != wantSHA {
		_ = os.Remove(staged)
		return SelfUpdateResult{}, fmt.Errorf("update checksum mismatch (got %s, want %s)", gotSHA[:12], wantSHA[:12])
	}
	if beforeReplace != nil {
		beforeReplace()
	}
	if err := stageReplaceExecutable(exe, staged); err != nil {
		_ = os.Remove(staged)
		return SelfUpdateResult{}, err
	}
	return SelfUpdateResult{Updated: true, From: version, To: targetVer, Note: "updated to " + targetVer}, nil
}

func (a *Agent) selfUpdate(in SelfUpdateReq) (SelfUpdateResult, error) {
	exe, err := os.Executable()
	if err != nil {
		return SelfUpdateResult{}, err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	a.mu.Lock()
	busy := a.head.Running() || a.rpc.Running()
	a.mu.Unlock()
	if busy && !in.Force {
		return SelfUpdateResult{}, errors.New("a model is currently running on this computer; stop it first or force update")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := replaceExecutableFromRelease(ctx, exe, in, func(msg string) {
		a.note(msg, 0, 0)
	}, func() {
		if busy {
			a.Stop()
			a.stopAllAux()
		}
	})
	if err != nil || !res.Updated {
		return res, err
	}
	a.note("Restarting into Potluck "+res.To, 0, 0)
	scheduleRelaunch(exe)
	res.Note = "restarting into " + res.To
	return res, nil
}
