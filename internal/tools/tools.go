package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"clangd-mcp/internal/lsp"
)

const (
	defaultSymbolLimit    = 50
	defaultReferenceLimit = 200
	maxDepth              = 5
	maxTreeNodes          = 300
)

// Service executes clangd navigation queries against a single workspace and
// compilation database. It is safe for concurrent use.
type Service struct {
	client *lsp.Client
	ws     Workspace
	cdbDir string
}

// NewService creates a Service backed by client.
func NewService(client *lsp.Client, ws Workspace, cdbDir string) *Service {
	return &Service{client: client, ws: ws, cdbDir: cdbDir}
}

type statusIn struct{}

// FindSymbolIn holds inputs for find_symbol.
type FindSymbolIn struct {
	Query string `json:"query" jsonschema:"fuzzy symbol name; may be scoped (SAPupPhase::exec, ul::)"`
	Limit int    `json:"limit,omitempty" jsonschema:"maximum number of results (default 50)"`
}

// ReferencesIn holds inputs for find_references.
type ReferencesIn struct {
	Target
	IncludeDeclaration bool `json:"include_declaration,omitempty" jsonschema:"also list declarations and the definition"`
	Limit              int  `json:"limit,omitempty" jsonschema:"maximum number of references (default 200)"`
}

// HierarchyIn holds inputs for get_callers, get_callees, and get_type_hierarchy.
type HierarchyIn struct {
	Target
	Depth int `json:"depth,omitempty" jsonschema:"levels to expand, 1-5 (default 1)"`
}

// FileIn holds inputs for list_file_symbols.
type FileIn struct {
	File string `json:"file" jsonschema:"file path (workspace-relative, absolute WSL or Windows path)"`
}

const targetHelp = " Select the symbol by name (symbol, optionally narrowed by file) or by position (file + line + column, or file + line + symbol)."

// Register adds all clangd tools to server.
func Register(server *mcp.Server, client *lsp.Client, ws Workspace, cdbDir string) {
	s := NewService(client, ws, cdbDir)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "clangd_status",
		Description: "Show the clangd version, workspace, compilation database and background index progress. Index-based tools return incomplete results until the index is complete.",
	}, wrap(func(ctx context.Context, _ statusIn) (string, error) { return s.Status(ctx) }))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "find_symbol",
		Description: "Search the clangd index for C/C++ symbols (functions, classes, methods, macros, variables) by fuzzy name. Returns kind, qualified name and location.",
	}, wrap(s.FindSymbol))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_definition",
		Description: "Find the declaration and definition sites of a C/C++ symbol, resolved by the compiler (overloads, macros, templates)." + targetHelp,
	}, wrap(s.GetDefinition))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "find_references",
		Description: "Find all references to a C/C++ symbol across the codebase, grouped by file with the source line. Unlike text search this matches only the resolved symbol, not same-named ones. For an override this includes references through the overridden base method." + targetHelp,
	}, wrap(s.FindReferences))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_callers",
		Description: "Show the functions that call a C/C++ function, as a tree up to depth levels, with the call-site lines in each caller's file. For an override this includes calls through the overridden base method (virtual dispatch)." + targetHelp,
	}, wrap(s.GetCallers))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_callees",
		Description: "Show the functions called by a C/C++ function, as a tree up to depth levels, with the call-site lines in the calling function's file." + targetHelp,
	}, wrap(s.GetCallees))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "find_implementations",
		Description: "Find the overrides of a virtual method or the classes derived from a class." + targetHelp,
	}, wrap(s.FindImplementations))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_type_hierarchy",
		Description: "Show the base classes and derived classes of a C++ class as trees up to depth levels." + targetHelp,
	}, wrap(s.GetTypeHierarchy))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_hover",
		Description: "Show the type, signature, documentation comment and, for macros, the expansion of a C/C++ symbol." + targetHelp,
	}, wrap(s.GetHover))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_file_symbols",
		Description: "List the symbols (classes, functions, methods, macros, ...) defined in a C/C++ file as an outline with line numbers.",
	}, wrap(s.ListFileSymbols))
}

func wrap[In any](fn func(context.Context, In) (string, error)) func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		text, err := fn(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
	}
}

// Call dispatches a tool invocation by name with JSON-encoded arguments.
func (h *Service) Call(ctx context.Context, tool string, raw json.RawMessage) (string, error) {
	switch tool {
	case "status", "clangd_status":
		return h.Status(ctx)
	case "find_symbol":
		var in FindSymbolIn
		if err := decodeArgs(raw, &in); err != nil {
			return "", err
		}
		return h.FindSymbol(ctx, in)
	case "get_definition":
		var in Target
		if err := decodeArgs(raw, &in); err != nil {
			return "", err
		}
		return h.GetDefinition(ctx, in)
	case "find_references":
		var in ReferencesIn
		if err := decodeArgs(raw, &in); err != nil {
			return "", err
		}
		return h.FindReferences(ctx, in)
	case "get_callers":
		var in HierarchyIn
		if err := decodeArgs(raw, &in); err != nil {
			return "", err
		}
		return h.GetCallers(ctx, in)
	case "get_callees":
		var in HierarchyIn
		if err := decodeArgs(raw, &in); err != nil {
			return "", err
		}
		return h.GetCallees(ctx, in)
	case "find_implementations":
		var in Target
		if err := decodeArgs(raw, &in); err != nil {
			return "", err
		}
		return h.FindImplementations(ctx, in)
	case "get_type_hierarchy":
		var in HierarchyIn
		if err := decodeArgs(raw, &in); err != nil {
			return "", err
		}
		return h.GetTypeHierarchy(ctx, in)
	case "get_hover":
		var in Target
		if err := decodeArgs(raw, &in); err != nil {
			return "", err
		}
		return h.GetHover(ctx, in)
	case "list_file_symbols":
		var in FileIn
		if err := decodeArgs(raw, &in); err != nil {
			return "", err
		}
		return h.ListFileSymbols(ctx, in)
	default:
		return "", fmt.Errorf("unknown tool %q", tool)
	}
}

func decodeArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func (h *Service) forEachTarget(ctx context.Context, t Target, fn func(b *strings.Builder, p position, src sourceCache) error) (string, error) {
	src := sourceCache{}
	targets, err := h.resolve(ctx, t, src)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for i, p := range targets {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(p.label + "\n")
		if err := fn(&b, p, src); err != nil {
			return "", err
		}
	}
	b.WriteString(h.indexNote())
	return b.String(), nil
}

// Status reports clangd version, workspace, compilation database, and background index state.
func (h *Service) Status(_ context.Context) (string, error) {
	st := h.client.Index()
	index := "no progress reported yet (clangd starts indexing once it has loaded the compilation database)"
	switch {
	case st.Active:
		index = fmt.Sprintf("building (%s, %d%%)", st.Message, st.Percentage)
	case st.Seen:
		index = "complete"
	}
	return fmt.Sprintf("clangd: %s\nworkspace: %s\ncompilation database: %s\nbackground index: %s\nopen documents: %d",
		h.client.ServerInfo(), h.ws.Root, h.cdbDir, index, h.client.OpenDocs()), nil
}

// FindSymbol searches clangd's workspace index for symbols matching in.Query.
func (h *Service) FindSymbol(ctx context.Context, in FindSymbolIn) (string, error) {
	syms, err := h.client.WorkspaceSymbol(ctx, strings.TrimSpace(in.Query))
	if err != nil {
		return "", err
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultSymbolLimit
	}

	var b strings.Builder
	if len(syms) == 0 {
		fmt.Fprintf(&b, "No symbols match %q.", in.Query)
	}
	for i, s := range syms {
		if i == limit {
			fmt.Fprintf(&b, "... %d more; refine the query or raise limit\n", len(syms)-i)
			break
		}
		fmt.Fprintf(&b, "%s %s [%s:%d]\n", s.Kind, s.QualifiedName(), h.ws.Display(lsp.URIToPath(s.Location.URI)), s.Location.Range.Start.Line+1)
	}
	b.WriteString(h.indexNote())
	return b.String(), nil
}

// GetDefinition returns declaration and definition locations for in.
func (h *Service) GetDefinition(ctx context.Context, in Target) (string, error) {
	return h.forEachTarget(ctx, in, func(b *strings.Builder, p position, src sourceCache) error {
		details, err := h.client.SymbolInfo(ctx, p.path, p.pos)
		if err != nil {
			return err
		}
		if len(details) == 0 {
			b.WriteString("  no symbol at this position\n")
		}
		for _, d := range details {
			def := d.Definition
			if def == nil && d.Declaration != nil {
				if def, err = h.definitionElsewhere(ctx, *d.Declaration); err != nil {
					return err
				}
			}
			b.WriteString("  " + d.QualifiedName() + "\n")
			if d.Declaration != nil {
				b.WriteString("    declaration: " + h.formatLocation(*d.Declaration, src) + "\n")
			}
			if def != nil {
				b.WriteString("    definition:  " + h.formatLocation(*def, src) + "\n")
			} else {
				b.WriteString("    definition:  none in the indexed sources\n")
			}
		}
		return nil
	})
}

// definitionElsewhere finds a definition outside the declaring file's AST.
// clangd answers go-to-definition on a virtual method's declaration with the
// overrides as well, so those are subtracted.
func (h *Service) definitionElsewhere(ctx context.Context, decl lsp.Location) (*lsp.Location, error) {
	path := lsp.URIToPath(decl.URI)
	defs, err := h.client.Definition(ctx, path, decl.Range.Start)
	if err != nil {
		return nil, err
	}
	impls, err := h.client.Implementation(ctx, path, decl.Range.Start)
	if err != nil {
		return nil, err
	}
	exclude := map[lsp.Location]bool{decl: true}
	for _, impl := range impls {
		exclude[impl] = true
	}
	for _, def := range defs {
		if !exclude[def] {
			return &def, nil
		}
	}
	return nil, nil
}

// FindReferences returns references to the target symbol grouped by file.
func (h *Service) FindReferences(ctx context.Context, in ReferencesIn) (string, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = defaultReferenceLimit
	}
	return h.forEachTarget(ctx, in.Target, func(b *strings.Builder, p position, src sourceCache) error {
		refs, err := h.client.References(ctx, p.path, p.pos, in.IncludeDeclaration)
		if err != nil {
			return err
		}
		sortLocations(refs)
		refs = dedupeLocations(refs)

		files := 0
		for i, ref := range refs {
			if i == 0 || ref.URI != refs[i-1].URI {
				files++
			}
		}
		fmt.Fprintf(b, "  %d reference(s) in %d file(s)\n", len(refs), files)

		for i, ref := range refs {
			if i == limit {
				fmt.Fprintf(b, "  ... %d more; raise limit to see them\n", len(refs)-i)
				break
			}
			path := lsp.URIToPath(ref.URI)
			if i == 0 || ref.URI != refs[i-1].URI {
				b.WriteString("  " + h.ws.Display(path) + "\n")
			}
			fmt.Fprintf(b, "    %d: %s\n", ref.Range.Start.Line+1, src.snippet(path, ref.Range.Start.Line))
		}
		return nil
	})
}

// GetCallers returns the incoming call tree for the target function.
func (h *Service) GetCallers(ctx context.Context, in HierarchyIn) (string, error) {
	return h.callTree(ctx, in, "Callers (call-site lines are in the caller's file):", "calls at lines", func(item lsp.HierarchyItem) ([]edge, error) {
		calls, err := h.client.IncomingCalls(ctx, item)
		edges := make([]edge, len(calls))
		for i, c := range calls {
			edges[i] = edge{item: c.From, ranges: c.FromRanges}
		}
		return edges, err
	})
}

// GetCallees returns the outgoing call tree for the target function.
func (h *Service) GetCallees(ctx context.Context, in HierarchyIn) (string, error) {
	return h.callTree(ctx, in, "Callees (call-site lines are in the calling function's file):", "called at lines", func(item lsp.HierarchyItem) ([]edge, error) {
		calls, err := h.client.OutgoingCalls(ctx, item)
		edges := make([]edge, len(calls))
		for i, c := range calls {
			edges[i] = edge{item: c.To, ranges: c.FromRanges}
		}
		return edges, err
	})
}

func (h *Service) callTree(ctx context.Context, in HierarchyIn, heading, sitesLabel string, children func(lsp.HierarchyItem) ([]edge, error)) (string, error) {
	return h.forEachTarget(ctx, in.Target, func(b *strings.Builder, p position, src sourceCache) error {
		items, err := h.client.PrepareCallHierarchy(ctx, p.path, p.pos)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			b.WriteString("  no function at this position\n")
		}
		for _, item := range items {
			b.WriteString(heading + "\n")
			w := treeWalker{h: h, b: b, children: children, sitesLabel: sitesLabel, maxDepth: clampDepth(in.Depth), expanded: map[string]bool{}}
			w.walk(item)
		}
		return nil
	})
}

// FindImplementations returns overrides of a virtual method or subclasses of a class.
func (h *Service) FindImplementations(ctx context.Context, in Target) (string, error) {
	return h.forEachTarget(ctx, in, func(b *strings.Builder, p position, src sourceCache) error {
		locs, err := h.client.Implementation(ctx, p.path, p.pos)
		if err != nil {
			return err
		}
		sortLocations(locs)
		if len(locs) == 0 {
			b.WriteString("  no implementations found\n")
		}
		for _, loc := range dedupeLocations(locs) {
			b.WriteString("  " + h.formatLocation(loc, src) + "\n")
		}
		return nil
	})
}

// GetTypeHierarchy returns base and derived class trees for the target class.
func (h *Service) GetTypeHierarchy(ctx context.Context, in HierarchyIn) (string, error) {
	return h.forEachTarget(ctx, in.Target, func(b *strings.Builder, p position, src sourceCache) error {
		items, err := h.client.PrepareTypeHierarchy(ctx, p.path, p.pos)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			b.WriteString("  no class at this position\n")
		}
		for _, item := range items {
			for _, dir := range []struct {
				heading string
				fetch   func(context.Context, lsp.HierarchyItem) ([]lsp.HierarchyItem, error)
			}{
				{"Base classes:", h.client.Supertypes},
				{"Derived classes:", h.client.Subtypes},
			} {
				b.WriteString(dir.heading + "\n")
				w := treeWalker{h: h, b: b, maxDepth: clampDepth(in.Depth), expanded: map[string]bool{}}
				w.children = func(item lsp.HierarchyItem) ([]edge, error) {
					related, err := dir.fetch(ctx, item)
					edges := make([]edge, len(related))
					for i, r := range related {
						edges[i] = edge{item: r}
					}
					return edges, err
				}
				w.walk(item)
			}
		}
		return nil
	})
}

// GetHover returns type, signature, doc comment, or macro expansion for in.
func (h *Service) GetHover(ctx context.Context, in Target) (string, error) {
	return h.forEachTarget(ctx, in, func(b *strings.Builder, p position, src sourceCache) error {
		text, err := h.client.Hover(ctx, p.path, p.pos)
		if err != nil {
			return err
		}
		if strings.TrimSpace(text) == "" {
			text = "no hover information"
		}
		for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
			b.WriteString("  " + line + "\n")
		}
		return nil
	})
}

// ListFileSymbols returns the symbol outline of in.File.
func (h *Service) ListFileSymbols(ctx context.Context, in FileIn) (string, error) {
	path, err := h.ws.Resolve(in.File)
	if err != nil {
		return "", err
	}
	syms, err := h.client.DocumentSymbols(ctx, path)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(h.ws.Display(path) + "\n")
	if len(syms) == 0 {
		b.WriteString("  no symbols\n")
	}
	writeDocumentSymbols(&b, syms, 1)
	return b.String(), nil
}

func writeDocumentSymbols(b *strings.Builder, syms []lsp.DocumentSymbol, depth int) {
	for _, s := range syms {
		detail := ""
		if s.Detail != "" {
			detail = " (" + s.Detail + ")"
		}
		fmt.Fprintf(b, "%s%d: %s %s%s\n", strings.Repeat("  ", depth), s.SelectionRange.Start.Line+1, s.Kind, s.Name, detail)
		writeDocumentSymbols(b, s.Children, depth+1)
	}
}

func clampDepth(depth int) int {
	return min(max(depth, 1), maxDepth)
}

type edge struct {
	item   lsp.HierarchyItem
	ranges []lsp.Range
}

// treeWalker prints a call or type hierarchy depth-first. Each item is
// expanded only once so that recursion and diamonds stay bounded.
type treeWalker struct {
	h          *Service
	b          *strings.Builder
	children   func(lsp.HierarchyItem) ([]edge, error)
	sitesLabel string
	maxDepth   int
	nodes      int
	expanded   map[string]bool
	truncated  bool
}

func (w *treeWalker) walk(root lsp.HierarchyItem) {
	w.expanded[itemKey(root)] = true
	w.expand(root, 1)
	if w.truncated {
		fmt.Fprintf(w.b, "  ... stopped after %d entries; lower depth or query a deeper function directly\n", maxTreeNodes)
	}
}

func (w *treeWalker) expand(item lsp.HierarchyItem, depth int) {
	indent := strings.Repeat("  ", depth)
	edges, err := w.children(item)
	if err != nil {
		fmt.Fprintf(w.b, "%s(error: %v)\n", indent, err)
		return
	}
	if len(edges) == 0 && depth == 1 {
		w.b.WriteString(indent + "(none)\n")
	}
	sort.SliceStable(edges, func(i, j int) bool {
		a, b := edges[i].item, edges[j].item
		if itemName(a) != itemName(b) {
			return itemName(a) < itemName(b)
		}
		return itemKey(a) < itemKey(b)
	})

	for _, e := range edges {
		if w.nodes == maxTreeNodes {
			w.truncated = true
			return
		}
		w.nodes++

		path := lsp.URIToPath(e.item.URI)
		fmt.Fprintf(w.b, "%s- %s [%s:%d]", indent, itemName(e.item), w.h.ws.Display(path), e.item.SelectionRange.Start.Line+1)
		if w.sitesLabel != "" && len(e.ranges) > 0 {
			fmt.Fprintf(w.b, " %s %s", w.sitesLabel, lineList(e.ranges))
		}

		key := itemKey(e.item)
		if depth < w.maxDepth && w.expanded[key] {
			w.b.WriteString(" (expanded above)\n")
			continue
		}
		w.b.WriteString("\n")
		if depth < w.maxDepth {
			w.expanded[key] = true
			w.expand(e.item, depth+1)
		}
	}
}

func itemKey(item lsp.HierarchyItem) string {
	return fmt.Sprintf("%s:%d:%d", item.URI, item.SelectionRange.Start.Line, item.SelectionRange.Start.Character)
}
