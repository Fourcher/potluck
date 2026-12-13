package main

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strconv"
	"time"
)

// Measuring a start before making it. Potluck's plan estimates what each device needs; the
// estimates missed the context cache and working memory of layers on a graphics card, which
// grow with the conversation's size and the prompt batch (measured on a 4 GB card, Inkling 2
// at 32k: 5.6 GB needed, of which 3.4 GB working memory, against 3.3 GB free). The engine's
// own dry run (llama-fit-params with the exact start arguments, nothing loaded, about a
// second) reports what it would really allocate on each device, so the plan is checked
// against that before the model loads.
//
// The engine's own fitting is not used to choose a layout: it does not know that a looped
// model (Inkling 2) runs some layers more than once, and names layers the file does not have.

// DevMem is one device in the engine's memory report, in MiB.
type DevMem struct {
	Name    string `json:"name"`
	Total   int64  `json:"total,omitempty"`
	Free    int64  `json:"free,omitempty"`
	Self    int64  `json:"self"`
	Model   int64  `json:"model"`
	Context int64  `json:"context"`
	Compute int64  `json:"compute"`
	// Node: for a device on a helper (the engine's "RPC0 (127.0.0.1:port)"), which computer.
	Node string `json:"node,omitempty"`
}

// MeasureRes is the engine's report for one set of start arguments.
type MeasureRes struct {
	Devices []DevMem `json:"devices"` // graphics devices, in the engine's order
	Host    DevMem   `json:"host"`    // ordinary memory
}

var (
	ansi    = regexp.MustCompile("\x1b\\[[0-9;]*m")
	lineSep = regexp.MustCompile(`\r?\n`)
	// |   - CUDA0 (GTX 1050 Ti) |  4095 = 3198 + ( 5634 =  1008 +    1267 +    3358) +   -4737 |
	memDevLine = regexp.MustCompile(`memory_breakdown_print: \|\s+- (.+?)\s+\|\s+(\d+) = (\d+) \+ \(\s*(\d+) =\s+(\d+) \+\s+(\d+) \+\s+(\d+)\)`)
	// |   - Host                |                 21559 = 21381 +       0 +     177                |
	memHostLine = regexp.MustCompile(`memory_breakdown_print: \|\s+- Host\s+\|\s+(\d+) =\s+(\d+) \+\s+(\d+) \+\s+(\d+)`)
)

// parseMemReport reads the first memory report in the engine's log (the one for the
// arguments as given; with fitting off there is only one).
func parseMemReport(log string) (MeasureRes, bool) {
	var r MeasureRes
	n := func(s string) int64 { v, _ := strconv.ParseInt(s, 10, 64); return v }
	seenHost := false
	for _, line := range lineSep.Split(ansi.ReplaceAllString(log, ""), -1) {
		if m := memHostLine.FindStringSubmatch(line); m != nil {
			r.Host = DevMem{Name: "Host", Self: n(m[1]), Model: n(m[2]), Context: n(m[3]), Compute: n(m[4])}
			seenHost = true
			break // the report ends with the host line
		}
		if m := memDevLine.FindStringSubmatch(line); m != nil {
			r.Devices = append(r.Devices, DevMem{Name: m[1], Total: n(m[2]), Free: n(m[3]), Self: n(m[4]),
				Model: n(m[5]), Context: n(m[6]), Compute: n(m[7])})
		}
	}
	return r, seenHost
}

// measureHead runs the engine's dry run for a start on this computer alone.
func (a *Agent) measureHead(in StartHeadReq) (any, error) {
	return a.measureHeadCtx(context.Background(), in)
}

func (a *Agent) measureHeadCtx(parent context.Context, in StartHeadReq) (any, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if in.Stream || in.Magnitude {
		return nil, errors.New("a model read from disk as it runs cannot be measured")
	}
	a.mu.Lock()
	rt, gpuDev := a.rtDir, a.gpuDev
	a.mu.Unlock()
	if rt == "" {
		return nil, errors.New("the AI engine is not installed yet")
	}
	bin := findBin(rt, "llama-fit-params")
	if bin == "" {
		return nil, errors.New("this AI engine has no measuring tool")
	}
	model := a.modelPath(in.File)
	if _, err := os.Stat(model); err != nil {
		return nil, errors.New("the model file is not on this computer")
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	// With helpers, the dry run asks their engines (already started) through the same
	// tunnels the real start uses; nothing is loaded on them.
	rpcList, listeners, err := a.rpcTunnels(in.Workers)
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, l := range listeners {
			l.Close()
		}
	}()
	in.MTP = false // the measuring tool does not take --spec-type; fitStart keeps room for it (mtpCardMiB)
	args := a.headArgs(in, model, rt, gpuDev, rpcList, threadsFor(a.Info(), in.AllThreads))
	// Link to both caller cancellation and a.Stop() via a.jobCtx("measure") so cancelling or
	// stopping kills llama-fit-params immediately instead of hanging up to 3 minutes.
	jobCtx := a.jobCtx("measure")
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()
	go func() {
		select {
		case <-jobCtx.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	cmd := a.engineCmdContext(ctx, bin, args...)
	cmd.Stdout = nil
	out := &capBuf{max: 4 << 20}
	cmd.Stderr = out
	_ = cmd.Run() // the tool can end with an error after reporting (it cannot fit what was asked)
	if parent.Err() != nil || jobCtx.Err() != nil {
		return nil, errors.New("stopped")
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, errors.New("the engine's dry run timed out")
	}
	res, ok := parseMemReport(out.String())
	if !ok {
		return nil, errors.New("the engine's dry run gave no memory report: " + lastLogLine(out.String()))
	}
	res.nameHelpers(rpcList, in.Workers)
	return res, nil
}

// capBuf keeps the first max bytes written to it.
type capBuf struct {
	b   []byte
	max int
}

func (c *capBuf) Write(p []byte) (int, error) {
	if room := c.max - len(c.b); room > 0 {
		c.b = append(c.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (c *capBuf) String() string { return string(c.b) }

var rpcDevName = regexp.MustCompile(`^RPC\d+\S*\s+\(([^)]+)\)`)

// nameHelpers marks each helper device with the computer behind its tunnel.
func (r *MeasureRes) nameHelpers(rpcList, workers []string) {
	for i := range r.Devices {
		m := rpcDevName.FindStringSubmatch(r.Devices[i].Name)
		if m == nil {
			continue
		}
		for k, addr := range rpcList {
			if addr == m[1] && k < len(workers) {
				r.Devices[i].Node = workers[k]
			}
		}
	}
}
