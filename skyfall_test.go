package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkyfallSocketProtocolAndTools(t *testing.T) {
	// Unix socket paths on macOS have a 104-byte limit, so use /tmp.
	sockDir, err := os.MkdirTemp("/tmp", "sf-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "agents.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var call skyfallAgentCall
				if err := json.Unmarshal(line, &call); err != nil {
					return
				}
				var rep skyfallAgentReply
				switch call.Tool {
				case "look":
					rep.Text = "Notes\n[e1] button \"New Note\"\n[e2] textField \"Search\""
				case "click":
					rep.Text = "Clicked " + call.ID + " in Notes"
				case "type":
					rep.Text = "Typed " + call.Text + " into " + call.ID
				case "press":
					rep.Text = "Pressed " + call.Keys
				case "scroll":
					rep.Text = "Scrolled " + call.Direction
				case "open":
					rep.Text = "Opened " + firstNonEmpty(call.App, call.URL)
				case "screenshot":
					rep.Text = "Screenshot of Notes"
					rep.Picture = base64.StdEncoding.EncodeToString([]byte{0xff, 0xd8, 0xff, 0xd9})
				default:
					rep.IsError = true
					rep.Text = "unknown tool " + call.Tool
				}
				b, _ := json.Marshal(rep)
				_, _ = c.Write(append(b, '\n'))
			}(conn)
		}
	}()

	t.Setenv("POTLUCK_SKYFALL_SOCK", sockPath)
	fakeBin := filepath.Join(t.TempDir(), "Skyfall")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POTLUCK_SKYFALL_BIN", fakeBin)

	st := detectSkyfall("")
	if !st.Installed || !st.SocketReady {
		t.Fatalf("expected Skyfall installed and socket ready, got %#v", st)
	}

	dataDir := t.TempDir()
	ctx := context.Background()

	txt, pic, err := skyfallTool(ctx, dataDir, "", "sess-1", "mac_look", map[string]any{"app": "Notes"})
	if err != nil || pic != "" || !strings.Contains(txt, "[e1] button") {
		t.Fatalf("mac_look failed: txt=%q pic=%q err=%v", txt, pic, err)
	}

	txt, _, err = skyfallTool(ctx, dataDir, "", "sess-1", "mac_click", map[string]any{"id": "e1"})
	if err != nil || !strings.Contains(txt, "Clicked e1") {
		t.Fatalf("mac_click failed: txt=%q err=%v", txt, err)
	}

	txt, _, err = skyfallTool(ctx, dataDir, "", "sess-1", "mac_type", map[string]any{"id": "e2", "text": "hello", "submit": true})
	if err != nil || !strings.Contains(txt, "Typed hello") {
		t.Fatalf("mac_type failed: txt=%q err=%v", txt, err)
	}

	txt, _, err = skyfallTool(ctx, dataDir, "", "sess-1", "mac_press", map[string]any{"keys": "cmd+n"})
	if err != nil || !strings.Contains(txt, "Pressed cmd+n") {
		t.Fatalf("mac_press failed: txt=%q err=%v", txt, err)
	}

	txt, _, err = skyfallTool(ctx, dataDir, "", "sess-1", "mac_open", map[string]any{"app": "Notes"})
	if err != nil || !strings.Contains(txt, "Opened Notes") {
		t.Fatalf("mac_open failed: txt=%q err=%v", txt, err)
	}

	txt, pic, err = skyfallTool(ctx, dataDir, "", "sess-1", "mac_screenshot", map[string]any{"app": "Notes"})
	if err != nil || pic == "" || !strings.Contains(txt, "Screenshot") {
		t.Fatalf("mac_screenshot failed: txt=%q pic=%q err=%v", txt, pic, err)
	}
	if _, err := os.Stat(pic); err != nil {
		t.Fatalf("expected screenshot file on disk: %v", err)
	}
}

func TestSkyfallAutoMCPConnector(t *testing.T) {
	fakeBin := filepath.Join(t.TempDir(), "Skyfall")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POTLUCK_SKYFALL_BIN", fakeBin)

	dataDir := t.TempDir()
	cx := loadContContext(dataDir)
	found := false
	for _, c := range cx.Connectors {
		if c.Name == "skyfall" && c.Kind == "mcp-stdio" && c.Command == fakeBin && len(c.Args) == 1 && c.Args[0] == "--mcp" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected auto-registered skyfall MCP connector in loadContContext, got %#v", cx.Connectors)
	}

	mgr := &mcpManager{clients: map[string]*mcpClient{}, data: dataDir}
	conns := mgr.connectors("")
	if len(conns) != 1 || conns[0].Name != "skyfall" {
		t.Fatalf("expected mcpManager.connectors to include skyfall, got %#v", conns)
	}
}
