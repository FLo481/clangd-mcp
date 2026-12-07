// Package daemon serves clangd tool queries over a local Unix domain socket
// so short-lived CLI invocations can reuse a warm clangd process.
package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ToolError represents an application-level error returned by a tool on a
// healthy daemon (as opposed to a transport failure reaching the daemon).
type ToolError struct {
	Message string
}

func (e *ToolError) Error() string { return e.Message }

// Caller executes a named tool with JSON-encoded arguments.
type Caller interface {
	Call(ctx context.Context, tool string, args json.RawMessage) (string, error)
}

// Health describes a running daemon.
type Health struct {
	OK        bool   `json:"ok"`
	PID       int    `json:"pid"`
	Workspace string `json:"workspace"`
	CDBDir    string `json:"cdb_dir"`
}

type callRequest struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args,omitempty"`
}

type callResponse struct {
	Text  string `json:"text,omitempty"`
	Error string `json:"error,omitempty"`
}

// DefaultSocketPath returns a deterministic per-user Unix socket path for a
// (compile-commands-dir, workspace) pair.
func DefaultSocketPath(cdbDir, workspace string) string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir != "" {
		dir = filepath.Join(dir, "clangd-mcp")
	} else {
		dir = filepath.Join(os.TempDir(), fmt.Sprintf("clangd-mcp-%d", os.Getuid()))
	}
	sum := sha256.Sum256([]byte(cdbDir + "\x00" + workspace))
	return filepath.Join(dir, hex.EncodeToString(sum[:8])+".sock")
}

// LogPath returns the daemon log file path paired with socketPath.
func LogPath(socketPath string) string {
	return strings.TrimSuffix(socketPath, ".sock") + ".log"
}

// Serve listens on socketPath and serves tool calls until ctx is canceled,
// /shutdown is requested, or exited is closed.
func Serve(ctx context.Context, socketPath string, caller Caller, cdbDir, workspace string, exited <-chan struct{}) error {
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		return err
	}

	// Refuse to steal a live socket; remove stale socket files left by a crash.
	if conn, err := net.DialTimeout("unix", socketPath, 500*time.Millisecond); err == nil {
		_ = conn.Close()
		return fmt.Errorf("daemon already listening on %s", socketPath)
	}
	if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return err
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		_ = ln.Close()
		return err
	}

	shutdownCh := make(chan struct{})
	var shutdownOnce sync.Once
	triggerShutdown := func() { shutdownOnce.Do(func() { close(shutdownCh) }) }

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, Health{
			OK:        true,
			PID:       os.Getpid(),
			Workspace: workspace,
			CDBDir:    cdbDir,
		})
	})
	mux.HandleFunc("POST /call", func(w http.ResponseWriter, r *http.Request) {
		var req callRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, callResponse{Error: "invalid request: " + err.Error()})
			return
		}
		text, err := caller.Call(r.Context(), req.Tool, req.Args)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, callResponse{Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, callResponse{Text: text})
	})
	mux.HandleFunc("POST /shutdown", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		triggerShutdown()
	})

	srv := &http.Server{Handler: mux}
	serveErr := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
		close(serveErr)
	}()

	var exitErr error
	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	case <-shutdownCh:
	case <-exited:
		exitErr = errors.New("clangd process exited")
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	<-serveErr
	return exitErr
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Client talks to a clangd-mcp daemon over a Unix domain socket.
type Client struct {
	socketPath string
	http       *http.Client
}

// NewClient creates a Client targeting socketPath.
func NewClient(socketPath string) *Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
	}
	return &Client{
		socketPath: socketPath,
		http:       &http.Client{Transport: transport},
	}
}

// Ping checks whether the daemon is reachable and returns its metadata.
func (c *Client) Ping(ctx context.Context) (Health, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/health", nil)
	if err != nil {
		return Health{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Health{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Health{}, fmt.Errorf("daemon health check returned %s", resp.Status)
	}
	var h Health
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return Health{}, err
	}
	return h, nil
}

// Call invokes a tool on the daemon and returns its formatted text output.
func (c *Client) Call(ctx context.Context, tool string, args any) (string, error) {
	var rawArgs json.RawMessage
	if args != nil {
		b, err := json.Marshal(args)
		if err != nil {
			return "", err
		}
		rawArgs = b
	}
	body, err := json.Marshal(callRequest{Tool: tool, Args: rawArgs})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/call", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var out callResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("decoding daemon response (%s): %w", resp.Status, err)
	}
	if out.Error != "" {
		return "", &ToolError{Message: out.Error}
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("daemon returned %s", resp.Status)
	}
	return out.Text, nil
}

// Stop requests graceful daemon shutdown and waits until the socket closes.
// It returns stopped=false, err=nil when no daemon is running.
func (c *Client) Stop(ctx context.Context) (stopped bool, err error) {
	if _, err := c.Ping(ctx); err != nil {
		return false, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/shutdown", nil)
	if err != nil {
		return false, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pingCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		_, err := c.Ping(pingCtx)
		cancel()
		if err != nil {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return false, fmt.Errorf("daemon on %s did not shut down within 5s", c.socketPath)
}

// EnsureRunning verifies a daemon is listening on socketPath, spawning exe with
// daemonArgs in the background if needed.
func EnsureRunning(ctx context.Context, socketPath, exe string, daemonArgs []string, timeout time.Duration) error {
	client := NewClient(socketPath)
	pingCtx, cancel := context.WithTimeout(ctx, time.Second)
	_, err := client.Ping(pingCtx)
	cancel()
	if err == nil {
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		return err
	}
	unlock, err := acquireLock(socketPath + ".lock")
	if err != nil {
		return fmt.Errorf("locking daemon startup: %w", err)
	}
	defer unlock()

	// Another caller may have started the daemon while we waited for the lock.
	pingCtx, cancel = context.WithTimeout(ctx, time.Second)
	_, err = client.Ping(pingCtx)
	cancel()
	if err == nil {
		return nil
	}

	logPath := LogPath(socketPath)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("opening daemon log %s: %w", logPath, err)
	}

	cmd := exec.Command(exe, daemonArgs...)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = detachAttr()
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return fmt.Errorf("starting daemon: %w", err)
	}
	_ = logFile.Close()

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-exited:
			detail := readTail(logPath, 2048)
			if detail != "" {
				return fmt.Errorf("daemon exited during startup (%v):\n%s", err, detail)
			}
			return fmt.Errorf("daemon exited during startup: %v", err)
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		pingCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		_, err := client.Ping(pingCtx)
		cancel()
		if err == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	detail := readTail(logPath, 2048)
	if detail != "" {
		return fmt.Errorf("daemon did not become ready within %v:\n%s", timeout, detail)
	}
	return fmt.Errorf("daemon did not become ready within %v (log: %s)", timeout, logPath)
}

func readTail(path string, maxBytes int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(data) > maxBytes {
		data = data[len(data)-maxBytes:]
	}
	return strings.TrimSpace(string(data))
}
