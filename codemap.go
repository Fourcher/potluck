package main

// The code map: what is defined where in a project, and who uses it, worked out by Potluck
// itself (no model) so the agent can follow a trail through a large codebase the way a person
// does: from a function to where it is defined, to everything that calls it, to the types it
// uses. A local model reads about 11 tokens a second, so it cannot read a codebase whole; with
// these it reads only the parts that matter, and a bug that spans two distant files is found
// by following the call from one to the other rather than missed between two pieces read
// apart.
//
// Go is read with the Go parser (exact). Other languages are read with patterns for their
// usual definitions (JavaScript and TypeScript, Swift, Python, Rust, Java, Kotlin, C and C++,
// shell): close enough to point the way.

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type codeSym struct {
	File string // project-relative, with forward slashes
	Name string // Load, or Host.Load for a method
	Kind string // func, method, type, var, const, class, ...
	Line int
	End  int
	Sig  string // the first line of the definition
}

type codeIndex struct {
	files map[string]codeFile
}

type codeFile struct {
	mod  time.Time
	size int64
	syms []codeSym
}

var codeIdx = struct {
	mu    sync.Mutex
	roots map[string]*codeIndex
}{roots: map[string]*codeIndex{}}

// codeExts are the files the map reads.
var codeExts = map[string]bool{".go": true, ".js": true, ".mjs": true, ".cjs": true, ".ts": true, ".tsx": true, ".jsx": true,
	".swift": true, ".py": true, ".rs": true, ".java": true, ".kt": true, ".c": true, ".h": true, ".cc": true, ".cpp": true,
	".hpp": true, ".m": true, ".mm": true, ".sh": true, ".rb": true, ".php": true, ".cs": true}

// projectSymbols reads (or updates) the map of a project: files unchanged since last time are
// not read again.
func projectSymbols(root string) []codeSym {
	files, _ := walkProject(root, "", "", 20000)
	codeIdx.mu.Lock()
	idx := codeIdx.roots[root]
	if idx == nil {
		idx = &codeIndex{files: map[string]codeFile{}}
		codeIdx.roots[root] = idx
	}
	codeIdx.mu.Unlock()
	seen := map[string]bool{}
	var out []codeSym
	for _, rel := range files {
		if !codeExts[strings.ToLower(filepath.Ext(rel))] {
			continue
		}
		p, err := inRoot(root, rel)
		if err != nil {
			continue
		}
		st, err := os.Stat(p)
		if err != nil || st.Size() > 4<<20 {
			continue
		}
		seen[rel] = true
		codeIdx.mu.Lock()
		cf, ok := idx.files[rel]
		codeIdx.mu.Unlock()
		if !ok || !cf.mod.Equal(st.ModTime()) || cf.size != st.Size() {
			cf = codeFile{mod: st.ModTime(), size: st.Size(), syms: fileSymbols(p, rel)}
			codeIdx.mu.Lock()
			idx.files[rel] = cf
			codeIdx.mu.Unlock()
		}
		out = append(out, cf.syms...)
	}
	codeIdx.mu.Lock()
	for rel := range idx.files {
		if !seen[rel] {
			delete(idx.files, rel)
		}
	}
	codeIdx.mu.Unlock()
	return out
}

func fileSymbols(path, rel string) []codeSym {
	b, err := os.ReadFile(path)
	if err != nil || !isText(b) {
		return nil
	}
	if strings.HasSuffix(rel, ".go") {
		if syms, ok := goSymbols(b, rel); ok {
			return syms
		}
	}
	return patternSymbols(string(b), rel)
}

func goSymbols(src []byte, rel string) ([]codeSym, bool) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil && f == nil {
		return nil, false
	}
	lines := strings.Split(string(src), "\n")
	first := func(n int) string {
		if n >= 1 && n <= len(lines) {
			return strings.TrimSpace(lines[n-1])
		}
		return ""
	}
	var out []codeSym
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			name, kind := d.Name.Name, "func"
			if d.Recv != nil && len(d.Recv.List) > 0 {
				if t := recvType(d.Recv.List[0].Type); t != "" {
					name, kind = t+"."+name, "method"
				}
			}
			l := fset.Position(d.Pos()).Line
			out = append(out, codeSym{File: rel, Name: name, Kind: kind, Line: l, End: fset.Position(d.End()).Line, Sig: first(l)})
		case *ast.GenDecl:
			kind := strings.ToLower(d.Tok.String())
			for _, sp := range d.Specs {
				var names []string
				switch sp := sp.(type) {
				case *ast.TypeSpec:
					names = []string{sp.Name.Name}
				case *ast.ValueSpec:
					for _, n := range sp.Names {
						names = append(names, n.Name)
					}
				}
				l, e := fset.Position(sp.Pos()).Line, fset.Position(sp.End()).Line
				if len(d.Specs) == 1 {
					l, e = fset.Position(d.Pos()).Line, fset.Position(d.End()).Line
				}
				for _, n := range names {
					if n == "_" {
						continue
					}
					out = append(out, codeSym{File: rel, Name: n, Kind: kind, Line: l, End: e, Sig: first(l)})
				}
			}
		}
	}
	return out, true
}

func recvType(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.StarExpr:
		return recvType(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return recvType(t.X)
	case *ast.IndexListExpr:
		return recvType(t.X)
	}
	return ""
}

// symPatterns find the usual definitions in languages other than Go.
var symPatterns = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"func", regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?function\s*\*?\s*([A-Za-z_$][\w$]*)\s*\(`)},
	{"func", regexp.MustCompile(`^\s*(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*=\s*(?:async\s+)?(?:function\b|\([^)]*\)\s*=>|[A-Za-z_$][\w$]*\s*=>)`)},
	{"class", regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:abstract\s+)?(?:public\s+|private\s+|internal\s+|open\s+|final\s+|data\s+|sealed\s+)*(?:class|struct|enum|protocol|interface|trait|extension|object|actor)\s+([A-Za-z_][\w]*)`)},
	{"func", regexp.MustCompile(`^\s*(?:@\w+\s+)*(?:public\s+|private\s+|fileprivate\s+|internal\s+|open\s+|override\s+|static\s+|class\s+|final\s+|mutating\s+|async\s+|pub(?:\([^)]*\))?\s+|suspend\s+)*(?:func|fn|fun|def)\s+([A-Za-z_][\w]*)`)},
	{"func", regexp.MustCompile(`^([A-Za-z_][\w]*)\s*\(\)\s*\{`)}, // shell
	{"method", regexp.MustCompile(`^\s{2,}(?:async\s+|static\s+|get\s+|set\s+)*([A-Za-z_$][\w$]*)\s*\([^)]*\)\s*\{\s*$`)},
}

var notMethod = map[string]bool{"if": true, "for": true, "while": true, "switch": true, "catch": true, "function": true, "return": true, "else": true}

func patternSymbols(src, rel string) []codeSym {
	lines := strings.Split(src, "\n")
	var out []codeSym
	for i, line := range lines {
		if len(line) > 400 {
			continue
		}
		for _, p := range symPatterns {
			m := p.re.FindStringSubmatch(line)
			if m == nil || notMethod[m[1]] {
				continue
			}
			out = append(out, codeSym{File: rel, Name: m[1], Kind: p.kind, Line: i + 1, Sig: strings.TrimSpace(line)})
			break
		}
	}
	py := strings.HasSuffix(rel, ".py") || strings.HasSuffix(rel, ".rb")
	for k := range out {
		out[k].End = symEnd(lines, out, k, py)
	}
	return out
}

// symEnd finds where a definition ends: where its braces close, or for Python (and a
// definition with no brace) the line before the next one at the same or a shallower indent.
func symEnd(lines []string, syms []codeSym, k int, byIndent bool) int {
	start := syms[k].Line - 1
	if !byIndent {
		depth, opened := 0, false
		for i := start; i < len(lines) && i < start+3000; i++ {
			depth += braceDelta(lines[i])
			if strings.ContainsAny(stripStrings(lines[i]), "{") {
				opened = true
			}
			if opened && depth <= 0 {
				return i + 1
			}
			if !opened && i > start+2 {
				break
			}
			if !opened && i == start && !strings.HasSuffix(strings.TrimSpace(lines[i]), "(") && !strings.HasSuffix(strings.TrimSpace(lines[i]), ",") {
				return i + 1 // a one-line definition: const f = x => x + 1;
			}
		}
	}
	end := len(lines)
	ind := indentOf(lines[start])
	for j := k + 1; j < len(syms); j++ {
		if indentOf(lines[syms[j].Line-1]) <= ind {
			end = syms[j].Line - 1
			break
		}
	}
	for end > start+1 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return end
}

var quoted = regexp.MustCompile("\"(?:[^\"\\\\]|\\\\.)*\"|'(?:[^'\\\\]|\\\\.)*'|`[^`]*`|//.*$")

func stripStrings(s string) string { return quoted.ReplaceAllString(s, "") }

func braceDelta(s string) int {
	s = stripStrings(s)
	return strings.Count(s, "{") - strings.Count(s, "}")
}

func indentOf(s string) int { return len(s) - len(strings.TrimLeft(s, " \t")) }

// ---------- what the agent's tools return ----------

// codeOutline lists what a file defines, with line ranges.
func codeOutline(root, rel string) (string, error) {
	p, err := inRoot(root, rel)
	if err != nil {
		return "", err
	}
	rel = filepath.ToSlash(relTo(root, p))
	syms := fileSymbols(p, rel)
	if len(syms) == 0 {
		return "Nothing found that this file defines (or it is not a code file Potluck reads). Use read_file.", nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s defines:\n", rel)
	for _, s := range syms {
		fmt.Fprintf(&sb, "  %d-%d  %s %s   %s\n", s.Line, s.End, s.Kind, s.Name, trimTo(s.Sig, 160))
	}
	return sb.String(), nil
}

func relTo(root, p string) string {
	if r, err := filepath.EvalSymlinks(filepath.Clean(root)); err == nil {
		root = r
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return p
	}
	return rel
}

// matchSym: "Load" matches Load and any method named Load; "Host.Load" matches that method.
func matchSym(s codeSym, name string) bool {
	if s.Name == name {
		return true
	}
	if !strings.Contains(name, ".") {
		if i := strings.LastIndexByte(s.Name, '.'); i >= 0 && s.Name[i+1:] == name {
			return true
		}
	}
	return false
}

// codeDefinition shows where something is defined, with its code.
// codeDefinition shows where name is defined and its code, at most max lines in all (the
// model's read limit: four long matches at 150 lines each overfilled a small model's memory).
func codeDefinition(root, name string, max int) (string, error) {
	name = strings.TrimSpace(strings.TrimSuffix(name, "()"))
	if name == "" {
		return "", fmt.Errorf("which name? (a function, method, type or variable)")
	}
	var hits []codeSym
	for _, s := range projectSymbols(root) {
		if matchSym(s, name) {
			hits = append(hits, s)
		}
	}
	if len(hits) == 0 {
		return fmt.Sprintf("No definition of %s found. Try search_files for it, or find_references.", name), nil
	}
	var sb strings.Builder
	if len(hits) > 20 {
		fmt.Fprintf(&sb, "%d definitions match %s; showing 20. Name it more exactly (Type.method) to narrow:\n", len(hits), name)
		for _, h := range hits {
			fmt.Fprintf(&sb, "  %s:%d  %s %s\n", h.File, h.Line, h.Kind, h.Name)
		}
		hits = hits[:20]
	}
	limited := max > 0
	left := max
	for _, h := range hits {
		if limited && left < 20 {
			fmt.Fprintf(&sb, "\n%s %s in %s (lines %d-%d): not shown, to fit the model's memory; read it with read_file.\n", h.Kind, h.Name, h.File, h.Line, h.End)
			continue
		}
		n := h.End - h.Line + 1
		if limited && n > left {
			n = left
		}
		if limited {
			left -= n
		}
		code, err := projectFS(FSReq{Op: "read", Root: root, Path: h.File, Start: h.Line, Max: n})
		if err != nil {
			continue
		}
		fmt.Fprintf(&sb, "\n%s %s in %s (lines %d-%d):\n%s", h.Kind, h.Name, h.File, h.Line, h.End, code)
	}
	return sb.String(), nil
}

// codeReferences lists the places a name is used (as a whole word), each with the function
// it is in, so the agent can see who calls something without reading every file.
func codeReferences(root, name string) (string, error) {
	name = strings.TrimSpace(strings.TrimSuffix(name, "()"))
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		name = name[i+1:] // a method is used by its own name: h.Load(...)
	}
	if name == "" || !regexp.MustCompile(`^[\w$]+$`).MatchString(name) {
		return "", fmt.Errorf("give one name (a function, method, type or variable)")
	}
	re := regexp.MustCompile(`(^|[^\w$])` + regexp.QuoteMeta(name) + `($|[^\w$])`)
	syms := projectSymbols(root)
	byFile := map[string][]codeSym{}
	for _, s := range syms {
		byFile[s.File] = append(byFile[s.File], s)
	}
	files, _ := walkProject(root, "", "", 20000)
	type hit struct {
		at, in, text string
	}
	var hits []hit
	total := 0
	scanBuf := make([]byte, 64<<10)
	for _, rel := range files {
		if !codeExts[strings.ToLower(filepath.Ext(rel))] {
			continue
		}
		p, err := inRoot(root, rel)
		if err != nil {
			continue
		}
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(scanBuf, 1<<20)
		for n := 1; sc.Scan(); n++ {
			line := sc.Text()
			if !re.MatchString(line) {
				continue
			}
			in := ""
			for _, s := range byFile[rel] {
				if s.Line <= n && n <= s.End && (s.Kind == "func" || s.Kind == "method" || in == "") {
					in = s.Name
				}
			}
			isDef := false
			for _, s := range byFile[rel] {
				if s.Line == n && matchSym(s, name) {
					isDef = true
				}
			}
			if isDef {
				continue
			}
			total++
			if len(hits) < 1000 {
				hits = append(hits, hit{fmt.Sprintf("%s:%d", rel, n), in, trimTo(strings.TrimSpace(line), 200)})
			}
		}
		f.Close()
	}
	if total == 0 {
		return fmt.Sprintf("%s is not used anywhere else in the project's code.", name), nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s is used in %d places", name, total)
	if total > len(hits) {
		fmt.Fprintf(&sb, " (first %d shown)", len(hits))
	}
	sb.WriteString(":\n")
	for _, h := range hits {
		if h.in != "" {
			fmt.Fprintf(&sb, "  %s  in %s:  %s\n", h.at, h.in, h.text)
		} else {
			fmt.Fprintf(&sb, "  %s:  %s\n", h.at, h.text)
		}
	}
	return sb.String(), nil
}

// codeMap is an overview of the project: each code file and the names it defines.
// When max <= 0, the full map is returned without arbitrary truncation; when max > 0, it
// fits within max characters.
func codeMap(root, sub string, max int) (string, error) {
	syms := projectSymbols(root)
	byFile := map[string][]codeSym{}
	// "." , "./src", "src/" and the folder's full path all mean what they say.
	if sub != "" {
		if filepath.IsAbs(sub) {
			if p, err := inRoot(root, sub); err == nil {
				sub = relTo(root, p)
			}
		}
		sub = strings.Trim(filepath.ToSlash(filepath.Clean(sub)), "/")
		if sub == "." {
			sub = ""
		}
	}
	for _, s := range syms {
		if isTestFile(s.File) {
			continue // tests are found with find_references; the map is for finding one's way
		}
		if sub == "" || strings.HasPrefix(s.File, strings.TrimSuffix(filepath.ToSlash(sub), "/")+"/") || s.File == sub {
			byFile[s.File] = append(byFile[s.File], s)
		}
	}
	if len(byFile) == 0 {
		return "No code files found here.", nil
	}
	names := make([]string, 0, len(byFile))
	for f := range byFile {
		names = append(names, f)
	}
	sort.Strings(names)
	var sb strings.Builder
	cut := 0
	for i, f := range names {
		var parts []string
		for _, s := range byFile[f] {
			if s.Kind == "var" || s.Kind == "const" {
				continue
			}
			parts = append(parts, s.Name)
		}
		line := f + ": " + strings.Join(parts, ", ")
		if max > 0 && len(line) > 240 {
			line = line[:237] + "…"
		}
		if max > 0 && sb.Len()+len(line) > max {
			cut = len(names) - i
			rest := strings.Join(names[i:], ", ")
			if len(rest) > 4000 {
				rest = rest[:3997] + "…"
			}
			fmt.Fprintf(&sb, "Also (outline_file or the map of one folder shows what they define): %s\n", rest)
			cut = 0
			break
		}
		sb.WriteString(line + "\n")
	}
	if cut > 0 {
		fmt.Fprintf(&sb, "(%d more files not shown: ask for the map of one folder)\n", cut)
	}
	return sb.String(), nil
}

func isTestFile(rel string) bool {
	b := filepath.Base(rel)
	return strings.HasSuffix(b, "_test.go") || strings.Contains(b, ".test.") || strings.Contains(b, ".spec.") ||
		strings.HasPrefix(b, "test_") || strings.HasSuffix(b, "Tests.swift")
}
