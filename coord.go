package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Shared compute-machine coordination (e.g. sharing LLMOS, Monolith, and MacBook Pro with
// other scheduled workloads). Potluck stays strictly read-only on any external hold file
// pointed to by POTLUCK_HOLD_FILE, and provides full cluster Yield plus CLI status/stop/yield
// helpers so stopping or handing off compute machines never leaves stray child engines behind.

// holdUntil reads an optional external hold file (path from POTLUCK_HOLD_FILE) read-only.
// Accepted formats:
//   - a Unix epoch integer in seconds (active while epoch > now.Unix())
//   - an RFC3339 timestamp (active while ts > now)
//   - the literal word "hold" or "pause" (active indefinitely until the file is cleared)
//
// Missing or unreadable files mean no hold is active.
func holdUntil(path string, now time.Time) (active bool, until time.Time, reason string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return false, time.Time{}, ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return false, time.Time{}, ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		low := strings.ToLower(s)
		if low == "0" || low == "false" || low == "off" || low == "clear" {
			return false, time.Time{}, ""
		}
		if low == "hold" || low == "pause" || low == "paused" || low == "1" || low == "true" {
			return true, time.Time{}, "compute hold active (" + path + ")"
		}
		if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
			t := time.Unix(secs, 0)
			if t.After(now) {
				return true, t, fmt.Sprintf("compute hold active until %s", t.Format(time.RFC3339))
			}
			return false, t, ""
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			if t.After(now) {
				return true, t, fmt.Sprintf("compute hold active until %s", t.Format(time.RFC3339))
			}
			return false, t, ""
		}
		break
	}
	return false, time.Time{}, ""
}

// localHoldActive reports whether this machine has an active external compute hold via
// POTLUCK_HOLD_FILE.
func localHoldActive(now time.Time) (bool, string) {
	active, _, reason := holdUntil(os.Getenv("POTLUCK_HOLD_FILE"), now)
	return active, reason
}

// YieldReport summarizes a cluster-wide compute yield.
type YieldReport struct {
	StoppedMain bool              `json:"stoppedMain"`
	StoppedCrew int               `json:"stoppedCrew"`
	NodesCleared []string         `json:"nodesCleared"`
	NodeErrors  map[string]string `json:"nodeErrors,omitempty"`
}

// Yield cleanly releases ALL compute across the cluster: stops the main model, cancels and
// unloads every crew member and helper engine on every online node, clears auto-resume state
// (asleep/paused/retry), and optionally disables lending on connected nodes when pauseLending
// is true. Designed for clean handoff on shared compute machines without leaving stray child
// engines running on remote helpers.
func (h *Host) Yield(pauseLending bool) YieldReport {
	rep := YieldReport{NodeErrors: map[string]string{}}
	h.mu.Lock()
	h.yielded = true
	rep.StoppedMain = h.cluster.Phase != "idle"
	h.asleep, h.paused, h.pausedInfo, h.pauseWhy = nil, nil, nil, ""
	h.retry, h.retryWait = nil, 0
	var crewCancel []context.CancelFunc
	for name, c := range h.crew {
		if c != nil && c.cancel != nil {
			crewCancel = append(crewCancel, c.cancel)
		}
		delete(h.crew, name)
		rep.StoppedCrew++
	}
	var ids []string
	names := map[string]string{}
	for id, n := range h.nodes {
		if n.Online {
			ids = append(ids, id)
			names[id] = n.Info.Name
		}
	}
	h.mu.Unlock()

	for _, cancel := range crewCancel {
		cancel()
	}
	h.Stop()

	h.helperMu.Lock()
	h.helperGen++
	h.helper = helperState{Phase: "off"}
	h.helperMu.Unlock()

	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			if err := h.call(id, "stop_all_aux", nil, nil, 45*time.Second); err != nil {
				mu.Lock()
				rep.NodeErrors[names[id]] = err.Error()
				mu.Unlock()
				return
			}
			if pauseLending {
				h.mu.Lock()
				var lim Limits
				if n := h.nodes[id]; n != nil {
					lim = n.Info.Limits
				}
				h.mu.Unlock()
				lim.Enabled = false
				if err := h.call(id, "set_limits", map[string]any{"limits": lim}, nil, 15*time.Second); err != nil {
					mu.Lock()
					rep.NodeErrors[names[id]] = "pause lending: " + err.Error()
					mu.Unlock()
				}
			}
			h.refreshNode(id)
			mu.Lock()
			rep.NodesCleared = append(rep.NodesCleared, names[id])
			mu.Unlock()
		}(id)
	}
	wg.Wait()
	if len(rep.NodeErrors) == 0 {
		rep.NodeErrors = nil
	}
	return rep
}

// trackedEnginePIDs inspects <data>/logs/engines.pid and returns PIDs that are still running
// the exact recorded engine binary path.
func trackedEnginePIDs(dataDir string) []int {
	b, err := os.ReadFile(enginesPath(dataDir))
	if err != nil {
		return nil
	}
	var live []int
	for _, line := range strings.Split(string(b), "\n") {
		pidS, path, ok := strings.Cut(strings.TrimSpace(line), " ")
		pid, err := strconv.Atoi(pidS)
		if !ok || err != nil || pid <= 1 || pid == os.Getpid() {
			continue
		}
		if procPath(pid) == path {
			live = append(live, pid)
		}
	}
	return live
}

func panelRequest(method, path string, body any, timeout time.Duration) (*http.Response, error) {
	var r *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	} else {
		r = bytes.NewReader(nil)
	}
	url := "http://127.0.0.1:" + strconv.Itoa(portUI) + path
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Potluck", "1")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return (&http.Client{Timeout: timeout}).Do(req)
}

// statusCommand prints live status of a running local Potluck instance and checks for stray
// engine PIDs without starting Potluck.
func statusCommand(dataDir string) int {
	hold, holdWhy := localHoldActive(time.Now())
	livePIDs := trackedEnginePIDs(dataDir)
	res, err := panelRequest(http.MethodGet, "/api/state", nil, 3*time.Second)
	if err != nil {
		fmt.Printf("Potluck: stopped (port %d not listening)\n", portUI)
		if hold {
			fmt.Printf("Hold:    %s\n", holdWhy)
		}
		if len(livePIDs) > 0 {
			fmt.Printf("Warning: %d stray engine process(es) in %s: %v (run 'potluck yield --data %q' to reap)\n", len(livePIDs), enginesPath(dataDir), livePIDs, dataDir)
			return 1
		}
		fmt.Println("Engines: none running")
		return 0
	}
	defer res.Body.Close()
	var st struct {
		Version string `json:"version"`
		Role    string `json:"role"`
		Main    *struct {
			Cluster struct {
				Phase string `json:"phase"`
				Model *struct {
					Title string `json:"title"`
					File  string `json:"file"`
				} `json:"model"`
			} `json:"cluster"`
			Nodes []struct {
				Online bool   `json:"online"`
				Role   string `json:"role"`
				Info   struct {
					Name string `json:"name"`
				} `json:"info"`
			} `json:"nodes"`
		} `json:"main"`
		Helper *struct {
			Status struct {
				RPC  bool `json:"rpc"`
				Head bool `json:"head"`
			} `json:"status"`
		} `json:"helper"`
	}
	if err := json.NewDecoder(res.Body).Decode(&st); err != nil {
		fmt.Println("Potluck: running (could not parse state:", err, ")")
		return 1
	}
	fmt.Printf("Potluck: running (version %s, role %s, panel http://127.0.0.1:%d)\n", st.Version, st.Role, portUI)
	if st.Main != nil {
		model := "none"
		if st.Main.Cluster.Model != nil {
			model = st.Main.Cluster.Model.Title
			if model == "" {
				model = st.Main.Cluster.Model.File
			}
		}
		fmt.Printf("Cluster: phase=%s model=%s nodes=%d\n", st.Main.Cluster.Phase, model, len(st.Main.Nodes))
	}
	if st.Helper != nil {
		fmt.Printf("Helper:  head=%v rpc=%v\n", st.Helper.Status.Head, st.Helper.Status.RPC)
	}
	if hold {
		fmt.Printf("Hold:    %s\n", holdWhy)
	}
	if len(livePIDs) > 0 {
		fmt.Printf("Engines: %d tracked PID(s): %v\n", len(livePIDs), livePIDs)
	} else {
		fmt.Println("Engines: none tracked")
	}
	return 0
}

// stopCommand cleanly stops the active model (or reaps stray engines if Potluck is not running).
func stopCommand(dataDir string) int {
	res, err := panelRequest(http.MethodPost, "/api/stop", map[string]any{"sync": true}, 90*time.Second)
	if err != nil {
		// Daemon is not running; reap any stale engine processes recorded in engines.pid.
		before := trackedEnginePIDs(dataDir)
		reapStale(dataDir)
		if len(before) > 0 {
			fmt.Printf("Potluck was not running; reaped %d stale engine process(es): %v\n", len(before), before)
		} else {
			fmt.Println("Potluck is not running and no stray engines were found.")
		}
		return 0
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		fmt.Printf("Could not stop model: server answered %s\n", res.Status)
		return 1
	}
	fmt.Println("Potluck model stopped cleanly.")
	return 0
}

// yieldCommand stops all Potluck compute across the cluster (main model, crew, helper engines),
// optionally quits the local Potluck daemon, and verifies no tracked child engines remain.
func yieldCommand(dataDir string, quit, pauseLending bool) int {
	res, err := panelRequest(http.MethodPost, "/api/yield", map[string]any{"quit": quit, "pauseLending": pauseLending}, 90*time.Second)
	if err != nil {
		before := trackedEnginePIDs(dataDir)
		reapStale(dataDir)
		if len(before) > 0 {
			fmt.Printf("Potluck was not running; reaped %d stale engine process(es): %v\n", len(before), before)
		} else {
			fmt.Println("Potluck is not running; compute machines are clear.")
		}
		return 0
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		fmt.Printf("Yield failed: server answered %s\n", res.Status)
		return 1
	}
	var rep YieldReport
	_ = json.NewDecoder(res.Body).Decode(&rep)
	if quit {
		fmt.Printf("Potluck yielded all compute (crew stopped: %d, nodes cleared: %d) and is shutting down.\n", rep.StoppedCrew, len(rep.NodesCleared))
	} else {
		fmt.Printf("Potluck yielded all compute (crew stopped: %d, nodes cleared: %d).\n", rep.StoppedCrew, len(rep.NodesCleared))
	}
	if len(rep.NodeErrors) > 0 {
		for node, e := range rep.NodeErrors {
			fmt.Printf("Warning: %s: %s\n", node, e)
		}
		return 1
	}
	return 0
}
