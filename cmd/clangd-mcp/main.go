// Command clangd-mcp exposes clangd's semantic C/C++ navigation either as an
// MCP server over stdio (default, no subcommand) or as a CLI backed by a
// persistent Unix-socket daemon.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"clangd-mcp/internal/daemon"
	"clangd-mcp/internal/lsp"
	"clangd-mcp/internal/tools"
)

const version = "0.2.0"

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, " ") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

type config struct {
	clangd     string
	cdbDir     string
	workspace  string
	clangdArgs []string
	socket     string
	useDaemon  bool
}

func main() {
	log.SetFlags(0)
	log.SetPrefix("clangd-mcp: ")

	var cfg config
	var clangdArgs stringList
	flag.StringVar(&cfg.clangd, "clangd", envOr("CLANGD_MCP_CLANGD", "clangd"), "clangd executable (env: CLANGD_MCP_CLANGD)")
	flag.StringVar(&cfg.cdbDir, "compile-commands-dir", os.Getenv("CLANGD_MCP_CDB"), "directory containing compile_commands.json (required; env: CLANGD_MCP_CDB)")
	flag.StringVar(&cfg.workspace, "workspace", envOr("CLANGD_MCP_WORKSPACE", "."), "source root that relative paths refer to (env: CLANGD_MCP_WORKSPACE)")
	flag.Var(&clangdArgs, "clangd-arg", "extra clangd argument, repeatable (e.g. -clangd-arg=--enable-config=0; env: CLANGD_MCP_CLANGD_ARGS)")
	flag.StringVar(&cfg.socket, "socket", os.Getenv("CLANGD_MCP_SOCKET"), "Unix socket path for daemon/CLI mode (env: CLANGD_MCP_SOCKET)")
	flag.BoolVar(&cfg.useDaemon, "use-daemon", envBool("CLANGD_MCP_USE_DAEMON"), "in MCP mode, share the persistent Unix-socket daemon instead of spawning a dedicated clangd (env: CLANGD_MCP_USE_DAEMON)")
	flag.Usage = printUsage
	flag.Parse()

	if len(clangdArgs) > 0 {
		cfg.clangdArgs = clangdArgs
	} else if envArgs := strings.Fields(os.Getenv("CLANGD_MCP_CLANGD_ARGS")); len(envArgs) > 0 {
		cfg.clangdArgs = envArgs
	}

	args := flag.Args()
	var err error
	if len(args) == 0 {
		err = runMCP(cfg)
	} else {
		err = runSubcommand(cfg, args[0], args[1:])
	}
	if err != nil {
		log.Fatal(err)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envBool(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func resolveConfig(cfg config) (resolved config, cdb *lsp.CompileDB, socketPath string, err error) {
	resolved = cfg
	if resolved.cdbDir == "" {
		return resolved, nil, "", errors.New("-compile-commands-dir is required")
	}
	resolved.cdbDir, err = filepath.Abs(tools.LocalPath(resolved.cdbDir))
	if err != nil {
		return resolved, nil, "", err
	}
	if resolved.workspace == "" {
		resolved.workspace = "."
	}
	resolved.workspace, err = filepath.Abs(tools.LocalPath(resolved.workspace))
	if err != nil {
		return resolved, nil, "", err
	}
	cdb, err = lsp.LoadCompileDB(filepath.Join(resolved.cdbDir, "compile_commands.json"))
	if err != nil {
		return resolved, nil, "", err
	}
	resolved.workspace = canonicalizeWorkspace(resolved.workspace, cdb.Seed())

	if resolved.socket != "" {
		socketPath, err = filepath.Abs(resolved.socket)
		if err != nil {
			return resolved, nil, "", err
		}
	} else {
		socketPath = daemon.DefaultSocketPath(resolved.cdbDir, resolved.workspace)
	}
	return resolved, cdb, socketPath, nil
}

// canonicalizeWorkspace aligns the workspace prefix casing with the paths
// recorded in compile_commands.json (e.g. /mnt/c/Users/i566688 vs I566688) so
// clangd index lookups and socket hashing agree regardless of caller casing.
func canonicalizeWorkspace(workspace, sampleFile string) string {
	n := len(workspace)
	if len(sampleFile) >= n && strings.EqualFold(sampleFile[:n], workspace) &&
		(len(sampleFile) == n || sampleFile[n] == filepath.Separator) {
		return sampleFile[:n]
	}
	return workspace
}

func startClangd(ctx context.Context, cfg config, cdb *lsp.CompileDB) (*lsp.Client, error) {
	args := []string{"--compile-commands-dir=" + cfg.cdbDir}
	if !hasFlag(cfg.clangdArgs, "--log") {
		args = append(args, "--log=error")
	}
	args = append(args, cfg.clangdArgs...)

	client, err := lsp.Start(ctx, lsp.Options{Command: cfg.clangd, Args: args, RootDir: cfg.workspace, Stderr: os.Stderr, CDB: cdb})
	if err != nil {
		return nil, err
	}

	// clangd loads the compilation database and starts background indexing
	// only once a document is opened.
	if seed := cdb.Seed(); seed != "" {
		if _, err := client.Open(seed); err != nil {
			log.Printf("opening %s: %v", seed, err)
		}
	}
	return client, nil
}

func runMCP(cfg config) error {
	cfg, cdb, socketPath, err := resolveConfig(cfg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	server := mcp.NewServer(&mcp.Implementation{Name: "clangd-mcp", Version: version}, nil)

	if cfg.useDaemon {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		proxy := &daemonProxy{
			socketPath: socketPath,
			exe:        exe,
			daemonArgs: cfg.daemonArgs(socketPath),
			client:     daemon.NewClient(socketPath),
		}
		if err := daemon.EnsureRunning(ctx, proxy.socketPath, proxy.exe, proxy.daemonArgs, 30*time.Second); err != nil {
			return err
		}
		tools.RegisterCaller(server, proxy)
		log.Printf("connected to shared daemon %s; workspace %s; compilation database %s", socketPath, cfg.workspace, cfg.cdbDir)
		return server.Run(ctx, &mcp.StdioTransport{})
	}

	managed, err := newManagedService(ctx, cfg, cdb)
	if err != nil {
		return err
	}
	defer managed.Close()

	tools.RegisterCaller(server, managed)
	log.Printf("%s; workspace %s; compilation database %s", managed.ServerInfo(), cfg.workspace, cfg.cdbDir)
	return server.Run(ctx, &mcp.StdioTransport{})
}

// managedService wraps a standalone clangd client and transparently restarts it
// if clangd crashes mid-session.
type managedService struct {
	cfg     config
	cdbPath string

	mu     sync.Mutex
	client *lsp.Client
	svc    *tools.Service
	closed bool
}

func newManagedService(ctx context.Context, cfg config, cdb *lsp.CompileDB) (*managedService, error) {
	client, err := startClangd(ctx, cfg, cdb)
	if err != nil {
		return nil, err
	}
	return &managedService{
		cfg:     cfg,
		cdbPath: filepath.Join(cfg.cdbDir, "compile_commands.json"),
		client:  client,
		svc:     tools.NewService(client, tools.Workspace{Root: cfg.workspace}, cfg.cdbDir),
	}, nil
}

func (m *managedService) ServerInfo() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.client == nil {
		return ""
	}
	return m.client.ServerInfo()
}

func (m *managedService) Close() {
	m.mu.Lock()
	m.closed = true
	client := m.client
	m.client = nil
	m.svc = nil
	m.mu.Unlock()
	if client != nil {
		client.Close()
	}
}

func (m *managedService) ensureService(ctx context.Context) (*tools.Service, *lsp.Client, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, nil, lsp.ErrClosed
	}
	if m.client != nil {
		select {
		case <-m.client.Done():
			m.client.Close()
			m.client = nil
			m.svc = nil
		default:
			return m.svc, m.client, nil
		}
	}

	log.Printf("clangd exited unexpectedly; restarting...")
	cdb, err := lsp.LoadCompileDB(m.cdbPath)
	if err != nil {
		return nil, nil, fmt.Errorf("reloading compilation database: %w", err)
	}
	client, err := startClangd(ctx, m.cfg, cdb)
	if err != nil {
		return nil, nil, fmt.Errorf("restarting clangd: %w", err)
	}
	m.client = client
	m.svc = tools.NewService(client, tools.Workspace{Root: m.cfg.workspace}, m.cfg.cdbDir)
	return m.svc, m.client, nil
}

func (m *managedService) Call(ctx context.Context, tool string, raw json.RawMessage) (string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		svc, client, err := m.ensureService(ctx)
		if err != nil {
			return "", err
		}
		text, err := svc.Call(ctx, tool, raw)
		if err == nil {
			return text, nil
		}
		if attempt == 1 || ctx.Err() != nil || !errors.Is(err, lsp.ErrClosed) {
			return "", err
		}
		m.invalidate(client)
	}
	return "", lsp.ErrClosed
}

func (m *managedService) invalidate(failed *lsp.Client) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.client == failed && failed != nil {
		m.client = nil
		m.svc = nil
		go failed.Close()
	}
}

// daemonProxy forwards MCP tool calls to a shared Unix-socket daemon,
// restarting the daemon transparently if it dies between or during calls.
type daemonProxy struct {
	socketPath string
	exe        string
	daemonArgs []string
	client     *daemon.Client
}

func (p *daemonProxy) Call(ctx context.Context, tool string, raw json.RawMessage) (string, error) {
	var args any
	if len(raw) > 0 {
		args = raw
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if err := daemon.EnsureRunning(ctx, p.socketPath, p.exe, p.daemonArgs, 30*time.Second); err != nil {
			return "", err
		}
		text, err := p.client.Call(ctx, tool, args)
		if err == nil {
			return text, nil
		}
		lastErr = err
		var toolErr *daemon.ToolError
		if errors.As(err, &toolErr) || ctx.Err() != nil || attempt == 1 {
			return "", err
		}
		log.Printf("daemon call failed (%v); restarting daemon and retrying", err)
	}
	return "", lastErr
}

func runDaemon(cfg config) error {
	cfg, cdb, socketPath, err := resolveConfig(cfg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client, err := startClangd(ctx, cfg, cdb)
	if err != nil {
		return err
	}
	defer client.Close()

	svc := tools.NewService(client, tools.Workspace{Root: cfg.workspace}, cfg.cdbDir)
	log.Printf("daemon listening on %s (%s; workspace %s; compilation database %s)", socketPath, client.ServerInfo(), cfg.workspace, cfg.cdbDir)
	return daemon.Serve(ctx, socketPath, svc, cfg.cdbDir, cfg.workspace, client.Done())
}

func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == name || strings.HasPrefix(a, name+"=") {
			return true
		}
	}
	return false
}
