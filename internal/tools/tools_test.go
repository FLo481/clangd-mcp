package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"clangd-mcp/internal/lsp"
)

func TestWorkspaceResolve(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "SAPup", "phase.cpp")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ws := Workspace{Root: root}

	tests := []struct {
		name  string
		input string
	}{
		{"relative", "SAPup/phase.cpp"},
		{"relative with dot", "./SAPup/../SAPup/phase.cpp"},
		{"absolute", file},
		{"root in other case", strings.ToUpper(root) + "/SAPup/phase.cpp"},
	}
	if runtime.GOOS != "windows" {
		tests = append(tests, struct {
			name  string
			input string
		}{"backslashes", `SAPup\phase.cpp`})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ws.Resolve(tt.input)
			if err != nil {
				t.Fatal(err)
			}
			if got != file {
				t.Errorf("Resolve(%q) = %q, want %q", tt.input, got, file)
			}
		})
	}

	if _, err := ws.Resolve("SAPup/missing.cpp"); err == nil {
		t.Error("Resolve of a missing file succeeded")
	}
	if got := ws.Display(file); got != filepath.Join("SAPup", "phase.cpp") {
		t.Errorf("Display = %q", got)
	}
}

func TestWindowsPathTranslation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows paths are used as is on Windows")
	}
	for input, want := range map[string]string{
		`C:\Users\i566688\git\sum\a.cpp`: "/mnt/c/Users/i566688/git/sum/a.cpp",
		`d:/data/b.h`:                    "/mnt/d/data/b.h",
		`SAPup\phase.cpp`:                "SAPup/phase.cpp",
		"/build/clangd":                  "/build/clangd",
	} {
		if got := LocalPath(input); got != want {
			t.Errorf("LocalPath(%q) = %q, want %q", input, got, want)
		}
	}

	ws := Workspace{Root: "/mnt/c/Users/I566688/git/sum"}
	if got := ws.canonical("/mnt/c/users/i566688/git/sum/a.cpp"); got != "/mnt/c/Users/I566688/git/sum/a.cpp" {
		t.Errorf("canonical = %q", got)
	}
	if got := ws.canonical("/mnt/c/Users/I566688/git/summary/a.cpp"); got != "/mnt/c/Users/I566688/git/summary/a.cpp" {
		t.Errorf("canonical rewrote a sibling directory: %q", got)
	}
}

func TestMatchSymbols(t *testing.T) {
	sym := func(container, name string) lsp.SymbolInformation {
		return lsp.SymbolInformation{Name: name, ContainerName: container}
	}
	syms := []lsp.SymbolInformation{
		sym("", "exec"),
		sym("SAPupPhase", "exec"),
		sym("ul::SAPupPhase", "exec"),
		sym("SAPupPhase", "execute"),
	}
	names := func(ss []lsp.SymbolInformation) string {
		var parts []string
		for _, s := range ss {
			parts = append(parts, s.QualifiedName())
		}
		return strings.Join(parts, ",")
	}

	tests := []struct {
		query string
		want  string
	}{
		{"exec", "exec"},
		{"::exec", "exec"},
		{"SAPupPhase::exec", "SAPupPhase::exec"},
		{"ul::SAPupPhase::exec", "ul::SAPupPhase::exec"},
		{"execute", "SAPupPhase::execute"},
		{"Phase::exec", ""},
		{"missing", ""},
	}
	for _, tt := range tests {
		if got := names(matchSymbols(syms, tt.query)); got != tt.want {
			t.Errorf("matchSymbols(%q) = %q, want %q", tt.query, got, tt.want)
		}
	}

	scoped := []lsp.SymbolInformation{sym("ul::SAPupPhase", "exec"), sym("other::SAPupPhase", "exec")}
	if got := names(matchSymbols(scoped, "SAPupPhase::exec")); got != "ul::SAPupPhase::exec,other::SAPupPhase::exec" {
		t.Errorf("scope-suffix match = %q", got)
	}
}

func TestFindIdentifier(t *testing.T) {
	tests := []struct {
		line, name string
		want       int
	}{
		{"    rc = doExec(phase);", "doExec", 9},
		{"    rc = redoExec(x) + doExec(y);", "doExec", 23},
		{"doExec();", "doExec", 0},
		{"x = doExecute();", "doExec", -1},
		{"/* \u00e4 */ doExec();", "doExec", 8},
	}
	for _, tt := range tests {
		if got := findIdentifier(tt.line, tt.name); got != tt.want {
			t.Errorf("findIdentifier(%q, %q) = %d, want %d", tt.line, tt.name, got, tt.want)
		}
	}
}
