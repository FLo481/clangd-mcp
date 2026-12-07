package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func newFakeLSPClient(t *testing.T, handler func(msg *message, send func(*message))) *Client {
	t.Helper()
	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()

	c := &Client{
		docs:             make(map[string]*openDoc),
		nextVersion:      make(map[string]int),
		headerConfigured: make(map[string]bool),
		diags:            make(map[string]*diagState),
	}
	c.conn = newConn(clientR, clientW, c.handleNotification)
	go c.conn.run()

	var writeMu sync.Mutex
	send := func(m *message) {
		body, err := json.Marshal(m)
		if err != nil {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, _ = fmt.Fprintf(serverW, "Content-Length: %d\r\n\r\n", len(body))
		_, _ = serverW.Write(body)
	}

	go func() {
		br := bufio.NewReader(serverR)
		for {
			msg, err := readMessage(br)
			if err != nil {
				return
			}
			handler(msg, send)
		}
	}()

	t.Cleanup(func() {
		_ = clientW.Close()
		_ = serverW.Close()
		_ = clientR.Close()
		_ = serverR.Close()
	})
	return c
}

func TestClientDiagnosticsAndRefresh(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "foo.cpp")
	if err := os.WriteFile(path, []byte("int x = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := newFakeLSPClient(t, func(msg *message, send func(*message)) {
		switch msg.Method {
		case "textDocument/didClose":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			// Mirror real clangd: emit unversioned empty diagnostics on close.
			raw, _ := json.Marshal(PublishDiagnosticsParams{URI: p.TextDocument.URI, Diagnostics: []Diagnostic{}})
			send(&message{JSONRPC: "2.0", Method: "textDocument/publishDiagnostics", Params: raw})

		case "textDocument/didOpen":
			var p struct {
				TextDocument struct {
					URI     string `json:"uri"`
					Version int    `json:"version"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			ver := p.TextDocument.Version
			raw, _ := json.Marshal(PublishDiagnosticsParams{
				URI:     p.TextDocument.URI,
				Version: &ver,
				Diagnostics: []Diagnostic{{
					Range:    Range{Start: Position{Line: 0, Character: 4}},
					Severity: SeverityError,
					Message:  fmt.Sprintf("v%d error", ver),
				}},
			})
			send(&message{JSONRPC: "2.0", Method: "textDocument/publishDiagnostics", Params: raw})
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Initial query opens the file and waits for v1 diagnostics.
	diags, err := c.Diagnostics(ctx, path, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 1 || diags[0].Message != "v1 error" {
		t.Fatalf("initial diagnostics = %+v, want v1 error", diags)
	}

	// Second query without changes returns cached diagnostics immediately.
	diags, err = c.Diagnostics(ctx, path, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 1 || diags[0].Message != "v1 error" {
		t.Fatalf("cached diagnostics = %+v, want v1 error", diags)
	}

	// Refresh sends didClose+didOpen, ignores the unversioned close diagnostics, and returns v2.
	diags, err = c.Diagnostics(ctx, path, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 1 || diags[0].Message != "v2 error" {
		t.Fatalf("refreshed diagnostics = %+v, want v2 error", diags)
	}
}

func TestClientTypeDefinitionAndSwitchSourceHeader(t *testing.T) {
	dir := t.TempDir()
	cppPath := filepath.Join(dir, "foo.cpp")
	hPath := filepath.Join(dir, "foo.h")
	if err := os.WriteFile(cppPath, []byte("Foo f;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hPath, []byte("struct Foo {};\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hURI := PathToURI(hPath)

	c := newFakeLSPClient(t, func(msg *message, send func(*message)) {
		if msg.ID == nil {
			return
		}
		switch msg.Method {
		case "textDocument/typeDefinition":
			res, _ := json.Marshal([]Location{{URI: hURI, Range: Range{Start: Position{Line: 0, Character: 7}}}})
			send(&message{JSONRPC: "2.0", ID: msg.ID, Result: res})
		case "textDocument/switchSourceHeader":
			res, _ := json.Marshal(hURI)
			send(&message{JSONRPC: "2.0", ID: msg.ID, Result: res})
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	locs, err := c.TypeDefinition(ctx, cppPath, Position{Line: 0, Character: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(locs) != 1 || URIToPath(locs[0].URI) != hPath {
		t.Fatalf("TypeDefinition = %+v, want %s", locs, hPath)
	}

	switched, err := c.SwitchSourceHeader(ctx, cppPath)
	if err != nil {
		t.Fatal(err)
	}
	if switched != hPath {
		t.Fatalf("SwitchSourceHeader = %q, want %q", switched, hPath)
	}
}

func TestClientSyncOpenDocsNotifiesWatchedFiles(t *testing.T) {
	dir := t.TempDir()
	hPath := filepath.Join(dir, "foo.h")
	cppPath := filepath.Join(dir, "foo.cpp")
	if err := os.WriteFile(hPath, []byte("struct Foo { int a; };\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cppPath, []byte("#include \"foo.h\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	watchedCh := make(chan string, 4)
	c := newFakeLSPClient(t, func(msg *message, _ func(*message)) {
		if msg.Method != "workspace/didChangeWatchedFiles" {
			return
		}
		var p struct {
			Changes []struct {
				URI  string `json:"uri"`
				Type int    `json:"type"`
			} `json:"changes"`
		}
		if err := json.Unmarshal(msg.Params, &p); err == nil {
			for _, ch := range p.Changes {
				watchedCh <- ch.URI
			}
		}
	})

	if _, err := c.Open(hPath); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Open(cppPath); err != nil {
		t.Fatal(err)
	}

	// Modify the already-open header on disk, then query the .cpp file.
	if err := os.WriteFile(hPath, []byte("struct Foo { int a; int b; };\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(hPath, future, future); err != nil {
		t.Fatal(err)
	}

	if _, err := c.Open(cppPath); err != nil {
		t.Fatal(err)
	}

	select {
	case gotURI := <-watchedCh:
		if gotURI != PathToURI(hPath) {
			t.Fatalf("watched URI = %q, want %q", gotURI, PathToURI(hPath))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for workspace/didChangeWatchedFiles")
	}
}
