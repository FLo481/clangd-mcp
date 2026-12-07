// Package tools registers the MCP tools that wrap clangd queries.
package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

var windowsPath = regexp.MustCompile(`^([A-Za-z]):[\\/]`)

// Workspace maps tool input paths to the paths clangd knows and back.
type Workspace struct {
	Root string
}

// Resolve accepts workspace-relative, absolute, and (under WSL) Windows paths
// and returns the existing absolute path in the spelling used by the workspace.
func (w Workspace) Resolve(input string) (string, error) {
	p := strings.TrimSpace(input)
	if p == "" {
		return "", errors.New("file must not be empty")
	}
	p = LocalPath(p)
	if !filepath.IsAbs(p) {
		p = filepath.Join(w.Root, p)
	}
	p = w.canonical(filepath.Clean(p))
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("file not found: %s", input)
	}
	return p, nil
}

// LocalPath maps Windows paths from clients running on the Windows host to
// their WSL mount.
func LocalPath(p string) string {
	if runtime.GOOS == "windows" {
		return p
	}
	if m := windowsPath.FindStringSubmatch(p); m != nil {
		p = "/mnt/" + strings.ToLower(m[1]) + "/" + p[3:]
	}
	return strings.ReplaceAll(p, `\`, "/")
}

// canonical rewrites a case-insensitive match of the root prefix to the root's
// own spelling. Windows drives are case-insensitive, but clangd keys its index
// by the exact path from compile_commands.json.
func (w Workspace) canonical(p string) string {
	n := len(w.Root)
	if len(p) >= n && strings.EqualFold(p[:n], w.Root) && (len(p) == n || p[n] == filepath.Separator) {
		return w.Root + p[n:]
	}
	return p
}

// Display returns path relative to the workspace root when it lies inside it.
func (w Workspace) Display(path string) string {
	if rel, ok := strings.CutPrefix(path, w.Root+string(filepath.Separator)); ok {
		return rel
	}
	return path
}
