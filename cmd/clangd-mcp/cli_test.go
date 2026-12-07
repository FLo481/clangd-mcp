package main

import (
	"reflect"
	"testing"

	"clangd-mcp/internal/tools"
)

func TestParseToolCall(t *testing.T) {
	tests := []struct {
		name     string
		cmd      string
		args     []string
		wantTool string
		wantPay  any
		wantErr  bool
	}{
		{
			name:     "status alias",
			cmd:      "status",
			wantTool: "clangd_status",
			wantPay:  nil,
		},
		{
			name:     "clangd_status",
			cmd:      "clangd_status",
			wantTool: "clangd_status",
			wantPay:  nil,
		},
		{
			name:     "find_symbol flags",
			cmd:      "find_symbol",
			args:     []string{"-query", "SAPupPhase::exec", "-limit", "10"},
			wantTool: "find_symbol",
			wantPay:  tools.FindSymbolIn{Query: "SAPupPhase::exec", Limit: 10},
		},
		{
			name:     "find_symbol positional",
			cmd:      "find_symbol",
			args:     []string{"-limit", "5", "ULThread"},
			wantTool: "find_symbol",
			wantPay:  tools.FindSymbolIn{Query: "ULThread", Limit: 5},
		},
		{
			name:    "find_symbol missing query",
			cmd:     "find_symbol",
			wantErr: true,
		},
		{
			name:     "get_callers with depth",
			cmd:      "get_callers",
			args:     []string{"-symbol", "TriggerMonitor::refresh", "-depth", "2"},
			wantTool: "get_callers",
			wantPay:  tools.HierarchyIn{Target: tools.Target{Symbol: "TriggerMonitor::refresh"}, Depth: 2},
		},
		{
			name:     "get_definition by position",
			cmd:      "get_definition",
			args:     []string{"-file", "SAPup/SAPupphexe.c", "-line", "42", "-symbol", "doExec"},
			wantTool: "get_definition",
			wantPay:  tools.Target{File: "SAPup/SAPupphexe.c", Line: 42, Symbol: "doExec"},
		},
		{
			name:     "get_type_definition by position",
			cmd:      "get_type_definition",
			args:     []string{"-file", "src/foo.cpp", "-line", "10", "-symbol", "val"},
			wantTool: "get_type_definition",
			wantPay:  tools.Target{File: "src/foo.cpp", Line: 10, Symbol: "val"},
		},
		{
			name:     "find_references with flags",
			cmd:      "find_references",
			args:     []string{"-symbol", "ul_reallocR", "-include-declaration", "-limit", "50"},
			wantTool: "find_references",
			wantPay:  tools.ReferencesIn{Target: tools.Target{Symbol: "ul_reallocR"}, IncludeDeclaration: true, Limit: 50},
		},
		{
			name:     "list_file_symbols positional",
			cmd:      "list_file_symbols",
			args:     []string{"SAPup/SAPupphexe.c"},
			wantTool: "list_file_symbols",
			wantPay:  tools.FileIn{File: "SAPup/SAPupphexe.c"},
		},
		{
			name:     "switch_header_source positional",
			cmd:      "switch_header_source",
			args:     []string{"src/foo.cpp"},
			wantTool: "switch_header_source",
			wantPay:  tools.FileIn{File: "src/foo.cpp"},
		},
		{
			name:    "switch_header_source missing file",
			cmd:     "switch_header_source",
			wantErr: true,
		},
		{
			name:     "get_diagnostics with flags",
			cmd:      "get_diagnostics",
			args:     []string{"-file", "src/foo.cpp", "-severity", "error", "-refresh"},
			wantTool: "get_diagnostics",
			wantPay:  tools.DiagnosticsIn{File: "src/foo.cpp", Severity: "error", Refresh: true},
		},
		{
			name:     "get_diagnostics positional",
			cmd:      "get_diagnostics",
			args:     []string{"-severity", "warning", "src/foo.cpp"},
			wantTool: "get_diagnostics",
			wantPay:  tools.DiagnosticsIn{File: "src/foo.cpp", Severity: "warning"},
		},
		{
			name:    "get_diagnostics missing file",
			cmd:     "get_diagnostics",
			wantErr: true,
		},
		{
			name:    "flags after positional rejected",
			cmd:     "get_callers",
			args:    []string{"Foo", "-depth", "2"},
			wantErr: true,
		},
		{
			name:    "unknown command",
			cmd:     "bogus",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotTool, gotPay, err := parseToolCall(tt.cmd, tt.args)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got tool=%q payload=%#v", gotTool, gotPay)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotTool != tt.wantTool {
				t.Errorf("tool = %q, want %q", gotTool, tt.wantTool)
			}
			if !reflect.DeepEqual(gotPay, tt.wantPay) {
				t.Errorf("payload = %#v, want %#v", gotPay, tt.wantPay)
			}
		})
	}
}

func TestCanonicalizeWorkspace(t *testing.T) {
	got := canonicalizeWorkspace("/mnt/c/Users/i566688/git/sum", "/mnt/c/Users/I566688/git/sum/SAPup/a.c")
	want := "/mnt/c/Users/I566688/git/sum"
	if got != want {
		t.Errorf("canonicalizeWorkspace = %q, want %q", got, want)
	}

	// Sibling directory must not match.
	other := canonicalizeWorkspace("/mnt/c/Users/i566688/git/sum", "/mnt/c/Users/I566688/git/summary/a.c")
	if other != "/mnt/c/Users/i566688/git/sum" {
		t.Errorf("unexpected rewrite: %q", other)
	}
}

func TestEnvBool(t *testing.T) {
	for _, val := range []string{"1", "true", "TRUE", "yes", "on"} {
		t.Setenv("CLANGD_MCP_TEST_BOOL", val)
		if !envBool("CLANGD_MCP_TEST_BOOL") {
			t.Errorf("envBool(%q) = false, want true", val)
		}
	}
	for _, val := range []string{"", "0", "false", "no", "off"} {
		t.Setenv("CLANGD_MCP_TEST_BOOL", val)
		if envBool("CLANGD_MCP_TEST_BOOL") {
			t.Errorf("envBool(%q) = true, want false", val)
		}
	}
}
