package main

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

// cardMarginMiB is room left free on a graphics card after what the engine says it will
// allocate: the engine also takes small scratch buffers as it runs, and the desktop may
// grow. llama.cpp's own fitting keeps 1024 MiB; this is what a 4 GB card can spare.
// Measured on Monolith (GTX 1050 Ti, Inkling 2 Q6_K, 2026-11-24): a start reported at 3075 MiB
// against 3359 free (284 to spare) crashed under load, so less than ~300 is not enough. A start
// that spilled past the card into system memory ran 7.7x slower reading prompts and 3x slower
// writing than a smaller one that truly fit (16k at batch 256: 15.2 / 4.4 tokens a second), which
// is why a smaller size that fits always beats a larger one that does not.
const cardMarginMiB = 384

// mtpCardMiB is card room kept for the model's own next-word predictor (MTP), which the
// engine's dry run cannot count: its measuring tool does not take --spec-type (llama.cpp
// b12728 common/arg.cpp:4353). The predictor's weights are in the file and so are counted;
// this is its small cache and working memory.
const mtpCardMiB = 256

// opOffloadMinCtx: when the size is chosen automatically, a smaller conversation memory down
// to this size is preferred if it lets the card read prompts (op offload), which read three
// times faster on Monolith (Qwen3.6, 2026-11-28: 125 vs about 44 tokens a second at 29k).
// Each task step reads what the last one added, so reading speed is paid on every step.
const opOffloadMinCtx = 65536

// opOffloadSlackMiB: the engine's dry run reserves more card memory for op offload than a
// start then uses. Qwen3.6-35B-A3B on Monolith (GTX 1050 Ti, 32k, batch 1024, cache in 8 bits,
// MTP): the dry run put it 41 MiB past the card's free memory (after the margins), yet reading a
// 29k-word prompt it peaked at 3655 of 4096 MiB, 441 MiB free (2026-11-28). Counted back for
// op-offload starts only; the margin above still applies in full.
const opOffloadSlackMiB = 400

// versionAtLeast compares dotted versions (1.13.0-dev2 counts as 1.13.0); an empty or
// unreadable one is not at least anything.
func versionAtLeast(v, want string) bool {
	num := func(s string) (out [3]int, ok bool) {
		s, _, _ = strings.Cut(s, "-")
		parts := strings.Split(s, ".")
		for i := 0; i < len(parts) && i < 3; i++ {
			n, err := strconv.Atoi(parts[i])
			if err != nil {
				return out, false
			}
			out[i] = n
		}
		return out, s != ""
	}
	a, ok := num(v)
	b, _ := num(want)
	if !ok {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return true
}

// measurer asks a computer's engine what a start would need (an interface so tests can
// stand in for the engine).
type measurer func(node string, req StartHeadReq) (MeasureRes, error)
type measurerCtx func(ctx context.Context, node string, req StartHeadReq) (MeasureRes, error)

func (h *Host) measureOn(node string, req StartHeadReq) (MeasureRes, error) {
	return h.measureOnCtx(context.Background(), node, req)
}

func (h *Host) measureOnCtx(ctx context.Context, node string, req StartHeadReq) (MeasureRes, error) {
	var res MeasureRes
	err := h.callCtx(ctx, node, "measure_head", req, &res, 4*time.Minute)
	return res, err
}

// fitOutcome is what fitStart settled on.
type fitOutcome struct {
	Ctx       int
	UBatch    int
	VisionCPU bool
	OutputCPU bool
	ExpertCPU []int
	OpOffload bool   // the card reads long prompts with the experts kept in memory
	KVValQ8   bool   // the cache's keys and values in 8 bits, to make room for that
	Measured  bool   // false: the engine could not be asked; the plan's estimate stands
	Short     int64  // MiB missing at the closest size tried, when nothing fits
	HostShort bool   // that miss was in the computer's own memory, not on a card
	Note      string // for the progress list
}

// hostBudget is the key in fitStart's budget for this computer's own memory (not a card):
// what it lends, in MiB. Left out when the plan reads part of the model from the disk on
// purpose, or the memory is the graphics chip's (a Mac).
const hostBudget = "@host"

// unifiedBudget is the key in fitStart's budget for a unified-memory head (Apple Silicon),
// where Metal reports its full wired ceiling as "free" even under OS memory pressure.
const unifiedBudget = "@unified"

// unifiedMarginMiB keeps extra breathing room on Apple Silicon unified memory so WindowServer
// and macOS compositor never starve when Metal allocates compute and KV buffers.
const unifiedMarginMiB = 768

// fitStart checks a one-computer start against the engine's own report and, if it does not
// fit, finds the closest start that does: first a smaller prompt batch (a little slower
// reading, same conversation size), then, when the size was chosen automatically, a smaller
// conversation. The image add-on goes on the card only when there is room left for it.
// When nothing fits, the outcome says by how much (Short) and the start is not loaded: past
// a card's or a computer's memory an engine runs out, and on a Mac that froze the computer.
//
// allExperts lists every layer with experts: when the plan put some experts on the card, the
// card can have them back in memory (slower writing) before the prompt batch shrinks.
//
// budget is, for each helper in the start, the memory (MiB) Potluck may use there: a helper's
// engine reports its whole memory as free, so its share is checked against what it lends.
func fitStart(measure measurer, node string, req StartHeadReq, auto bool, visionMiB int64, allExperts []int, budget map[string]int64) fitOutcome {
	return fitStartCtx(context.Background(), func(_ context.Context, n string, r StartHeadReq) (MeasureRes, error) {
		return measure(n, r)
	}, node, req, auto, visionMiB, allExperts, budget)
}

func fitStartCtx(ctx context.Context, measure measurerCtx, node string, req StartHeadReq, auto bool, visionMiB int64, allExperts []int, budget map[string]int64) fitOutcome {
	sizes := []int{req.Ctx}
	if auto {
		for c := req.Ctx / 2; c >= 8192; c /= 2 {
			sizes = append(sizes, c)
		}
	}
	placements := [][]int{req.ExpertCPU}
	if len(req.ExpertCPU) > 0 && len(allExperts) > len(req.ExpertCPU) {
		placements = append(placements, allExperts)
	}
	keep := fitOutcome{Ctx: req.Ctx, UBatch: req.UBatch, ExpertCPU: req.ExpertCPU}
	var cardExtra, hostExtra int64
	if req.MTP {
		// The predictor's own weights are not in the dry run either: without --spec-type the
		// engine skips its layers (b12728 common/common.cpp:1725, common/fit.cpp:157).
		cardExtra = mtpCardMiB + req.MTPCardMiB
		hostExtra = req.MTPHostMiB
	}
	var plain *fitOutcome // the largest start that fits without op offload, while smaller ones are tried with it
	first := true
	var least int64 // the smallest shortfall seen
	// At each size, the output head goes to the processor only when nothing else fits there:
	// it costs a little speed on every word, which is better than half the conversation memory.
	outs := []bool{false}
	if req.NGL > 0 {
		outs = append(outs, true)
	}
	// Short only in the computer's own memory, the moves that put more there (the output head,
	// every expert) cannot help: seen on Monolith (2026-11-27), 130 MB short in memory, and those
	// tries only made the miss larger.
	hostOnly, leastHost := false, false
sizes:
	for _, c := range sizes {
		if plain != nil && c < opOffloadMinCtx {
			break
		}
		hostOnly = false // decided again at each size, from that size's first try
		for _, outCPU := range outs {
			for _, experts := range placements {
				for _, ub := range []int{0, 256, 128} {
					if ctx.Err() != nil {
						return fitOutcome{Note: "Stopped"}
					}
					if hostOnly && (outCPU || len(experts) > len(req.ExpertCPU)) {
						continue
					}
					r := req
					r.Ctx, r.UBatch, r.ExpertCPU, r.OutputCPU = c, ub, experts, outCPU
					res, err := measure(ctx, node, r)
					if err != nil {
						if ctx.Err() != nil {
							return fitOutcome{Note: "Stopped"}
						}
						if first {
							keep.Note = "Could not measure it first (" + err.Error() + "); going by the estimate"
							return keep
						}
						continue
					}
					first = false
					res.Host.Self += hostExtra
					card, host := shortParts(res, cardExtra, budget)
					short := max(card, host)
					log.Printf("fit on %s: ctx %d, batch %d, output on processor %v, %d expert layers in memory: card short %d MiB, memory %d MiB of %d lent (short %d MiB)",
						node, c, ub, outCPU, len(experts), card, res.Host.Self, budget[hostBudget], host)
					if short > 0 {
						if !outCPU && len(experts) == len(req.ExpertCPU) {
							// Only the planned start says this: a try that moves every expert to
							// memory is short there by its own doing, and must not rule out moving
							// the output head (a review found a start that fits refused that way).
							hostOnly = card == 0
						}
						if least == 0 || short < least {
							least, leastHost = short, card == 0
						}
						continue
					}
					out := fitOutcome{Ctx: c, UBatch: ub, ExpertCPU: experts, OutputCPU: outCPU, Measured: true}
					if len(experts) > 0 && len(req.Workers) == 0 && req.OpOffloadOK {
						// Can the card also read prompts with the experts kept in memory? With
						// small experts that reads several times faster (see placementArgs); with
						// large ones the room it reserves does not fit. A bigger batch first: the
						// copy to the card is paid once per batch.
						// The cache in 8 bits (keys and values) halves it, which can be what makes
						// room: Qwen3.6 at 32k on Monolith ran with it at 3.65 of 4 GB on the card.
						type try struct {
							ub int
							q8 bool
						}
						tries := []try{{1024, false}, {ub, false}, {1024, true}, {ub, true}}
						if req.KVValQ8 {
							tries = tries[2:]
						}
						for _, tr := range tries {
							if ctx.Err() != nil {
								return fitOutcome{Note: "Stopped"}
							}
							oub := tr.ub
							o := r
							o.UBatch, o.OpOffload, o.KVValQ8 = oub, true, tr.q8 || r.KVValQ8
							ores, err := measure(ctx, node, o)
							if err != nil {
								if ctx.Err() != nil {
									return fitOutcome{Note: "Stopped"}
								}
								break
							}
							ores.Host.Self += hostExtra
							oc, oh := shortParts(ores, visionMiB+cardExtra-opOffloadSlackMiB, budget)
							log.Printf("fit on %s: with op offload at batch %d, cache in 8 bits %v: card short %d MiB, memory short %d MiB", node, oub, o.KVValQ8, oc, oh)
							if oc == 0 && oh == 0 {
								out.UBatch, out.OpOffload, out.KVValQ8, res = oub, true, o.KVValQ8, ores
								break
							}
						}
					}
					visionExtra := visionMiB + cardExtra
					if out.OpOffload {
						visionExtra -= opOffloadSlackMiB
					}
					if visionMiB > 0 && cardShortMiB(res, visionExtra, budget) > 0 {
						out.VisionCPU = true
					}
					var bits []string
					if c != req.Ctx {
						bits = append(bits, fmt.Sprintf("conversation memory %dk words instead of %dk", c/1024, req.Ctx/1024))
					}
					if len(experts) > len(req.ExpertCPU) {
						bits = append(bits, "every expert in memory")
					}
					if out.UBatch != 0 && !out.OpOffload {
						bits = append(bits, fmt.Sprintf("reading prompts %d words at a time", out.UBatch))
					}
					if out.OpOffload {
						bits = append(bits, "the card helping read prompts")
					}
					if out.VisionCPU {
						bits = append(bits, "the image add-on on the processor")
					}
					if outCPU {
						bits = append(bits, "the output layer on the processor")
					}
					out.Note = "Fits on the graphics card"
					if len(req.Workers) > 0 {
						out.Note = "Fits on every computer"
					}
					if len(bits) > 0 {
						out.Note += " with " + strings.Join(bits, ", ")
					}
					canTryOp := auto && req.OpOffloadOK && len(experts) > 0 && len(req.Workers) == 0 && c/2 >= opOffloadMinCtx
					if !out.OpOffload && plain == nil && canTryOp {
						plain = &out
						continue sizes
					}
					if !out.OpOffload && plain != nil {
						continue sizes
					}
					return out
				}
			}
		}
	}
	if plain != nil {
		return *plain
	}
	keep.Measured = !first
	keep.Short, keep.HostShort = least, leastHost
	keep.Note = fmt.Sprintf("The engine reports it will not fit at any size tried (%s short)", humanBytes(least<<20))
	return keep
}

// cardShortMiB: how much more memory the start needs than there is (after the margin), with
// extra MiB on this computer's first graphics card; 0 when it fits. This computer's cards are
// checked against what they have free; a helper's devices against what it lends (budget),
// and each of its devices against what it has free when that is a real figure (a card).
func cardShortMiB(res MeasureRes, extra int64, budget map[string]int64) int64 {
	card, host := shortParts(res, extra, budget)
	return max(card, host)
}

// shortParts is cardShortMiB split in two: what the cards and helpers miss, and what this
// computer's own memory misses.
func shortParts(res MeasureRes, extra int64, budget map[string]int64) (card, host int64) {
	var short int64
	var localUnified int64
	first := true
	perNode := map[string]int64{}
	for _, d := range res.Devices {
		if d.Node != "" {
			perNode[d.Node] += d.Self
			if d.Total <= 0 || d.Free >= d.Total {
				continue // its engine reports all its memory as free: only the budget says
			}
		} else {
			localUnified += d.Self
			if d.Total <= 0 {
				continue
			}
		}
		need := d.Self + cardMarginMiB
		if d.Node == "" && first {
			need += extra
			first = false
		}
		if need > d.Free {
			short = max(short, need-d.Free)
		}
	}
	// On Apple Silicon unified memory, Metal reports the full recommended working set as free
	// regardless of what macOS and other apps currently hold. Enforce the real offered budget
	// across both GPU and Host allocations plus unifiedMarginMiB so a 16 GB Mac cannot be driven
	// into a Metal OOM panic.
	if ub := budget[unifiedBudget]; ub > 0 && localUnified > 0 {
		need := localUnified + res.Host.Self + extra + unifiedMarginMiB
		if need > ub {
			host = max(host, need-ub)
		}
	}
	for n, self := range perNode {
		if b := budget[n]; b > 0 && self+cardMarginMiB > b {
			short = max(short, self+cardMarginMiB-b)
		}
	}
	// This computer's own memory: what the engine keeps there (the layers and experts left
	// off the card, the image add-on on the processor) against what it lends. What it lends
	// already leaves a reserve for the system and other apps (offer), so no card margin is
	// added here: with one, Inkling 2 Q6_K on Monolith, which runs well, was refused 46 MB short.
	if b := budget[hostBudget]; b > 0 && res.Host.Self > b {
		host = res.Host.Self - b
	}
	return short, host
}
