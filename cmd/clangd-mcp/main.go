// Command clangd-mcp exposes clangd's semantic C/C++ navigation either as an
// MCP server over stdio (default, no subcommand) or as a CLI backed by a
// persistent Unix-socket daemon.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"clangd-mcp/internal/daemon"
	"clangd-mcp/internal/lsp"
	"clangd-mcp/internal/tools"
)

const version = "0.1.0"

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, " ") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

type config struct {
	clangd     string
	cdbDir     string
	workspace  string
	clangdArgs []string
	socket     string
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
	cfg, cdb, _, err := resolveConfig(cfg)
	if err != nil {
		return err
	}

	ctx := context.Background()
	client, err := startClangd(ctx, cfg, cdb)
	if err != nil {
		return err
	}
	defer client.Close()

	server := mcp.NewServer(&mcp.Implementation{Name: "clangd-mcp", Version: version}, nil)
	tools.Register(server, client, tools.Workspace{Root: cfg.workspace}, cfg.cdbDir)

	log.Printf("%s; workspace %s; compilation database %s", client.ServerInfo(), cfg.workspace, cfg.cdbDir)
	return server.Run(ctx, &mcp.StdioTransport{})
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
