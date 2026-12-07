package tools

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"clangd-mcp/internal/lsp"
)

const maxSourceLineLength = 160

// sourceCache reads each file at most once per tool call.
type sourceCache map[string][]string

func (s sourceCache) line(path string, index int) (string, bool) {
	lines, ok := s[path]
	if !ok {
		data, err := os.ReadFile(path)
		if err == nil {
			lines = strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
		}
		s[path] = lines
	}
	if index < 0 || index >= len(lines) {
		return "", false
	}
	return lines[index], true
}

func (s sourceCache) snippet(path string, index int) string {
	text, _ := s.line(path, index)
	text = strings.TrimSpace(text)
	if len(text) > maxSourceLineLength {
		text = text[:maxSourceLineLength] + " ..."
	}
	return text
}

func (h *Service) formatLocation(loc lsp.Location, src sourceCache) string {
	path := lsp.URIToPath(loc.URI)
	line := loc.Range.Start.Line
	return fmt.Sprintf("%s:%d: %s", h.ws.Display(path), line+1, src.snippet(path, line))
}

func sortLocations(locs []lsp.Location) {
	sort.SliceStable(locs, func(i, j int) bool {
		if locs[i].URI != locs[j].URI {
			return locs[i].URI < locs[j].URI
		}
		return locs[i].Range.Start.Line < locs[j].Range.Start.Line
	})
}

func dedupeLocations(locs []lsp.Location) []lsp.Location {
	seen := make(map[string]bool)
	result := locs[:0]
	for _, loc := range locs {
		key := fmt.Sprintf("%s:%d", loc.URI, loc.Range.Start.Line)
		if !seen[key] {
			seen[key] = true
			result = append(result, loc)
		}
	}
	return result
}

// itemName relies on clangd putting the enclosing scope of index-based
// hierarchy items into detail.
func itemName(item lsp.HierarchyItem) string {
	if item.Detail == "" {
		return item.Name
	}
	return item.Detail + "::" + item.Name
}

func lineList(ranges []lsp.Range) string {
	seen := make(map[int]bool)
	var lines []int
	for _, r := range ranges {
		if !seen[r.Start.Line] {
			seen[r.Start.Line] = true
			lines = append(lines, r.Start.Line+1)
		}
	}
	sort.Ints(lines)
	parts := make([]string, len(lines))
	for i, l := range lines {
		parts[i] = fmt.Sprint(l)
	}
	return strings.Join(parts, ", ")
}

func (h *Service) indexNote() string {
	st := h.client.Index()
	if !st.Active {
		return ""
	}
	return fmt.Sprintf("\nNote: clangd background index is still building (%s, %d%%); index-based results (symbol lookup, references, callers) may be incomplete.", st.Message, st.Percentage)
}
