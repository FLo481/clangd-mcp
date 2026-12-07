package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"clangd-mcp/internal/daemon"
	"clangd-mcp/internal/tools"
)

func printUsage() {
	out := flag.CommandLine.Output()
	fmt.Fprintf(out, `Usage:
  clangd-mcp [global flags]                           Run as MCP server over stdio
  clangd-mcp [global flags] <command> [command flags] Run via persistent Unix-socket daemon

Global flags:
`)
	flag.PrintDefaults()
	fmt.Fprintf(out, `
Commands:
  daemon                Run the Unix-socket daemon in the foreground
  stop                  Stop the running daemon for this workspace/CDB
  status                Show clangd version, workspace, CDB, and index progress (alias: clangd_status)
  find_symbol           Search symbols by fuzzy name (-query, -limit)
  get_definition        Find declaration and definition (-symbol / -file -line [-column|-symbol])
  get_type_definition   Find the definition of a symbol's type (-symbol / -file -line [-column|-symbol])
  find_references       Find all references (-symbol / -file -line ..., -include-declaration, -limit)
  get_callers           Show incoming call tree (-symbol / -file -line ..., -depth)
  get_callees           Show outgoing call tree (-symbol / -file -line ..., -depth)
  find_implementations  Find virtual overrides or subclasses (-symbol / -file -line ...)
  get_type_hierarchy    Show base and derived classes (-symbol / -file -line ..., -depth)
  get_hover             Show type, signature, doc comment, or macro expansion (-symbol / -file -line ...)
  list_file_symbols     List symbols in a file (-file)
  get_diagnostics       Show compiler errors and warnings in a file (-file, -severity, -refresh)
  switch_header_source  Find the counterpart header or source file (-file)
`)
}

func (c config) daemonArgs(socketPath string) []string {
	args := []string{
		"-clangd", c.clangd,
		"-compile-commands-dir", c.cdbDir,
		"-workspace", c.workspace,
		"-socket", socketPath,
	}
	for _, a := range c.clangdArgs {
		args = append(args, "-clangd-arg="+a)
	}
	return append(args, "daemon")
}

func runSubcommand(cfg config, cmd string, args []string) error {
	switch cmd {
	case "help", "-h", "--help":
		printUsage()
		return nil
	case "daemon":
		if len(args) > 0 {
			return fmt.Errorf("daemon takes no arguments (unexpected: %s)", strings.Join(args, " "))
		}
		return runDaemon(cfg)
	case "stop":
		if len(args) > 0 {
			return fmt.Errorf("stop takes no arguments (unexpected: %s)", strings.Join(args, " "))
		}
		return runStop(cfg)
	}

	toolName, toolArgs, err := parseToolCall(cmd, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	cfg, _, socketPath, err := resolveConfig(cfg)
	if err != nil {
		return err
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}

	ctx := context.Background()
	if err := daemon.EnsureRunning(ctx, socketPath, exe, cfg.daemonArgs(socketPath), 30*time.Second); err != nil {
		return err
	}

	text, err := daemon.NewClient(socketPath).Call(ctx, toolName, toolArgs)
	if err != nil {
		return err
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	_, err = fmt.Print(text)
	return err
}

func runStop(cfg config) error {
	var socketPath string
	if cfg.socket != "" {
		var err error
		socketPath, err = filepath.Abs(cfg.socket)
		if err != nil {
			return err
		}
	} else {
		var err error
		_, _, socketPath, err = resolveConfig(cfg)
		if err != nil {
			return err
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stopped, err := daemon.NewClient(socketPath).Stop(ctx)
	if err != nil {
		return err
	}
	if stopped {
		fmt.Printf("stopped daemon (%s)\n", socketPath)
	} else {
		fmt.Printf("daemon not running (%s)\n", socketPath)
	}
	return nil
}

func parseToolCall(cmd string, args []string) (tool string, payload any, err error) {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)

	var target tools.Target
	addTargetFlags := func() {
		fs.StringVar(&target.Symbol, "symbol", "", "symbol name, plain or qualified")
		fs.StringVar(&target.File, "file", "", "file path (workspace-relative, WSL, or Windows path)")
		fs.IntVar(&target.Line, "line", 0, "1-based line in file")
		fs.IntVar(&target.Column, "column", 0, "1-based column of the symbol on line")
	}

	switch cmd {
	case "status", "clangd_status":
		if err := fs.Parse(args); err != nil {
			return "", nil, err
		}
		if fs.NArg() > 0 {
			return "", nil, unexpectedArgs(cmd, fs.Args())
		}
		return "clangd_status", nil, nil

	case "find_symbol":
		var in tools.FindSymbolIn
		fs.StringVar(&in.Query, "query", "", "fuzzy symbol name")
		fs.IntVar(&in.Limit, "limit", 0, "maximum number of results")
		if err := fs.Parse(args); err != nil {
			return "", nil, err
		}
		if err := consumeOptionalPositional(cmd, fs.Args(), &in.Query); err != nil {
			return "", nil, err
		}
		if strings.TrimSpace(in.Query) == "" {
			return "", nil, errors.New("find_symbol requires -query <pattern>")
		}
		return "find_symbol", in, nil

	case "get_definition", "get_type_definition", "find_implementations", "get_hover":
		addTargetFlags()
		if err := fs.Parse(args); err != nil {
			return "", nil, err
		}
		if err := consumeTargetPositional(cmd, fs.Args(), &target); err != nil {
			return "", nil, err
		}
		return cmd, target, nil

	case "find_references":
		var in tools.ReferencesIn
		addTargetFlags()
		fs.BoolVar(&in.IncludeDeclaration, "include-declaration", false, "also list declarations and the definition")
		fs.IntVar(&in.Limit, "limit", 0, "maximum number of references")
		if err := fs.Parse(args); err != nil {
			return "", nil, err
		}
		if err := consumeTargetPositional(cmd, fs.Args(), &target); err != nil {
			return "", nil, err
		}
		in.Target = target
		return "find_references", in, nil

	case "get_callers", "get_callees", "get_type_hierarchy":
		var in tools.HierarchyIn
		addTargetFlags()
		fs.IntVar(&in.Depth, "depth", 0, "levels to expand (1-5)")
		if err := fs.Parse(args); err != nil {
			return "", nil, err
		}
		if err := consumeTargetPositional(cmd, fs.Args(), &target); err != nil {
			return "", nil, err
		}
		in.Target = target
		return cmd, in, nil

	case "list_file_symbols", "switch_header_source":
		var in tools.FileIn
		fs.StringVar(&in.File, "file", "", "file path (workspace-relative, WSL, or Windows path)")
		if err := fs.Parse(args); err != nil {
			return "", nil, err
		}
		if err := consumeOptionalPositional(cmd, fs.Args(), &in.File); err != nil {
			return "", nil, err
		}
		if strings.TrimSpace(in.File) == "" {
			return "", nil, fmt.Errorf("%s requires -file <path>", cmd)
		}
		return cmd, in, nil

	case "get_diagnostics":
		var in tools.DiagnosticsIn
		fs.StringVar(&in.File, "file", "", "file path (workspace-relative, WSL, or Windows path)")
		fs.StringVar(&in.Severity, "severity", "", "minimum severity: error, warning, info, or hint")
		fs.BoolVar(&in.Refresh, "refresh", false, "force clangd to re-parse the file and its headers from disk")
		if err := fs.Parse(args); err != nil {
			return "", nil, err
		}
		if err := consumeOptionalPositional(cmd, fs.Args(), &in.File); err != nil {
			return "", nil, err
		}
		if strings.TrimSpace(in.File) == "" {
			return "", nil, errors.New("get_diagnostics requires -file <path>")
		}
		return "get_diagnostics", in, nil

	default:
		return "", nil, fmt.Errorf("unknown command %q (run with 'help' for usage)", cmd)
	}
}

func consumeOptionalPositional(cmd string, rest []string, dst *string) error {
	if len(rest) == 0 {
		return nil
	}
	if *dst == "" && len(rest) == 1 && !strings.HasPrefix(rest[0], "-") {
		*dst = rest[0]
		return nil
	}
	return unexpectedArgs(cmd, rest)
}

func consumeTargetPositional(cmd string, rest []string, t *tools.Target) error {
	if len(rest) == 0 {
		return nil
	}
	if t.Symbol == "" && t.File == "" && len(rest) == 1 && !strings.HasPrefix(rest[0], "-") {
		t.Symbol = rest[0]
		return nil
	}
	return unexpectedArgs(cmd, rest)
}

func unexpectedArgs(cmd string, rest []string) error {
	return fmt.Errorf("%s: unexpected arguments %q (put flags before any positional argument)", cmd, strings.Join(rest, " "))
}
