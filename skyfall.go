package main

// Skyfall integration: local-first macOS computer-use agent (https://github.com/PycKamil/skyfall).
//
// Skyfall runs locally on Apple Silicon (macOS 27+) using Apple's Neural Engine via LiteRT-LM
// (Gemma 4 E2B Core AI) and macOS Accessibility APIs. When Skyfall.app is installed on this Mac:
//   1. Potluck auto-registers Skyfall's stdio MCP bridge (`Skyfall --mcp`) as a built-in connector
//      so Web Chat and Tasks can switch it on with one click.
//   2. When Skyfall's private Unix domain socket (`~/Library/Application Support/Skyfall/agents.sock`)
//      is listening (Skyfall running + Settings > Agents enabled), Potluck Tasks also expose fast
//      structured macOS UI tools (`mac_look`, `mac_click`, `mac_type`, `mac_press`, `mac_scroll`,
//      `mac_open`) directly over the socket, working for both text-only and vision models.
//   3. When the standalone `skyfall` CLI is installed, read-only `mac_look` can also inspect the
//      live Accessibility tree via `skyfall ax-dump`.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// SkyfallStatus describes whether Skyfall is installed and ready on this Mac.
type SkyfallStatus struct {
	Supported   bool   `json:"supported"`
	Installed   bool   `json:"installed"`
	AppPath     string `json:"appPath,omitempty"`
	CLIPath     string `json:"cliPath,omitempty"`
	SocketPath  string `json:"socketPath,omitempty"`
	SocketReady bool   `json:"socketReady"`
	ModelReady  bool   `json:"modelReady"`
	Note        string `json:"note,omitempty"`
}

// skyfallAgentCall matches SkyfallSession/AgentLink.swift's 1-line JSON wire format.
type skyfallAgentCall struct {
	Tool      string `json:"tool"`
	Client    string `json:"client"`
	App       string `json:"app,omitempty"`
	ID        string `json:"id,omitempty"`
	Text      string `json:"text,omitempty"`
	Submit    *bool  `json:"submit,omitempty"`
	Keys      string `json:"keys,omitempty"`
	Direction string `json:"direction,omitempty"`
	Amount    int    `json:"amount,omitempty"`
	URL       string `json:"url,omitempty"`
	Find      string `json:"find,omitempty"`
	Session   string `json:"session,omitempty"`
	Folder    string `json:"folder,omitempty"`
}

// skyfallAgentReply matches SkyfallSession/AgentLink.swift's 1-line JSON response.
type skyfallAgentReply struct {
	Text    string `json:"text"`
	IsError bool   `json:"isError"`
	Picture string `json:"picture,omitempty"` // base64 JPEG from Data encoding
}

func skyfallExecutableFrom(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if strings.HasSuffix(p, ".app") {
		p = filepath.Join(p, "Contents", "MacOS", "Skyfall")
	}
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return ""
	}
	return p
}

func skyfallSocketPath() string {
	if env := strings.TrimSpace(os.Getenv("POTLUCK_SKYFALL_SOCK")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, "Library", "Application Support", "Skyfall", "agents.sock")
}

func skyfallModelReady() bool {
	if env := strings.TrimSpace(os.Getenv("SKYFALL_MODEL_PATH")); env != "" {
		if st, err := os.Stat(filepath.Join(env, "gemma-4-E2B-skyfall_coreai_4k.litertlm")); err == nil && st.Size() > 100<<20 {
			return true
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(home, "Library", "Application Support", "Skyfall", "models", "gemma-4-E2B-skyfall_coreai_4k.litertlm"))
	return err == nil && st.Size() > 100<<20
}

func skyfallAppBin(cfgPath string) string {
	if p := skyfallExecutableFrom(cfgPath); p != "" {
		return p
	}
	if p := skyfallExecutableFrom(os.Getenv("POTLUCK_SKYFALL_BIN")); p != "" {
		return p
	}
	if runtime.GOOS != "darwin" {
		return ""
	}
	home, _ := os.UserHomeDir()
	cands := []string{
		"/Applications/Skyfall.app",
		filepath.Join(home, "Applications", "Skyfall.app"),
		"/Volumes/Files/Gemini Work Area/Skyfall/build/Skyfall.app",
	}
	for _, c := range cands {
		if p := skyfallExecutableFrom(c); p != "" {
			return p
		}
	}
	return ""
}

func skyfallCLIBin() string {
	if p := skyfallExecutableFrom(os.Getenv("POTLUCK_SKYFALL_CLI")); p != "" {
		return p
	}
	if p, err := exec.LookPath("skyfall"); err == nil && p != "" {
		return p
	}
	if runtime.GOOS != "darwin" {
		return ""
	}
	home, _ := os.UserHomeDir()
	for _, c := range []string{
		filepath.Join(home, ".local", "bin", "skyfall"),
		"/usr/local/bin/skyfall",
		"/opt/homebrew/bin/skyfall",
		"/Volumes/Files/Gemini Work Area/Skyfall/swift/.build/release/skyfall",
	} {
		if p := skyfallExecutableFrom(c); p != "" {
			return p
		}
	}
	return ""
}

func skyfallSocketListening(sockPath string) bool {
	if sockPath == "" {
		return false
	}
	if _, err := os.Stat(sockPath); err != nil {
		return false
	}
	c, err := net.DialTimeout("unix", sockPath, 150*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// detectSkyfall inspects this computer for Skyfall.app, the standalone skyfall CLI, the
// local ANE model, and the live agents.sock bridge.
func detectSkyfall(cfgPath string) SkyfallStatus {
	st := SkyfallStatus{
		Supported:  runtime.GOOS == "darwin" && runtime.GOARCH == "arm64",
		AppPath:    skyfallAppBin(cfgPath),
		CLIPath:    skyfallCLIBin(),
		SocketPath: skyfallSocketPath(),
		ModelReady: skyfallModelReady(),
	}
	st.Installed = st.AppPath != "" || st.CLIPath != ""
	st.SocketReady = skyfallSocketListening(st.SocketPath)
	switch {
	case !st.Supported && !st.Installed:
		st.Note = "Requires Apple Silicon Mac on macOS 27+"
	case !st.Installed:
		st.Note = "Not installed (github.com/PycKamil/skyfall)"
	case st.SocketReady:
		st.Note = "Connected: Skyfall agents bridge is live"
	case st.AppPath != "":
		st.Note = "Installed: open Skyfall and turn on Settings > Agents to let Potluck control apps"
	default:
		st.Note = "CLI installed (read-only Accessibility tree); install Skyfall.app for live app control"
	}
	return st
}

// skyfallConnector builds Potluck's built-in MCP stdio connector for Skyfall when Skyfall.app
// is installed on this computer.
func skyfallConnector(cfgPath string) (ContConnector, bool) {
	appPath := skyfallAppBin(cfgPath)
	if appPath == "" {
		return ContConnector{}, false
	}
	return ContConnector{
		Name:    "skyfall",
		Kind:    "mcp-stdio",
		Command: appPath,
		Args:    []string{"--mcp"},
		Scope:   "global",
		Source:  "skyfall",
		Notes:   "Local Apple Neural Engine macOS computer-use agent (Accessibility tree + vision grounding)",
	}, true
}

// skyfallCall sends one structured tool request directly to Skyfall's private Unix domain
// socket (`agents.sock`). Closing the socket on context cancellation aborts the running step.
func skyfallCall(ctx context.Context, sockPath string, call skyfallAgentCall) (skyfallAgentReply, error) {
	if sockPath == "" {
		return skyfallAgentReply{}, errors.New("Skyfall socket path is not configured")
	}
	if call.Client == "" {
		call.Client = "Potluck"
	}
	d := net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return skyfallAgentReply{}, errors.New("Skyfall is not running or Settings > Agents is turned off")
	}
	defer conn.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	payload, err := json.Marshal(call)
	if err != nil {
		return skyfallAgentReply{}, err
	}
	payload = append(payload, '\n')
	if _, err := conn.Write(payload); err != nil {
		if ctx.Err() != nil {
			return skyfallAgentReply{}, ctx.Err()
		}
		return skyfallAgentReply{}, fmt.Errorf("sending to Skyfall: %w", err)
	}

	r := bufio.NewReaderSize(conn, 64<<10)
	line, err := r.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		if ctx.Err() != nil {
			return skyfallAgentReply{}, ctx.Err()
		}
		return skyfallAgentReply{}, errors.New("Skyfall closed the connection before answering")
	}
	var rep skyfallAgentReply
	if err := json.Unmarshal(bytes.TrimSpace(line), &rep); err != nil {
		return skyfallAgentReply{}, fmt.Errorf("invalid reply from Skyfall: %w", err)
	}
	return rep, nil
}

// skyfallAXDump runs the standalone `skyfall ax-dump` CLI for read-only Accessibility tree
// inspection when Skyfall.app's live agents socket is not running.
func skyfallAXDump(ctx context.Context, cliPath string) (string, error) {
	if cliPath == "" {
		return "", errors.New("skyfall CLI is not installed")
	}
	c, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(c, cliPath, "ax-dump")
	hideWindow(cmd)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(out.String())
		if msg != "" {
			return "", fmt.Errorf("skyfall ax-dump: %s", trimTo(msg, 400))
		}
		return "", fmt.Errorf("skyfall ax-dump: %w", err)
	}
	return trimTo(strings.TrimSpace(out.String()), 16000), nil
}

// skyfallTool executes one of Potluck's native mac_* computer-use tools via Skyfall.
func skyfallTool(ctx context.Context, data, cfgPath, sessionID, name string, args map[string]any) (string, string, error) {
	st := detectSkyfall(cfgPath)
	str := func(k string) string { v, _ := args[k].(string); return strings.TrimSpace(v) }
	num := func(k string) int { v, _ := args[k].(float64); return int(v) }

	// If Skyfall.app's agents socket is not listening, allow read-only mac_look via the CLI.
	if !st.SocketReady {
		if name == "mac_look" && st.CLIPath != "" {
			txt, err := skyfallAXDump(ctx, st.CLIPath)
			if err != nil {
				return "", "", err
			}
			return txt, "", nil
		}
		return "", "", errors.New("Skyfall is not listening for agents. Open Skyfall and turn on Settings > Agents > Let coding agents use Skyfall.")
	}

	call := skyfallAgentCall{Client: "Potluck", Session: sessionID}
	switch name {
	case "mac_look":
		call.Tool = "look"
		call.App = str("app")
		call.Find = str("find")
	case "mac_click":
		call.Tool = "click"
		call.ID = str("id")
		if call.ID == "" {
			return "", "", errors.New("mac_click requires an element id from mac_look (e.g. e12)")
		}
	case "mac_type":
		call.Tool = "type"
		call.ID = str("id")
		call.Text = str("text")
		if call.ID == "" {
			return "", "", errors.New("mac_type requires an element id from mac_look (e.g. e12)")
		}
		if sub, ok := args["submit"].(bool); ok {
			call.Submit = &sub
		}
	case "mac_press":
		call.Tool = "press"
		call.Keys = str("keys")
		if call.Keys == "" {
			return "", "", errors.New("mac_press requires keys (e.g. return, escape, cmd+t)")
		}
	case "mac_scroll":
		call.Tool = "scroll"
		call.ID = str("id")
		call.Direction = str("direction")
		if call.Direction != "up" && call.Direction != "down" {
			call.Direction = "down"
		}
		call.Amount = num("amount")
		if call.Amount <= 0 {
			call.Amount = 1
		}
	case "mac_open":
		call.Tool = "open"
		call.App = str("app")
		call.URL = str("url")
		if call.App == "" && call.URL == "" {
			return "", "", errors.New("mac_open requires app or url")
		}
	case "mac_screenshot":
		call.Tool = "screenshot"
		call.App = str("app")
	default:
		return "", "", fmt.Errorf("unknown Skyfall tool %s", name)
	}

	rep, err := skyfallCall(ctx, st.SocketPath, call)
	if err != nil {
		return "", "", err
	}
	if rep.IsError {
		return "", "", errors.New(firstNonEmpty(rep.Text, "Skyfall refused or failed that step"))
	}
	var picPath string
	if rep.Picture != "" && data != "" {
		if raw, err := base64.StdEncoding.DecodeString(rep.Picture); err == nil && len(raw) > 0 {
			shotDir := filepath.Join(data, "screen-shots")
			_ = os.MkdirAll(shotDir, 0o700)
			p := filepath.Join(shotDir, "skyfall-"+time.Now().Format("20060102-150405.000")+"-"+randomHex(2)+".jpg")
			if os.WriteFile(p, raw, 0o600) == nil {
				picPath = p
			}
		}
	}
	return rep.Text, picPath, nil
}
