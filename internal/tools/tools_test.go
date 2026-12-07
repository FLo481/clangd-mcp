package tools

import (
	"encoding/json"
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
		{"// doExec() in comment", "doExec", -1},
		{"/* doExec */ doExec();", "doExec", 13},
		{`printf("doExec"); doExec();`, "doExec", 18},
		{`printf("escaped \"doExec\""); doExec();`, "doExec", 30},
		{"char c = 'a'; doExec();", "doExec", 14},
		{"int n = 1'000; doExec();", "doExec", 15},
		{"char c = u8'a'; doExec();", "doExec", 16},
	}
	for _, tt := range tests {
		if got := findIdentifier(tt.line, tt.name); got != tt.want {
			t.Errorf("findIdentifier(%q, %q) = %d, want %d", tt.line, tt.name, got, tt.want)
		}
	}
}

func TestParseMinSeverity(t *testing.T) {
	valid := map[string]lsp.DiagnosticSeverity{
		"":            lsp.SeverityHint,
		"all":         lsp.SeverityHint,
		"hint":        lsp.SeverityHint,
		"info":        lsp.SeverityInformation,
		"information": lsp.SeverityInformation,
		"warning":     lsp.SeverityWarning,
		"warn":        lsp.SeverityWarning,
		"error":       lsp.SeverityError,
		"ERROR":       lsp.SeverityError,
	}
	for in, want := range valid {
		got, err := parseMinSeverity(in)
		if err != nil {
			t.Errorf("parseMinSeverity(%q) unexpected error: %v", in, err)
		}
		if got != want {
			t.Errorf("parseMinSeverity(%q) = %v, want %v", in, got, want)
		}
	}
	if _, err := parseMinSeverity("bogus"); err == nil {
		t.Error("parseMinSeverity(\"bogus\") succeeded, expected error")
	}
}

func TestFormatDiagnostics(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "foo.cpp")
	if err := os.WriteFile(srcPath, []byte("int a = 1;\nint b = missing;\nint unused = 0;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := formatDiagnostics("foo.cpp", srcPath, nil, lsp.SeverityHint); got != "foo.cpp: no diagnostics\n" {
		t.Fatalf("empty diagnostics = %q", got)
	}

	diags := []lsp.Diagnostic{
		{
			Range:    lsp.Range{Start: lsp.Position{Line: 2, Character: 4}},
			Severity: lsp.SeverityWarning,
			Code:     json.RawMessage(`"-Wunused-variable"`),
			Message:  "unused variable 'unused'",
		},
		{
			Range:    lsp.Range{Start: lsp.Position{Line: 1, Character: 8}},
			Severity: lsp.SeverityError,
			Code:     json.RawMessage(`"undeclared_var_use"`),
			Message:  "use of undeclared identifier 'missing'",
		},
	}

	all := formatDiagnostics("foo.cpp", srcPath, diags, lsp.SeverityHint)
	if !strings.Contains(all, "foo.cpp: 1 error(s), 1 warning(s)") {
		t.Fatalf("unexpected summary:\n%s", all)
	}
	errIdx := strings.Index(all, "2:9 error [undeclared_var_use]: use of undeclared identifier 'missing'")
	warnIdx := strings.Index(all, "3:5 warning [-Wunused-variable]: unused variable 'unused'")
	if errIdx < 0 || warnIdx < 0 || errIdx > warnIdx {
		t.Fatalf("expected error sorted before warning:\n%s", all)
	}
	if !strings.Contains(all, "    2: int b = missing;") {
		t.Fatalf("expected source snippet:\n%s", all)
	}

	errOnly := formatDiagnostics("foo.cpp", srcPath, diags, lsp.SeverityError)
	if !strings.Contains(errOnly, "1 error(s), 1 lower-severity hidden") || strings.Contains(errOnly, "unused variable") {
		t.Fatalf("unexpected filtered output:\n%s", errOnly)
	}
}
