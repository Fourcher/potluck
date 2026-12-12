package main

// One switch for thinking. Models are told whether to think in different ways: Qwen-style
// chat templates read enable_thinking, Inkling 2 reads a reasoning effort (none, minimal, low,
// medium, high, xhigh, max), and some think a little whatever they are told. Every Potluck
// client (chat page, iPhone, agent tasks, the helper, other apps) sends one field instead,
//
//	"thinking": "off" | "low" | "medium" | "high"   (or true / false)
//
// and Potluck turns it into what the model reads.
//
// Off means off: the model's lowest effort and a thinking budget of 0, so it answers at once.
// Inkling 2's "none" alone does not stop it (measured on the 2-bit file: up to 1,356 tokens of
// thinking for a haiku); with a budget of 0 it answered all six test prompts with no thinking
// and no loop, at the makers' sampling settings. (This morning's loop at budget 0 came with
// the engine's generic sampling settings; Potluck now fills in the makers', sampling.go.)
// On, the budget is only a backstop against a model that will not stop.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
)

const (
	thinkBackstopOff = 0
	thinkStopMessage = "Stop thinking now and give the answer."
)

// thinkBackstopOn optionally caps thinking tokens globally when > 0. By default (0), thinking
// is uncapped so the model uses its native reasoning depth up to available context.
var thinkBackstopOn atomic.Int64

func setThinkBackstop(tokens int) {
	if tokens < 0 {
		tokens = 0
	}
	thinkBackstopOn.Store(int64(tokens))
}

// thinkLevel reads the request's thinking or reasoning_effort field: "" when absent.
func thinkLevel(v any) string {
	switch t := v.(type) {
	case bool:
		if t {
			return "high"
		}
		return "off"
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "off", "none", "no", "false", "disabled":
			return "off"
		case "minimal", "low", "medium", "high", "xhigh", "max":
			return strings.ToLower(strings.TrimSpace(t))
		case "on", "yes", "true", "enabled":
			return "high"
		}
	case map[string]any:
		// Anthropic object form: {"type": "enabled", "budget_tokens": 4096} or {"type": "disabled"}
		if typ, _ := t["type"].(string); typ != "" {
			return thinkLevel(typ)
		}
	}
	return ""
}

// applyThinking turns Potluck's thinking field, OpenAI's reasoning_effort, or Anthropic's
// thinking object into the model's own controls. Settings the client gave itself win.
func applyThinking(body map[string]any) bool {
	var rawVal any
	var hasThinking, hasEffort bool
	if v, ok := body["thinking"]; ok {
		rawVal, hasThinking = v, true
		delete(body, "thinking")
	} else if v, ok := body["reasoning_effort"]; ok {
		rawVal, hasEffort = v, true
	}
	if !hasThinking && !hasEffort {
		return false
	}
	lvl := thinkLevel(rawVal)
	if lvl == "" {
		return hasThinking
	}
	if m, _ := body["model"].(string); strings.HasPrefix(m, "ext:") {
		if hasThinking {
			// Restore Anthropic object form for external Anthropic-compatible servers.
			if obj, ok := rawVal.(map[string]any); ok {
				body["thinking"] = obj
				return false
			}
		}
		return hasThinking
	}
	var objBudget int
	if obj, ok := rawVal.(map[string]any); ok {
		if b, ok := obj["budget_tokens"].(float64); ok && b > 0 {
			objBudget = int(b)
		}
	}
	kw, _ := body["chat_template_kwargs"].(map[string]any)
	if kw == nil {
		kw = map[string]any{}
	}
	effort := lvl
	if lvl == "off" {
		effort = "none"
	}
	if _, set := kw["enable_thinking"]; !set {
		kw["enable_thinking"] = lvl != "off"
	}
	if _, set := kw["reasoning_effort"]; !set {
		kw["reasoning_effort"] = effort
	}
	if _, set := kw["preserve_thinking"]; !set {
		kw["preserve_thinking"] = true
	}
	body["chat_template_kwargs"] = kw
	if _, set := body["reasoning_budget_tokens"]; !set {
		if lvl == "off" {
			body["reasoning_budget_tokens"] = thinkBackstopOff
			if _, set := body["reasoning_budget_message"]; !set {
				body["reasoning_budget_message"] = thinkStopMessage
			}
		} else if objBudget > 0 {
			body["reasoning_budget_tokens"] = objBudget
			if _, set := body["reasoning_budget_message"]; !set {
				body["reasoning_budget_message"] = thinkStopMessage
			}
		} else if capTok := int(thinkBackstopOn.Load()); capTok > 0 {
			body["reasoning_budget_tokens"] = capTok
			if _, set := body["reasoning_budget_message"]; !set {
				body["reasoning_budget_message"] = thinkStopMessage
			}
		}
	}
	return true
}

// thinkingRequest rewrites a chat request that carries thinking or reasoning_effort.
func thinkingRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || (r.URL.Path != "/v1/chat/completions" && r.URL.Path != "/chat/completions" && r.URL.Path != "/v1/messages") {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<20))
	if err != nil {
		r.Body = io.NopCloser(bytes.NewReader(raw))
		r.ContentLength = int64(len(raw))
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if !bytes.Contains(raw, []byte(`"thinking"`)) && !bytes.Contains(raw, []byte(`"reasoning_effort"`)) {
		return
	}
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil || !applyThinking(body) {
		return
	}
	if b, err := json.Marshal(body); err == nil {
		r.Body = io.NopCloser(bytes.NewReader(b))
		r.ContentLength = int64(len(b))
		r.Header.Del("Content-Length")
	}
}
