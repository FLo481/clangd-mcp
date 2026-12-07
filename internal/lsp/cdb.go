package lsp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CompileEntry is a single translation unit from compile_commands.json.
type CompileEntry struct {
	Directory string   `json:"directory"`
	File      string   `json:"file"`
	Arguments []string `json:"arguments"`
	Command   string   `json:"command"`
}

// CompileDB holds the parsed compile_commands.json entries used to seed clangd
// and synthesize include preambles for non-self-contained headers.
type CompileDB struct {
	path    string
	modTime time.Time
	size    int64
	entries []CompileEntry
	byFile  map[string]*CompileEntry
	byDir   map[string][]*CompileEntry
}

// LoadCompileDB reads and indexes compile_commands.json at cdbPath.
func LoadCompileDB(cdbPath string) (*CompileDB, error) {
	info, err := os.Stat(cdbPath)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(cdbPath)
	if err != nil {
		return nil, err
	}
	var raw []CompileEntry
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", cdbPath, err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%s has no entries", cdbPath)
	}

	db := &CompileDB{
		path:    cdbPath,
		modTime: info.ModTime(),
		size:    info.Size(),
		entries: make([]CompileEntry, len(raw)),
		byFile:  make(map[string]*CompileEntry, len(raw)),
		byDir:   make(map[string][]*CompileEntry),
	}
	for i, e := range raw {
		if !filepath.IsAbs(e.File) {
			e.File = filepath.Join(e.Directory, e.File)
		}
		e.File = filepath.Clean(e.File)
		if len(e.Arguments) == 0 && e.Command != "" {
			e.Arguments = splitCommand(e.Command)
		}
		db.entries[i] = e
		ptr := &db.entries[i]
		if _, exists := db.byFile[e.File]; !exists {
			db.byFile[e.File] = ptr
			dir := filepath.Dir(e.File)
			db.byDir[dir] = append(db.byDir[dir], ptr)
		}
	}
	return db, nil
}

// Path returns the compile_commands.json path this database was loaded from.
func (db *CompileDB) Path() string {
	if db == nil {
		return ""
	}
	return db.path
}

// ChangedOnDisk reports whether compile_commands.json has been modified since
// this database was loaded.
func (db *CompileDB) ChangedOnDisk() bool {
	if db == nil || db.path == "" {
		return false
	}
	info, err := os.Stat(db.path)
	if err != nil {
		return false
	}
	return !db.modTime.Equal(info.ModTime()) || db.size != info.Size()
}

// Seed returns the path of the first compiled file in the database.
func (db *CompileDB) Seed() string {
	if db == nil || len(db.entries) == 0 {
		return ""
	}
	return db.entries[0].File
}

// HasFile reports whether path is itself a compiled translation unit.
func (db *CompileDB) HasFile(path string) bool {
	if db == nil {
		return false
	}
	_, ok := db.byFile[filepath.Clean(path)]
	return ok
}

type includeLink struct {
	file string
	line int // 0-based line of the #include directive
}

// HeaderOverride describes a synthesized compile command and preamble for a
// header that is not itself in compile_commands.json.
type HeaderOverride struct {
	WorkingDir string
	Args       []string // without -include <preamble> and <headerPath>
	Preamble   string
}

// HeaderOverrideFor finds a compiled translation unit that includes headerPath
// (directly or via umbrella headers in the same directory) and builds the
// preamble and compile flags needed to parse headerPath in that context.
func (db *CompileDB) HeaderOverrideFor(headerPath string) (HeaderOverride, bool) {
	if db == nil {
		return HeaderOverride{}, false
	}
	headerPath = filepath.Clean(headerPath)
	if db.HasFile(headerPath) {
		return HeaderOverride{}, false
	}

	tu, chain, ok := db.findIncludeChain(headerPath)
	if !ok {
		return HeaderOverride{}, false
	}

	var preamble strings.Builder
	quoteDirs := make([]string, 0, len(chain))
	seenDir := make(map[string]bool)
	for _, link := range chain {
		seg, err := extractPrefix(link.file, link.line)
		if err != nil {
			return HeaderOverride{}, false
		}
		if seg != "" {
			preamble.WriteString(seg)
			if !strings.HasSuffix(seg, "\n") {
				preamble.WriteString("\n")
			}
		}
		d := filepath.Dir(link.file)
		if !seenDir[d] {
			seenDir[d] = true
			quoteDirs = append(quoteDirs, d)
		}
	}

	args := buildHeaderArgs(tu, quoteDirs)
	return HeaderOverride{
		WorkingDir: tu.Directory,
		Args:       args,
		Preamble:   preamble.String(),
	}, true
}

func (db *CompileDB) findIncludeChain(headerPath string) (*CompileEntry, []includeLink, bool) {
	// 1. Direct include from a compiled TU (same stem -> same dir -> all).
	if tu, line, ok := db.findDirectTUIncluder(headerPath); ok {
		return tu, []includeLink{{file: tu.File, line: line}}, true
	}

	// 2. Transitive include through umbrella headers in the header's directory
	// (e.g. SAPupphstatus.c -> SAPupf.h -> SAPupphstatus.h, or -> SAPupLib.h -> SAPupLibString.h).
	dir := filepath.Dir(headerPath)
	dirHeaders := listHeadersInDir(dir)
	if len(dirHeaders) == 0 {
		return nil, nil, false
	}

	type node struct {
		target string
		suffix []includeLink // links from target down to headerPath (reversed until returned)
	}
	visited := map[string]bool{headerPath: true}
	queue := []node{{target: headerPath}}

	const maxDepth = 3
	for depth := 0; depth < maxDepth && len(queue) > 0; depth++ {
		var next []node
		for _, cur := range queue {
			for _, h := range dirHeaders {
				if visited[h] {
					continue
				}
				line, ok := findIncludeLine(h, cur.target, nil, "")
				if !ok {
					continue
				}
				visited[h] = true
				suffix := append([]includeLink{{file: h, line: line}}, cur.suffix...)
				if tu, tuLine, found := db.findDirectTUIncluder(h); found {
					chain := append([]includeLink{{file: tu.File, line: tuLine}}, suffix...)
					return tu, chain, true
				}
				next = append(next, node{target: h, suffix: suffix})
			}
		}
		queue = next
	}
	return nil, nil, false
}

func (db *CompileDB) findDirectTUIncluder(target string) (*CompileEntry, int, bool) {
	dir := filepath.Dir(target)
	stem := strings.TrimSuffix(filepath.Base(target), filepath.Ext(target))

	// Prefer same-stem TU in the same directory (e.g. Foo.c for Foo.h).
	for _, ext := range []string{".c", ".cpp", ".cc", ".cxx", ".C"} {
		if tu, ok := db.byFile[filepath.Join(dir, stem+ext)]; ok {
			if line, found := findIncludeLine(tu.File, target, includeDirs(tu), tu.Directory); found {
				return tu, line, true
			}
		}
	}

	// Next prefer other TUs in the same directory.
	for _, tu := range db.byDir[dir] {
		if line, found := findIncludeLine(tu.File, target, includeDirs(tu), tu.Directory); found {
			return tu, line, true
		}
	}

	// Finally scan remaining TUs in compile_commands.json.
	for i := range db.entries {
		tu := &db.entries[i]
		if filepath.Dir(tu.File) == dir {
			continue
		}
		if line, found := findIncludeLine(tu.File, target, includeDirs(tu), tu.Directory); found {
			return tu, line, true
		}
	}
	return nil, 0, false
}

func listHeadersInDir(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var headers []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		switch strings.ToLower(filepath.Ext(e.Name())) {
		case ".h", ".hpp", ".hh", ".hxx", ".inl":
			headers = append(headers, filepath.Join(dir, e.Name()))
		}
	}
	return headers
}

// findIncludeLine scans srcFile for an #include directive that resolves to
// target, returning its 0-based line number. It prefers directives at minimal
// preprocessor nesting depth (to avoid #ifdef SAPonNT branches when a top-level
// include exists).
func findIncludeLine(srcFile, target string, incDirs []string, workDir string) (int, bool) {
	f, err := os.Open(srcFile)
	if err != nil {
		return 0, false
	}
	defer f.Close()

	targetBase := filepath.Base(target)
	srcDir := filepath.Dir(srcFile)

	bestLine := -1
	bestDepth := 1 << 30
	condDepth := 0
	inBlockComment := false

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for lineNo := 0; scanner.Scan(); lineNo++ {
		cleaned, nextBlock := stripLineComments(scanner.Text(), inBlockComment)
		inBlockComment = nextBlock
		trimmed := strings.TrimSpace(cleaned)
		if !strings.HasPrefix(trimmed, "#") {
			continue
		}
		dir := strings.TrimSpace(trimmed[1:])
		switch {
		case hasDirective(dir, "if"), hasDirective(dir, "ifdef"), hasDirective(dir, "ifndef"):
			condDepth++
		case hasDirective(dir, "endif"):
			if condDepth > 0 {
				condDepth--
			}
		case hasDirective(dir, "include"):
			inc := parseIncludeTarget(dir)
			if inc == "" || !strings.EqualFold(filepath.Base(inc), targetBase) {
				continue
			}
			if resolvesTo(inc, srcDir, incDirs, workDir, target) && condDepth < bestDepth {
				bestDepth = condDepth
				bestLine = lineNo
				if bestDepth == 0 {
					return bestLine, true
				}
			}
		}
	}
	if bestLine >= 0 {
		return bestLine, true
	}
	return 0, false
}

func parseIncludeTarget(directive string) string {
	rest := strings.TrimSpace(strings.TrimPrefix(directive, "include"))
	if len(rest) < 3 {
		return ""
	}
	var end byte
	switch rest[0] {
	case '"':
		end = '"'
	case '<':
		end = '>'
	default:
		return ""
	}
	i := strings.IndexByte(rest[1:], end)
	if i < 0 {
		return ""
	}
	return rest[1 : 1+i]
}

func resolvesTo(inc, srcDir string, incDirs []string, workDir, target string) bool {
	if filepath.IsAbs(inc) {
		return filepath.Clean(inc) == target
	}
	if filepath.Clean(filepath.Join(srcDir, inc)) == target {
		return true
	}
	for _, d := range incDirs {
		if !filepath.IsAbs(d) && workDir != "" {
			d = filepath.Join(workDir, d)
		}
		if filepath.Clean(filepath.Join(d, inc)) == target {
			return true
		}
	}
	return false
}

func includeDirs(entry *CompileEntry) []string {
	var dirs []string
	args := entry.Arguments
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-I" || a == "-iquote" || a == "-isystem":
			if i+1 < len(args) {
				dirs = append(dirs, args[i+1])
				i++
			}
		case strings.HasPrefix(a, "-I") && len(a) > 2:
			dirs = append(dirs, a[2:])
		case strings.HasPrefix(a, "-iquote") && len(a) > 7:
			dirs = append(dirs, a[7:])
		case strings.HasPrefix(a, "-isystem") && len(a) > 8:
			dirs = append(dirs, a[8:])
		}
	}
	return dirs
}

// extractPrefix returns the first beforeLine lines of path, closing any open
// #if/#ifdef/#ifndef directives (such as an umbrella header's include guard)
// so the prefix can be compiled cleanly via -include.
func extractPrefix(path string, beforeLine int) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	if beforeLine > len(lines) {
		beforeLine = len(lines)
	}

	var b strings.Builder
	condDepth := 0
	inBlockComment := false
	for i := 0; i < beforeLine; i++ {
		line := lines[i]
		cleaned, nextBlock := stripLineComments(line, inBlockComment)
		inBlockComment = nextBlock
		trimmed := strings.TrimSpace(cleaned)
		if strings.HasPrefix(trimmed, "#") {
			dir := strings.TrimSpace(trimmed[1:])
			if hasDirective(dir, "pragma") && strings.TrimSpace(strings.TrimPrefix(dir, "pragma")) == "once" {
				continue
			}
			switch {
			case hasDirective(dir, "if"), hasDirective(dir, "ifdef"), hasDirective(dir, "ifndef"):
				condDepth++
			case hasDirective(dir, "endif"):
				if condDepth > 0 {
					condDepth--
				}
			}
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if inBlockComment {
		b.WriteString("*/\n")
	}
	for i := 0; i < condDepth; i++ {
		b.WriteString("#endif\n")
	}
	return b.String(), nil
}

func buildHeaderArgs(tu *CompileEntry, quoteDirs []string) []string {
	var out []string
	args := tu.Arguments
	hasX := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-c":
			continue
		case a == "-o":
			i++ // skip output path
			continue
		case strings.HasPrefix(a, "-o") && len(a) > 2:
			continue
		case a == "-x":
			hasX = true
			out = append(out, "-x")
			if i+1 < len(args) {
				out = append(out, headerLanguage(args[i+1]))
				i++
			}
			continue
		case strings.HasPrefix(a, "-x") && len(a) > 2:
			hasX = true
			out = append(out, "-x", headerLanguage(a[2:]))
			continue
		}
		// Drop the original TU source file path.
		cleaned := a
		if !filepath.IsAbs(cleaned) && tu.Directory != "" && !strings.HasPrefix(cleaned, "-") {
			cleaned = filepath.Join(tu.Directory, cleaned)
		}
		if filepath.Clean(cleaned) == tu.File {
			continue
		}
		out = append(out, a)
	}
	if !hasX {
		out = append(out, "-x", "c++-header")
	}
	for _, d := range quoteDirs {
		out = append(out, "-iquote", d)
	}
	return out
}

func headerLanguage(lang string) string {
	switch lang {
	case "c", "c-header":
		return "c-header"
	default:
		return "c++-header"
	}
}

func hasDirective(afterHash, name string) bool {
	if !strings.HasPrefix(afterHash, name) {
		return false
	}
	if len(afterHash) == len(name) {
		return true
	}
	c := afterHash[len(name)]
	return c == ' ' || c == '\t' || c == '(' || c == '"' || c == '<'
}

// stripLineComments removes // and /* ... */ comments from a single line while
// tracking whether a block comment continues onto the next line.
func stripLineComments(line string, inBlock bool) (string, bool) {
	var b strings.Builder
	b.Grow(len(line))
	inString := false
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
		if inString {
			b.WriteByte(line[i])
			if line[i] == '\\' && i+1 < len(line) {
				b.WriteByte(line[i+1])
				i += 2
				continue
			}
			if line[i] == '"' {
				inString = false
			}
			i++
			continue
		}
		if line[i] == '"' {
			inString = true
			b.WriteByte(line[i])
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
		b.WriteByte(line[i])
		i++
	}
	return b.String(), inBlock
}

// splitCommand splits a compile_commands.json "command" string respecting
// single/double quotes and backslash escapes.
func splitCommand(cmd string) []string {
	var args []string
	var cur strings.Builder
	inToken := false
	var quote byte
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			} else if quote == '"' && c == '\\' && i+1 < len(cmd) {
				i++
				cur.WriteByte(cmd[i])
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			inToken = true
		case '\\':
			if i+1 < len(cmd) {
				i++
				cur.WriteByte(cmd[i])
				inToken = true
			}
		case ' ', '\t', '\r', '\n':
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args
}
