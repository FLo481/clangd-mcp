package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeCaller struct {
	fn func(ctx context.Context, tool string, args json.RawMessage) (string, error)
}

func (f fakeCaller) Call(ctx context.Context, tool string, args json.RawMessage) (string, error) {
	return f.fn(ctx, tool, args)
}

func TestServeCallAndStop(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "test.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	caller := fakeCaller{fn: func(_ context.Context, tool string, args json.RawMessage) (string, error) {
		switch tool {
		case "echo":
			return "got:" + string(args), nil
		case "fail":
			return "", errors.New("boom")
		default:
			return "", errors.New("unknown tool")
		}
	}}

	exited := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, sock, caller, "/cdb", "/ws", exited)
	}()

	client := NewClient(sock)
	waitHealthy(t, client)

	h, err := client.Ping(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !h.OK || h.Workspace != "/ws" || h.CDBDir != "/cdb" {
		t.Fatalf("unexpected health: %+v", h)
	}

	got, err := client.Call(ctx, "echo", map[string]string{"symbol": "Foo"})
	if err != nil {
		t.Fatal(err)
	}
	if got != `got:{"symbol":"Foo"}` {
		t.Fatalf("got %q", got)
	}

	_, err = client.Call(ctx, "fail", nil)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected boom error, got %v", err)
	}
	var toolErr *ToolError
	if !errors.As(err, &toolErr) {
		t.Fatalf("expected *ToolError, got %T", err)
	}

	// Second daemon on same live socket must fail cleanly.
	if err := Serve(ctx, sock, caller, "/cdb", "/ws", exited); err == nil {
		t.Fatal("expected error when starting second daemon on live socket")
	}

	stopped, err := client.Stop(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !stopped {
		t.Fatal("expected stopped=true")
	}
	if err := <-done; err != nil {
		t.Fatalf("Serve returned error: %v", err)
	}

	// Stopping when not running is a clean no-op.
	stopped, err = client.Stop(ctx)
	if err != nil || stopped {
		t.Fatalf("Stop on stopped daemon: stopped=%v err=%v", stopped, err)
	}
}

func TestServeRemovesStaleSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "stale.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	// Create a stale socket file without unlinking it.
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	_ = ln.Close()
	if _, err := os.Stat(sock); err != nil {
		t.Fatalf("expected stale socket file to exist: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, sock, fakeCaller{fn: func(_ context.Context, _ string, _ json.RawMessage) (string, error) {
			return "ok", nil
		}}, "/cdb", "/ws", make(chan struct{}))
	}()

	client := NewClient(sock)
	waitHealthy(t, client)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestServeExitsWhenClangdDies(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "die.sock")
	exited := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Serve(context.Background(), sock, fakeCaller{fn: func(_ context.Context, _ string, _ json.RawMessage) (string, error) {
			return "ok", nil
		}}, "/cdb", "/ws", exited)
	}()

	waitHealthy(t, NewClient(sock))
	close(exited)
	err := <-done
	if err == nil || !strings.Contains(err.Error(), "clangd process exited") {
		t.Fatalf("expected clangd exited error, got %v", err)
	}
}

func TestDefaultSocketPathDeterministic(t *testing.T) {
	a := DefaultSocketPath("/build/clangd/753_COR", "/mnt/c/Users/I566688/git/sum")
	b := DefaultSocketPath("/build/clangd/753_COR", "/mnt/c/Users/I566688/git/sum")
	c := DefaultSocketPath("/build/clangd/754_COR", "/mnt/c/Users/I566688/git/sum")
	if a != b {
		t.Fatalf("non-deterministic socket path: %q vs %q", a, b)
	}
	if a == c {
		t.Fatalf("different CDBs collided on %q", a)
	}
	if !strings.HasSuffix(a, ".sock") {
		t.Fatalf("expected .sock suffix: %q", a)
	}
}

func waitHealthy(t *testing.T, client *Client) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		_, err := client.Ping(ctx)
		cancel()
		if err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("daemon did not become healthy")
}
