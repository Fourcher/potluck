package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodeMap(t *testing.T) {
	root := t.TempDir()
	write := func(rel, s string) {
		p := filepath.Join(root, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.go", "package x\n\ntype Host struct{ n int }\n\nfunc (h *Host) Load() int {\n\treturn h.n\n}\n\nfunc start() {\n\th := &Host{}\n\th.Load()\n}\n")
	write("web/app.js", "function draw(x) {\n  return x;\n}\nconst go = async (y) => {\n  draw(y);\n};\nclass Panel {\n  show() {\n    draw(1);\n  }\n}\n")

	out, err := codeOutline(root, "a.go")
	if err != nil || !strings.Contains(out, "5-7  method Host.Load") || !strings.Contains(out, "type Host") {
		t.Fatalf("outline: %v\n%s", err, out)
	}
	out, _ = codeOutline(root, "web/app.js")
	for _, want := range []string{"func draw", "func go", "class Panel", "method show"} {
		if !strings.Contains(out, want) {
			t.Fatalf("js outline lacks %q:\n%s", want, out)
		}
	}
	out, _ = codeDefinition(root, "Load", 400)
	if !strings.Contains(out, "method Host.Load in a.go (lines 5-7)") || !strings.Contains(out, "return h.n") {
		t.Fatalf("definition:\n%s", out)
	}
	out, _ = codeReferences(root, "Host.Load")
	if !strings.Contains(out, "a.go:11  in start:") || strings.Contains(out, "a.go:5") {
		t.Fatalf("references:\n%s", out)
	}
	out, _ = codeReferences(root, "draw")
	if !strings.Contains(out, "used in 2 places") || !strings.Contains(out, "in Panel.show") && !strings.Contains(out, "in show") {
		t.Fatalf("js references:\n%s", out)
	}
	out, _ = codeMap(root, "", 0)
	if !strings.Contains(out, "a.go: Host, Host.Load, start") || !strings.Contains(out, "web/app.js: draw, go, Panel, show") {
		t.Fatalf("map:\n%s", out)
	}
	out, _ = codeMap(root, "web", 0)
	if strings.Contains(out, "a.go") {
		t.Fatalf("folder map shows other files:\n%s", out)
	}
	if _, err := codeOutline(root, "../etc/passwd"); err == nil {
		t.Fatal("outline outside the project was allowed")
	}
}
