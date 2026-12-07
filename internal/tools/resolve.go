package tools

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf16"

	"clangd-mcp/internal/lsp"
)

// maxTargets bounds how many same-named symbols (e.g. overloads) one call handles.
const maxTargets = 5

// Target selects a symbol either by name or by position.
type Target struct {
	Symbol string `json:"symbol,omitempty" jsonschema:"symbol name, plain (myFunc) or qualified (MyClass::doWork)"`
	File   string `json:"file,omitempty" jsonschema:"file path (workspace-relative, absolute WSL or Windows path); narrows a symbol lookup to this file or, together with line, selects a position"`
	Line   int    `json:"line,omitempty" jsonschema:"1-based line in file; needs column or symbol to locate the symbol on that line"`
	Column int    `json:"column,omitempty" jsonschema:"1-based column of the symbol on line"`
}

type position struct {
	path  string
	pos   lsp.Position
	label string
}

func (h *Service) resolve(ctx context.Context, t Target, src sourceCache) ([]position, error) {
	if t.File != "" && t.Line > 0 {
		return h.resolvePosition(t, src)
	}
	if t.Symbol == "" {
		return nil, errors.New("provide symbol, or file and line (plus column or symbol)")
	}

	syms, err := h.client.WorkspaceSymbol(ctx, strings.TrimPrefix(strings.TrimSpace(t.Symbol), "::"))
	if err != nil {
		return nil, err
	}
	matches := matchSymbols(syms, t.Symbol)

	if t.File != "" {
		path, err := h.ws.Resolve(t.File)
		if err != nil {
			return nil, err
		}
		var inFile []lsp.SymbolInformation
		for _, s := range matches {
			if lsp.URIToPath(s.Location.URI) == path {
				inFile = append(inFile, s)
			}
		}
		matches = inFile
	}

	if len(matches) == 0 {
		return nil, fmt.Errorf("no symbol named %q found%s%s", t.Symbol, h.candidateList(syms), h.indexNote())
	}
	if len(matches) > maxTargets {
		return nil, fmt.Errorf("%d symbols named %q; narrow the lookup with file or file+line%s", len(matches), t.Symbol, h.candidateList(matches))
	}

	targets := make([]position, 0, len(matches))
	for _, s := range matches {
		path := lsp.URIToPath(s.Location.URI)
		targets = append(targets, position{
			path:  path,
			pos:   s.Location.Range.Start,
			label: fmt.Sprintf("%s %s [%s:%d]", s.Kind, s.QualifiedName(), h.ws.Display(path), s.Location.Range.Start.Line+1),
		})
	}
	return targets, nil
}

func (h *Service) resolvePosition(t Target, src sourceCache) ([]position, error) {
	path, err := h.ws.Resolve(t.File)
	if err != nil {
		return nil, err
	}
	text, ok := src.line(path, t.Line-1)
	if !ok {
		return nil, fmt.Errorf("%s has no line %d", h.ws.Display(path), t.Line)
	}

	var column int
	switch {
	case t.Column > 0:
		column = t.Column - 1
	case t.Symbol != "":
		column = findIdentifier(text, unqualified(t.Symbol))
		if column < 0 {
			return nil, fmt.Errorf("%q not found on %s:%d: %s", unqualified(t.Symbol), h.ws.Display(path), t.Line, strings.TrimSpace(text))
		}
	default:
		return nil, errors.New("file and line also need column or symbol")
	}

	label := fmt.Sprintf("%s:%d:%d", h.ws.Display(path), t.Line, column+1)
	if t.Symbol != "" {
		label = fmt.Sprintf("%s [%s]", t.Symbol, label)
	}
	return []position{{path: path, pos: lsp.Position{Line: t.Line - 1, Character: column}, label: label}}, nil
}

// matchSymbols picks the symbols whose name matches query, preferring exact
// qualified matches over scope-suffix matches over plain name matches.
func matchSymbols(syms []lsp.SymbolInformation, query string) []lsp.SymbolInformation {
	q := strings.TrimPrefix(strings.TrimSpace(query), "::")
	tiers := []func(lsp.SymbolInformation) bool{
		func(s lsp.SymbolInformation) bool { return s.QualifiedName() == q },
		func(s lsp.SymbolInformation) bool { return strings.HasSuffix(s.QualifiedName(), "::"+q) },
		func(s lsp.SymbolInformation) bool { return !strings.Contains(q, "::") && s.Name == q },
	}
	for _, matches := range tiers {
		var result []lsp.SymbolInformation
		for _, s := range syms {
			if matches(s) {
				result = append(result, s)
			}
		}
		if len(result) > 0 {
			return result
		}
	}
	return nil
}

func (h *Service) candidateList(syms []lsp.SymbolInformation) string {
	if len(syms) == 0 {
		return ""
	}
	sorted := append([]lsp.SymbolInformation(nil), syms...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].QualifiedName() < sorted[j].QualifiedName() })

	var b strings.Builder
	b.WriteString("; candidates:")
	for i, s := range sorted {
		if i == 10 {
			fmt.Fprintf(&b, "\n  ... and %d more", len(sorted)-i)
			break
		}
		fmt.Fprintf(&b, "\n  %s %s [%s:%d]", s.Kind, s.QualifiedName(), h.ws.Display(lsp.URIToPath(s.Location.URI)), s.Location.Range.Start.Line+1)
	}
	return b.String()
}

func unqualified(symbol string) string {
	if i := strings.LastIndex(symbol, "::"); i >= 0 {
		return symbol[i+2:]
	}
	return symbol
}

// findIdentifier returns the UTF-16 column of the first whole-word occurrence
// of name in active C/C++ code on line (ignoring comments and string/character
// literals), or -1.
func findIdentifier(line, name string) int {
	if name == "" {
		return -1
	}
	mask := codeMask(line)
	re := regexp.MustCompile(`(^|[^A-Za-z0-9_])(` + regexp.QuoteMeta(name) + `)($|[^A-Za-z0-9_])`)
	offset := 0
	for offset <= len(line) {
		m := re.FindStringSubmatchIndex(line[offset:])
		if m == nil {
			return -1
		}
		start := offset + m[4]
		end := offset + m[5]
		if isCodeRange(mask, start, end) {
			return len(utf16.Encode([]rune(line[:start])))
		}
		offset = end
	}
	return -1
}

// codeMask marks byte offsets in line that lie outside C/C++ comments and
// string/character literals.
func codeMask(line string) []bool {
	mask := make([]bool, len(line))
	inBlock := false
	var quote byte
	for i := 0; i < len(line); {
		if inBlock {
			if i+1 < len(line) && line[i] == '*' && line[i+1] == '/' {
				inBlock = false
				i += 2
				continue
			}
			i++
			continue
		}
		if quote != 0 {
			if line[i] == '\\' && i+1 < len(line) {
				i += 2
				continue
			}
			if line[i] == quote {
				quote = 0
			}
			i++
			continue
		}
		if line[i] == '"' {
			quote = '"'
			i++
			continue
		}
		if line[i] == '\'' && !isDigitSeparator(line, i) {
			quote = '\''
			i++
			continue
		}
		if i+1 < len(line) && line[i] == '/' && line[i+1] == '/' {
			break
		}
		if i+1 < len(line) && line[i] == '/' && line[i+1] == '*' {
			inBlock = true
			i += 2
			continue
		}
		mask[i] = true
		i++
	}
	return mask
}

func isCodeRange(mask []bool, start, end int) bool {
	if start >= end || end > len(mask) {
		return false
	}
	for i := start; i < end; i++ {
		if !mask[i] {
			return false
		}
	}
	return true
}

func isDigitSeparator(line string, i int) bool {
	if i == 0 || i+1 >= len(line) {
		return false
	}
	prev, next := line[i-1], line[i+1]
	if !isHexDigit(prev) || !isHexDigit(next) {
		return false
	}
	if prev == '8' && i >= 2 && line[i-2] == 'u' && (i == 2 || !isIdentChar(line[i-3])) {
		return false
	}
	return true
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isIdentChar(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}
