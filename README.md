# clangd-mcp

A Go [Model Context Protocol (MCP)](https://modelcontextprotocol.io/) server and CLI that gives AI coding agents (Antigravity, Claude Code, Cursor, VS Code / GitHub Copilot) compiler-accurate C/C++ navigation and diagnostics by driving [clangd](https://clangd.llvm.org/) over LSP.

## Highlights

- **Compiler-accurate code intelligence:** fuzzy symbol search, declaration/definition lookup (with virtual override filtering), type definitions, cross-file references, multi-depth incoming/outgoing call trees, virtual override & class hierarchy trees, hover/macro expansion, file outlines, header/source switching, and compiler diagnostics.
- **LLM-friendly targeting:** pass a plain or qualified symbol name (`myFunc`, `MyClass::doWork`), or `file + line + symbol` (without counting 0-based UTF-16 columns — comments and string literals are ignored).
- **Non-self-contained header support:** automatically discovers including translation units (including transitive umbrella headers) and synthesizes in-memory `-include` preambles so headers missing standalone `#include`s still parse with accurate types and line numbers.
- **Live disk sync & resilience:** re-syncs edited files and open headers via `didChange` / `workspace/didChangeWatchedFiles`, reloads `compile_commands.json` when it changes on disk, and automatically restarts `clangd` if it crashes mid-session.
- **Shared persistent daemon mode:** run `-use-daemon` in MCP mode (or use the CLI subcommands) so multiple agent sessions/subagents share one warm `clangd` process over a per-workspace Unix domain socket.

## Prerequisites

- **Go 1.25+** (for building from source)
- **clangd 17+** (tested up to clangd 23)
- A **`compile_commands.json`** compilation database:
  - **CMake:** `cmake -DCMAKE_EXPORT_COMPILE_COMMANDS=ON -B build`
  - **Make / Ninja / custom build:** [Bear](https://github.com/rizsotto/Bear) (`bear -- make`)

## Build & Install

```bash
git clone git@github.com:FLo481/clangd-mcp.git
cd clangd-mcp
go build -o ~/.local/bin/clangd-mcp ./cmd/clangd-mcp
```

## Tools

| Tool | Purpose |
|---|---|
| `clangd_status` | clangd version, workspace, compilation database, and background index progress |
| `find_symbol` | Fuzzy symbol search across the clangd index (`query`, `limit`) |
| `get_definition` | Declaration and definition sites, resolved by the compiler |
| `get_type_definition` | Definition of a symbol's type (variables, parameters, fields, `auto`) |
| `find_references` | All references across the codebase, grouped by file (`include_declaration`, `limit`) |
| `get_callers` | Incoming call tree up to `depth` 1–5 (includes virtual dispatch) |
| `get_callees` | Outgoing call tree up to `depth` 1–5 |
| `find_implementations` | Overrides of a virtual method or subclasses of a class |
| `get_type_hierarchy` | Base and derived class trees up to `depth` 1–5 |
| `get_hover` | Type, signature, doc comment, and macro expansion |
| `list_file_symbols` | Hierarchical symbol outline of a file with line numbers |
| `get_diagnostics` | Compiler errors, warnings, and hints for a file (`severity`, `refresh`) |
| `switch_header_source` | Corresponding header for a source file, or source file for a header |

Symbol tools accept either:
- `symbol` (plain or qualified, optionally narrowed by `file`), or
- a 1-based position: `file` + `line` + `column`, or `file` + `line` + `symbol`.

Paths may be workspace-relative, absolute POSIX paths, or Windows paths (mapped to `/mnt/<drive>/...` under WSL).

## Flags & Environment Variables

| Flag | Env var | Default | Meaning |
|---|---|---|---|
| `-compile-commands-dir` | `CLANGD_MCP_CDB` | *(required)* | Directory containing `compile_commands.json` |
| `-workspace` | `CLANGD_MCP_WORKSPACE` | `.` | Source root that relative paths refer to |
| `-clangd` | `CLANGD_MCP_CLANGD` | `clangd` | `clangd` executable path |
| `-clangd-arg` | `CLANGD_MCP_CLANGD_ARGS` | | Extra `clangd` argument, repeatable |
| `-socket` | `CLANGD_MCP_SOCKET` | `$XDG_RUNTIME_DIR/clangd-mcp/<hash>.sock` | Unix socket path for daemon/CLI mode |
| `-use-daemon` | `CLANGD_MCP_USE_DAEMON` | `false` | In MCP mode, share the persistent Unix-socket daemon instead of spawning a dedicated `clangd` |

Notes:
- `--log=error` is passed to `clangd` unless a `--log` flag is supplied via `-clangd-arg`.
- Pass `-clangd-arg=--enable-config=0` if the repo contains a `.clangd` file written for a different toolchain/platform.
- `clangd` builds its background index on first start and caches it in `<compile-commands-dir>/.cache/clangd/index`, so subsequent starts are fast. Use `clangd_status` to check progress.

## Client Configuration

### Antigravity

#### Project-scoped workspace plugin *(recommended)*

Create `.agents/plugins/clangd/plugin.json`:

```json
{
  "name": "clangd"
}
```

And `.agents/plugins/clangd/mcp_config.json`:

```json
{
  "mcpServers": {
    "clangd": {
      "command": "/home/<user>/.local/bin/clangd-mcp",
      "args": [
        "-compile-commands-dir", "/path/to/project/build",
        "-workspace", "/path/to/project",
        "-use-daemon"
      ]
    }
  }
}
```

Using `-use-daemon` lets multiple Antigravity sessions and subagents share a single warm `clangd` process instead of loading duplicate indexes into memory.

#### Global via `agy` CLI

```bash
agy mcp add clangd -- \
  /home/<user>/.local/bin/clangd-mcp \
  -compile-commands-dir /path/to/project/build \
  -workspace /path/to/project \
  -use-daemon
```

### Claude Code

Add to `.mcp.json` in the repo root (or `~/.claude.json`), or via CLI:

```bash
claude mcp add clangd -- \
  /home/<user>/.local/bin/clangd-mcp \
  -compile-commands-dir /path/to/project/build \
  -workspace /path/to/project \
  -use-daemon
```

### Cursor

Add to `.cursor/mcp.json` (workspace) or `~/.cursor/mcp.json` (global):

```json
{
  "mcpServers": {
    "clangd": {
      "command": "/home/<user>/.local/bin/clangd-mcp",
      "args": [
        "-compile-commands-dir", "/path/to/project/build",
        "-workspace", "/path/to/project",
        "-use-daemon"
      ]
    }
  }
}
```

### VS Code / GitHub Copilot

Add to `.vscode/mcp.json` (or user MCP configuration):

```json
{
  "servers": {
    "clangd": {
      "type": "stdio",
      "command": "/home/<user>/.local/bin/clangd-mcp",
      "args": [
        "-compile-commands-dir", "/path/to/project/build",
        "-workspace", "/path/to/project",
        "-use-daemon"
      ]
    }
  }
}
```

### Running from Windows with WSL 2

When the MCP client runs on Windows and `clangd` / `compile_commands.json` live in WSL 2, launch through `wsl.exe -e` using absolute paths:

```json
{
  "mcpServers": {
    "clangd": {
      "command": "wsl.exe",
      "args": [
        "-e", "/home/<wsl-user>/.local/bin/clangd-mcp",
        "-clangd", "/usr/bin/clangd",
        "-compile-commands-dir", "/path/to/build",
        "-workspace", "/mnt/c/Users/<user>/git/my-project",
        "-use-daemon"
      ]
    }
  }
}
```

## CLI & Shared Daemon Mode

Passing a subcommand invokes the same tools from your shell against a persistent background daemon keyed by `(compile-commands-dir, workspace)` (`0600` socket under `$XDG_RUNTIME_DIR/clangd-mcp/`). The daemon auto-starts on the first command and stays warm until stopped.

```bash
export CLANGD_MCP_CDB=/path/to/project/build
export CLANGD_MCP_WORKSPACE=/path/to/project

# Check status and background index progress
clangd-mcp status

# Navigate symbols, callers, types, diagnostics, and headers
clangd-mcp find_symbol -query MyClass:: -limit 20
clangd-mcp get_definition -file src/foo.cpp -line 42 -symbol doWork
clangd-mcp get_type_definition -file src/foo.cpp -line 42 -symbol result
clangd-mcp find_references -symbol MyClass::doWork -limit 50
clangd-mcp get_callers -symbol MyClass::doWork -depth 2
clangd-mcp get_diagnostics -file src/foo.cpp -severity warning
clangd-mcp switch_header_source src/foo.cpp

# Stop the background daemon (or run it in the foreground with 'daemon')
clangd-mcp stop
```

## Development & Testing

```bash
go vet ./...
go test ./...
```

To run the integration test against a real compilation database (all options are documented in `cmd/clangd-mcp/integration_test.go`):

```bash
CLANGD_MCP_TEST_CDB=/path/to/build \
CLANGD_MCP_TEST_WORKSPACE=/path/to/project \
CLANGD_MCP_TEST_SYMBOLS=MyClass::doWork \
CLANGD_MCP_TEST_CLASS=MyClass \
CLANGD_MCP_TEST_FILE=src/foo.cpp \
go test -v -count=1 -timeout 30m -run TestIntegration ./cmd/clangd-mcp
```
