package main

import (
	"strings"
	"testing"
)

func TestClipOutputKeepsStartAndEnd(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 2000; i++ {
		b.WriteString("line of output that goes on\n")
	}
	b.WriteString("FAIL TestSomething\n")
	out := clipOutput(b.String(), commandLimit(16384))
	if len(out) > commandLimit(16384)+200 {
		t.Fatalf("clipped to %d characters, want about %d", len(out), commandLimit(16384))
	}
	if !strings.HasPrefix(out, "line of output") || !strings.Contains(out, "FAIL TestSomething") || !strings.Contains(out, "lines left out") {
		t.Fatalf("lost the start, the end or the note:\n%s", out[len(out)-300:])
	}
	if short := "ok\n"; clipOutput(short, 4000) != short {
		t.Fatal("a short output must be kept whole")
	}
}
