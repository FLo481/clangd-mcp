package lsp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// maxOpenDocs bounds the number of documents clangd keeps ASTs for.
const maxOpenDocs = 32

// Options configures the clangd process.
type Options struct {
	Command string
	Args    []string
	RootDir string
	Stderr  io.Writer
	CDB     *CompileDB
}

// IndexStatus reflects clangd's background index progress notifications.
type IndexStatus struct {
	Active     bool
	Seen       bool
	Message    string
	Percentage int
}

type openDoc struct {
	version  int
	modTime  time.Time
	size     int64
	lastUsed time.Time
}

type diagState struct {
	version     int
	hasVersion  bool
	diagnostics []Diagnostic
	seq         uint64
	ch          chan struct{}
}

// Client is a goroutine-safe clangd client.
type Client struct {
	cmd  *exec.Cmd
	conn *conn
	cdb  *CompileDB

	serverInfo string

	docsMu           sync.Mutex
	docs             map[string]*openDoc
	nextVersion      map[string]int
	headerConfigured map[string]bool
	preambleDir      string

	diagMu sync.Mutex
	diags  map[string]*diagState

	indexMu sync.Mutex
	index   IndexStatus
}

// Start launches clangd and performs the LSP initialize handshake.
func Start(ctx context.Context, opts Options) (*Client, error) {
	cmd := exec.Command(opts.Command, opts.Args...)
	cmd.Dir = opts.RootDir
	cmd.Stderr = opts.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s: %w", opts.Command, err)
	}

	c := &Client{
		cmd:              cmd,
		cdb:              opts.CDB,
		docs:             make(map[string]*openDoc),
		nextVersion:      make(map[string]int),
		headerConfigured: make(map[string]bool),
		diags:            make(map[string]*diagState),
	}
	c.conn = newConn(stdout, stdin, c.handleNotification)
	go c.conn.run()

	if err := c.initialize(ctx, opts.RootDir); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Client) initialize(ctx context.Context, rootDir string) error {
	rootURI := PathToURI(rootDir)
	params := map[string]any{
		"processId": os.Getpid(),
		"rootUri":   rootURI,
		"workspaceFolders": []map[string]string{
			{"uri": rootURI, "name": filepath.Base(rootDir)},
		},
		"capabilities": map[string]any{
			"window": map[string]any{"workDoneProgress": true},
			"textDocument": map[string]any{
				"definition":         map[string]any{"linkSupport": false},
				"typeDefinition":     map[string]any{"linkSupport": false},
				"implementation":     map[string]any{"linkSupport": false},
				"references":         map[string]any{},
				"hover":              map[string]any{"contentFormat": []string{"plaintext"}},
				"documentSymbol":     map[string]any{"hierarchicalDocumentSymbolSupport": true},
				"callHierarchy":      map[string]any{},
				"typeHierarchy":      map[string]any{},
				"publishDiagnostics": map[string]any{"versionSupport": true},
			},
			"workspace": map[string]any{"symbol": map[string]any{}},
		},
	}

	var result struct {
		ServerInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if err := c.conn.call(ctx, "initialize", params, &result); err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	c.serverInfo = result.ServerInfo.Version
	if !strings.HasPrefix(c.serverInfo, result.ServerInfo.Name) {
		c.serverInfo = strings.TrimSpace(result.ServerInfo.Name + " " + c.serverInfo)
	}
	return c.conn.notify("initialized", map[string]any{})
}

// Close shuts clangd down, killing it if it does not exit in time.
func (c *Client) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.conn.call(ctx, "shutdown", nil, nil)
	_ = c.conn.notify("exit", nil)

	exited := make(chan struct{})
	go func() {
		_ = c.cmd.Wait()
		close(exited)
	}()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		_ = c.cmd.Process.Kill()
	}

	c.docsMu.Lock()
	preambleDir := c.preambleDir
	c.preambleDir = ""
	c.docsMu.Unlock()
	if preambleDir != "" {
		_ = os.RemoveAll(preambleDir)
	}
}

// ServerInfo returns clangd's self-reported name and version.
func (c *Client) ServerInfo() string {
	return c.serverInfo
}

// Index returns the latest background index progress.
func (c *Client) Index() IndexStatus {
	c.indexMu.Lock()
	defer c.indexMu.Unlock()
	return c.index
}

// OpenDocs returns the number of documents currently open in clangd.
func (c *Client) OpenDocs() int {
	c.docsMu.Lock()
	defer c.docsMu.Unlock()
	return len(c.docs)
}

// Done returns a channel that is closed when the clangd process exits.
func (c *Client) Done() <-chan struct{} {
	return c.conn.done
}

func (c *Client) handleNotification(method string, params json.RawMessage) {
	switch method {
	case "$/progress":
		c.handleProgress(params)
	case "textDocument/publishDiagnostics":
		c.handleDiagnostics(params)
	}
}

func (c *Client) handleProgress(params json.RawMessage) {
	var p struct {
		Token json.RawMessage `json:"token"`
		Value struct {
			Kind       string `json:"kind"`
			Title      string `json:"title"`
			Message    string `json:"message"`
			Percentage int    `json:"percentage"`
		} `json:"value"`
	}
	if err := json.Unmarshal(params, &p); err != nil || !strings.Contains(string(p.Token), "backgroundIndexProgress") {
		return
	}

	c.indexMu.Lock()
	defer c.indexMu.Unlock()
	c.index.Seen = true
	switch p.Value.Kind {
	case "begin":
		c.index.Active = true
		c.index.Message = p.Value.Message
		c.index.Percentage = p.Value.Percentage
	case "report":
		c.index.Message = p.Value.Message
		c.index.Percentage = p.Value.Percentage
	case "end":
		c.index.Active = false
		c.index.Message = ""
		c.index.Percentage = 100
	}
}

func (c *Client) handleDiagnostics(params json.RawMessage) {
	var p PublishDiagnosticsParams
	if err := json.Unmarshal(params, &p); err != nil || p.URI == "" {
		return
	}
	diags := make([]Diagnostic, len(p.Diagnostics))
	copy(diags, p.Diagnostics)

	c.diagMu.Lock()
	st := c.diagStateLocked(p.URI)
	st.diagnostics = diags
	if p.Version != nil {
		st.version = *p.Version
		st.hasVersion = true
	} else {
		st.version = 0
		st.hasVersion = false
	}
	st.seq++
	close(st.ch)
	st.ch = make(chan struct{})
	c.diagMu.Unlock()
}

func (c *Client) diagStateLocked(uri string) *diagState {
	st, ok := c.diags[uri]
	if !ok {
		st = &diagState{ch: make(chan struct{})}
		c.diags[uri] = st
	}
	return st
}

func (c *Client) diagSeq(uri string) uint64 {
	c.diagMu.Lock()
	defer c.diagMu.Unlock()
	if st, ok := c.diags[uri]; ok {
		return st.seq
	}
	return 0
}

// Open makes sure clangd has the current content of path, which it requires
// before answering AST-based requests for that document.
func (c *Client) Open(path string) (string, error) {
	uri, _, _, _, _, err := c.openVersioned(path, false, false)
	return uri, err
}

func (c *Client) openVersioned(path string, forceRefresh, refreshOnDepChange bool) (uri string, version int, changed, reopened bool, prevSeq uint64, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", 0, false, false, 0, err
	}
	uri = PathToURI(path)

	c.docsMu.Lock()
	defer c.docsMu.Unlock()

	cdbReloaded := c.reloadCDBLocked()
	otherChanged := c.syncOpenDocsLocked(path)

	doc, ok := c.docs[path]
	if ok && (forceRefresh || (refreshOnDepChange && (cdbReloaded || otherChanged))) {
		prevSeq = c.diagSeq(uri)
		delete(c.docs, path)
		_ = c.conn.notify("textDocument/didClose", map[string]any{
			"textDocument": map[string]string{"uri": uri},
		})
		ok = false
		reopened = true
	}

	if ok && doc.modTime.Equal(info.ModTime()) && doc.size == info.Size() {
		doc.lastUsed = time.Now()
		return uri, doc.version, false, false, c.diagSeq(uri), nil
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return "", 0, false, false, 0, err
	}

	if !reopened {
		prevSeq = c.diagSeq(uri)
	}

	if ok {
		c.nextVersion[path]++
		doc.version = c.nextVersion[path]
		doc.modTime = info.ModTime()
		doc.size = info.Size()
		doc.lastUsed = time.Now()
		if err := c.conn.notify("textDocument/didChange", map[string]any{
			"textDocument":   map[string]any{"uri": uri, "version": doc.version},
			"contentChanges": []map[string]string{{"text": string(content)}},
		}); err != nil {
			return "", 0, false, false, 0, err
		}
		_ = c.conn.notify("workspace/didChangeWatchedFiles", map[string]any{
			"changes": []map[string]any{{"uri": uri, "type": 2}},
		})
		return uri, doc.version, true, false, prevSeq, nil
	}

	if len(c.docs) >= maxOpenDocs {
		c.closeLeastRecentlyUsed()
	}
	c.configureHeaderLocked(path)
	c.nextVersion[path]++
	ver := c.nextVersion[path]
	c.docs[path] = &openDoc{version: ver, modTime: info.ModTime(), size: info.Size(), lastUsed: time.Now()}
	err = c.conn.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{
			"uri":        uri,
			"languageId": languageID(path),
			"version":    ver,
			"text":       string(content),
		},
	})
	return uri, ver, true, reopened, prevSeq, err
}

func (c *Client) reloadCDBLocked() bool {
	if c.cdb == nil || !c.cdb.ChangedOnDisk() {
		return false
	}
	newDB, err := LoadCompileDB(c.cdb.Path())
	if err != nil {
		return false
	}
	c.cdb = newDB
	c.headerConfigured = make(map[string]bool)
	_ = c.conn.notify("workspace/didChangeWatchedFiles", map[string]any{
		"changes": []map[string]any{
			{"uri": PathToURI(c.cdb.Path()), "type": 2},
		},
	})
	return true
}

func (c *Client) syncOpenDocsLocked(excludePath string) bool {
	var changes []map[string]any
	for p, d := range c.docs {
		if p == excludePath {
			continue
		}
		info, err := os.Stat(p)
		if errors.Is(err, os.ErrNotExist) {
			u := PathToURI(p)
			delete(c.docs, p)
			_ = c.conn.notify("textDocument/didClose", map[string]any{
				"textDocument": map[string]string{"uri": u},
			})
			changes = append(changes, map[string]any{"uri": u, "type": 3})
			continue
		}
		if err != nil || (d.modTime.Equal(info.ModTime()) && d.size == info.Size()) {
			continue
		}
		content, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		u := PathToURI(p)
		c.nextVersion[p]++
		d.version = c.nextVersion[p]
		d.modTime = info.ModTime()
		d.size = info.Size()
		_ = c.conn.notify("textDocument/didChange", map[string]any{
			"textDocument":   map[string]any{"uri": u, "version": d.version},
			"contentChanges": []map[string]string{{"text": string(content)}},
		})
		changes = append(changes, map[string]any{"uri": u, "type": 2})
	}
	if len(changes) == 0 {
		return false
	}
	_ = c.conn.notify("workspace/didChangeWatchedFiles", map[string]any{"changes": changes})
	return true
}

// configureHeaderLocked registers an in-memory compile command override for
// headers that are not in compile_commands.json, using -include with the
// including translation unit's preamble so non-self-contained headers parse
// with exact line numbers and real types.
func (c *Client) configureHeaderLocked(path string) {
	if c.cdb == nil || c.headerConfigured[path] {
		return
	}
	c.headerConfigured[path] = true
	if c.cdb.HasFile(path) {
		return
	}
	ov, ok := c.cdb.HeaderOverrideFor(path)
	if !ok {
		return
	}

	cmdArgs := append([]string(nil), ov.Args...)
	if ov.Preamble != "" {
		if c.preambleDir == "" {
			dir, err := os.MkdirTemp("", "clangd-mcp-preambles-*")
			if err != nil {
				return
			}
			c.preambleDir = dir
		}
		sum := sha256.Sum256([]byte(path))
		preamblePath := filepath.Join(c.preambleDir, hex.EncodeToString(sum[:8])+".h")
		if err := os.WriteFile(preamblePath, []byte(ov.Preamble), 0o600); err != nil {
			return
		}
		cmdArgs = append(cmdArgs, "-include", preamblePath)
	}
	cmdArgs = append(cmdArgs, path)

	_ = c.conn.notify("workspace/didChangeConfiguration", map[string]any{
		"settings": map[string]any{
			"compilationDatabaseChanges": map[string]any{
				path: map[string]any{
					"workingDirectory":   ov.WorkingDir,
					"compilationCommand": cmdArgs,
				},
			},
		},
	})
}

func (c *Client) closeLeastRecentlyUsed() {
	var oldestPath string
	var oldest time.Time
	for path, doc := range c.docs {
		if oldestPath == "" || doc.lastUsed.Before(oldest) {
			oldestPath = path
			oldest = doc.lastUsed
		}
	}
	delete(c.docs, oldestPath)
	_ = c.conn.notify("textDocument/didClose", map[string]any{
		"textDocument": map[string]string{"uri": PathToURI(oldestPath)},
	})
}

func languageID(path string) string {
	if strings.EqualFold(filepath.Ext(path), ".c") {
		return "c"
	}
	return "cpp"
}

func (c *Client) positionParams(path string, pos Position) (TextDocumentPositionParams, error) {
	uri, err := c.Open(path)
	if err != nil {
		return TextDocumentPositionParams{}, err
	}
	return TextDocumentPositionParams{TextDocument: TextDocumentIdentifier{URI: uri}, Position: pos}, nil
}

// SymbolInfo identifies the symbol(s) at pos using clangd's
// textDocument/symbolInfo extension.
func (c *Client) SymbolInfo(ctx context.Context, path string, pos Position) ([]SymbolDetails, error) {
	params, err := c.positionParams(path, pos)
	if err != nil {
		return nil, err
	}
	var details []SymbolDetails
	err = c.conn.call(ctx, "textDocument/symbolInfo", params, &details)
	return details, err
}

// WorkspaceSymbol searches clangd's index for symbols matching query.
func (c *Client) WorkspaceSymbol(ctx context.Context, query string) ([]SymbolInformation, error) {
	var syms []SymbolInformation
	err := c.conn.call(ctx, "workspace/symbol", map[string]string{"query": query}, &syms)
	return syms, err
}

func (c *Client) locations(ctx context.Context, method, path string, pos Position) ([]Location, error) {
	params, err := c.positionParams(path, pos)
	if err != nil {
		return nil, err
	}
	raw, err := c.conn.callRaw(ctx, method, params)
	if err != nil {
		return nil, err
	}
	return decodeLocations(raw)
}

// Definition returns the definition of the symbol at pos, or its declaration
// when pos already is the definition. On the declaration of a virtual method
// clangd appends the overrides.
func (c *Client) Definition(ctx context.Context, path string, pos Position) ([]Location, error) {
	return c.locations(ctx, "textDocument/definition", path, pos)
}

// TypeDefinition returns the definition of the type of the symbol at pos.
func (c *Client) TypeDefinition(ctx context.Context, path string, pos Position) ([]Location, error) {
	return c.locations(ctx, "textDocument/typeDefinition", path, pos)
}

// SwitchSourceHeader returns the counterpart header or source file path for
// path using clangd's textDocument/switchSourceHeader extension, or "" if none.
func (c *Client) SwitchSourceHeader(ctx context.Context, path string) (string, error) {
	uri, err := c.Open(path)
	if err != nil {
		return "", err
	}
	var resultURI string
	if err := c.conn.call(ctx, "textDocument/switchSourceHeader", TextDocumentIdentifier{URI: uri}, &resultURI); err != nil {
		return "", err
	}
	if resultURI == "" {
		return "", nil
	}
	return URIToPath(resultURI), nil
}

// Diagnostics returns clangd's compiler diagnostics for path, waiting for a fresh
// publishDiagnostics notification if the file was just opened, changed, or
// refreshed.
func (c *Client) Diagnostics(ctx context.Context, path string, refresh bool) ([]Diagnostic, error) {
	uri, version, changed, reopened, prevSeq, err := c.openVersioned(path, refresh, true)
	if err != nil {
		return nil, err
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}

	for {
		c.diagMu.Lock()
		st := c.diagStateLocked(uri)
		ready := false
		switch {
		case !changed:
			ready = st.seq > 0 && (!st.hasVersion || st.version >= version)
		case reopened:
			ready = st.seq > prevSeq && ((st.hasVersion && st.version >= version) || (!st.hasVersion && st.seq >= prevSeq+2))
		default:
			ready = st.seq > prevSeq && (!st.hasVersion || st.version >= version)
		}
		if ready {
			out := make([]Diagnostic, len(st.diagnostics))
			copy(out, st.diagnostics)
			c.diagMu.Unlock()
			return out, nil
		}
		ch := st.ch
		c.diagMu.Unlock()

		select {
		case <-ch:
		case <-c.conn.done:
			return nil, c.conn.closedError()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Implementation returns overrides of a virtual method or subclasses of a class.
func (c *Client) Implementation(ctx context.Context, path string, pos Position) ([]Location, error) {
	return c.locations(ctx, "textDocument/implementation", path, pos)
}

// References returns all references to the symbol at pos.
func (c *Client) References(ctx context.Context, path string, pos Position, includeDeclaration bool) ([]Location, error) {
	params, err := c.positionParams(path, pos)
	if err != nil {
		return nil, err
	}
	req := map[string]any{
		"textDocument": params.TextDocument,
		"position":     params.Position,
		"context":      map[string]bool{"includeDeclaration": includeDeclaration},
	}
	var locs []Location
	err = c.conn.call(ctx, "textDocument/references", req, &locs)
	return locs, err
}

// Hover returns clangd's plain-text hover information for the symbol at pos.
func (c *Client) Hover(ctx context.Context, path string, pos Position) (string, error) {
	params, err := c.positionParams(path, pos)
	if err != nil {
		return "", err
	}
	var h hover
	if err := c.conn.call(ctx, "textDocument/hover", params, &h); err != nil {
		return "", err
	}
	return h.Contents.Value, nil
}

// DocumentSymbols returns the symbol outline of path.
func (c *Client) DocumentSymbols(ctx context.Context, path string) ([]DocumentSymbol, error) {
	uri, err := c.Open(path)
	if err != nil {
		return nil, err
	}
	var syms []DocumentSymbol
	err = c.conn.call(ctx, "textDocument/documentSymbol", map[string]any{"textDocument": TextDocumentIdentifier{URI: uri}}, &syms)
	return syms, err
}

// PrepareCallHierarchy returns the call hierarchy item(s) at pos.
func (c *Client) PrepareCallHierarchy(ctx context.Context, path string, pos Position) ([]HierarchyItem, error) {
	return c.prepareHierarchy(ctx, "textDocument/prepareCallHierarchy", path, pos)
}

// PrepareTypeHierarchy returns the type hierarchy item(s) at pos.
func (c *Client) PrepareTypeHierarchy(ctx context.Context, path string, pos Position) ([]HierarchyItem, error) {
	return c.prepareHierarchy(ctx, "textDocument/prepareTypeHierarchy", path, pos)
}

func (c *Client) prepareHierarchy(ctx context.Context, method, path string, pos Position) ([]HierarchyItem, error) {
	params, err := c.positionParams(path, pos)
	if err != nil {
		return nil, err
	}
	var items []HierarchyItem
	err = c.conn.call(ctx, method, params, &items)
	return items, err
}

// IncomingCalls returns the callers of item.
func (c *Client) IncomingCalls(ctx context.Context, item HierarchyItem) ([]IncomingCall, error) {
	var calls []IncomingCall
	err := c.conn.call(ctx, "callHierarchy/incomingCalls", map[string]any{"item": item}, &calls)
	return calls, err
}

// OutgoingCalls returns the functions called by item.
func (c *Client) OutgoingCalls(ctx context.Context, item HierarchyItem) ([]OutgoingCall, error) {
	var calls []OutgoingCall
	err := c.conn.call(ctx, "callHierarchy/outgoingCalls", map[string]any{"item": item}, &calls)
	return calls, err
}

// Supertypes returns the direct base classes of item.
func (c *Client) Supertypes(ctx context.Context, item HierarchyItem) ([]HierarchyItem, error) {
	var items []HierarchyItem
	err := c.conn.call(ctx, "typeHierarchy/supertypes", map[string]any{"item": item}, &items)
	return items, err
}

// Subtypes returns the direct derived classes of item.
func (c *Client) Subtypes(ctx context.Context, item HierarchyItem) ([]HierarchyItem, error) {
	var items []HierarchyItem
	err := c.conn.call(ctx, "typeHierarchy/subtypes", map[string]any{"item": item}, &items)
	return items, err
}
