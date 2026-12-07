package lsp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// Client is a goroutine-safe clangd client.
type Client struct {
	cmd  *exec.Cmd
	conn *conn
	cdb  *CompileDB

	serverInfo string

	docsMu           sync.Mutex
	docs             map[string]*openDoc
	headerConfigured map[string]bool
	preambleDir      string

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
		headerConfigured: make(map[string]bool),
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
				"definition":     map[string]any{"linkSupport": false},
				"implementation": map[string]any{"linkSupport": false},
				"references":     map[string]any{},
				"hover":          map[string]any{"contentFormat": []string{"plaintext"}},
				"documentSymbol": map[string]any{"hierarchicalDocumentSymbolSupport": true},
				"callHierarchy":  map[string]any{},
				"typeHierarchy":  map[string]any{},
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
	if method != "$/progress" {
		return
	}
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

// Open makes sure clangd has the current content of path, which it requires
// before answering AST-based requests for that document.
func (c *Client) Open(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	uri := PathToURI(path)

	c.docsMu.Lock()
	defer c.docsMu.Unlock()

	doc, ok := c.docs[path]
	if ok && doc.modTime.Equal(info.ModTime()) && doc.size == info.Size() {
		doc.lastUsed = time.Now()
		return uri, nil
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}

	if ok {
		doc.version++
		doc.modTime = info.ModTime()
		doc.size = info.Size()
		doc.lastUsed = time.Now()
		return uri, c.conn.notify("textDocument/didChange", map[string]any{
			"textDocument":   map[string]any{"uri": uri, "version": doc.version},
			"contentChanges": []map[string]string{{"text": string(content)}},
		})
	}

	if len(c.docs) >= maxOpenDocs {
		c.closeLeastRecentlyUsed()
	}
	c.configureHeaderLocked(path)
	c.docs[path] = &openDoc{version: 1, modTime: info.ModTime(), size: info.Size(), lastUsed: time.Now()}
	return uri, c.conn.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{
			"uri":        uri,
			"languageId": languageID(path),
			"version":    1,
			"text":       string(content),
		},
	})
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
