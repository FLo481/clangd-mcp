package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestIntegration runs the server against a real compilation database.
//
//	CLANGD_MCP_TEST_CDB          directory with compile_commands.json (test is skipped if unset)
//	CLANGD_MCP_TEST_WORKSPACE    source root
//	CLANGD_MCP_TEST_SYMBOLS      comma-separated functions to query
//	CLANGD_MCP_TEST_CLASS        class for get_type_hierarchy
//	CLANGD_MCP_TEST_POSITION     file:line:symbol for a position-based get_definition
//	CLANGD_MCP_TEST_FILE         file for list_file_symbols
//	CLANGD_MCP_TEST_CLANGD_ARGS  space-separated extra clangd arguments
func TestIntegration(t *testing.T) {
	cdb := os.Getenv("CLANGD_MCP_TEST_CDB")
	if cdb == "" {
		t.Skip("CLANGD_MCP_TEST_CDB not set")
	}

	bin := filepath.Join(t.TempDir(), "clangd-mcp")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	args := []string{"-compile-commands-dir", cdb}
	if ws := os.Getenv("CLANGD_MCP_TEST_WORKSPACE"); ws != "" {
		args = append(args, "-workspace", ws)
	}
	for _, a := range strings.Fields(os.Getenv("CLANGD_MCP_TEST_CLANGD_ARGS")) {
		args = append(args, "-clangd-arg="+a)
	}
	cmd := exec.Command(bin, args...)
	cmd.Stderr = os.Stderr

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "integration-test", Version: version}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	call := func(name string, arguments map[string]any) string {
		t.Helper()
		start := time.Now()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var text strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		t.Logf("%s %v (%v):\n%s", name, arguments, time.Since(start).Round(time.Millisecond), text.String())
		if res.IsError {
			t.Errorf("%s returned an error", name)
		}
		return text.String()
	}

	deadline := time.Now().Add(20 * time.Minute)
	for !strings.Contains(call("clangd_status", nil), "background index: complete") {
		if time.Now().After(deadline) {
			t.Fatal("background index not complete after 20 minutes")
		}
		time.Sleep(15 * time.Second)
	}

	for _, symbol := range strings.FieldsFunc(os.Getenv("CLANGD_MCP_TEST_SYMBOLS"), func(r rune) bool { return r == ',' }) {
		target := map[string]any{"symbol": symbol}
		call("find_symbol", map[string]any{"query": symbol, "limit": 10})
		call("get_definition", target)
		call("get_hover", target)
		call("find_references", map[string]any{"symbol": symbol, "limit": 20})
		call("get_callers", map[string]any{"symbol": symbol, "depth": 2})
		call("get_callees", target)
		call("find_implementations", target)
	}
	if class := os.Getenv("CLANGD_MCP_TEST_CLASS"); class != "" {
		call("get_type_hierarchy", map[string]any{"symbol": class, "depth": 2})
	}
	if pos := os.Getenv("CLANGD_MCP_TEST_POSITION"); pos != "" {
		rest, symbol, _ := cutLast(pos, ":")
		file, lineText, _ := cutLast(rest, ":")
		line, err := strconv.Atoi(lineText)
		if err != nil {
			t.Fatalf("CLANGD_MCP_TEST_POSITION %q: %v", pos, err)
		}
		call("get_definition", map[string]any{"file": file, "line": line, "symbol": symbol})
	}
	if file := os.Getenv("CLANGD_MCP_TEST_FILE"); file != "" {
		call("list_file_symbols", map[string]any{"file": file})
	}
}

func cutLast(s, sep string) (before, after string, found bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}
