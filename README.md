# clangd-mcp

Go MCP server that gives AI agents (Cursor, Claude Code, GitHub Copilot)
compiler-accurate C/C++ navigation by driving [clangd](https://clangd.llvm.org/)
over LSP: symbol search, definitions, references, call hierarchy, overrides and
class hierarchy.

It runs on your machine (stdio) next to clangd and the compilation database. For
SAPup this is WSL 2, so Windows clients start it through `wsl.exe`.

## Prerequisites

- Go 1.25+ in WSL (tested with Go 1.26). Build and run in WSL; Windows Defender
  blocks locally built Go binaries on Windows.
- clangd 17+ (tested with clangd 23)
- A `compile_commands.json`. For SAPup generate it with
  `infrastructure/scripts/sapupbuild/gen-compile-commands.sh`.

## Build

```bash
cd /mnt/c/Users/<user>/git/clangd-mcp
go build -o ~/.local/bin/clangd-mcp ./cmd/clangd-mcp
```

## Flags

| Flag | Env var | Default | Meaning |
|---|---|---|---|
| `-compile-commands-dir` | `CLANGD_MCP_CDB` | (required) | Directory containing `compile_commands.json` |
| `-workspace` | `CLANGD_MCP_WORKSPACE` | current directory | Source root; relative paths in tool calls refer to it |
| `-clangd` | `CLANGD_MCP_CLANGD` | `clangd` | clangd executable |
| `-clangd-arg` | `CLANGD_MCP_CLANGD_ARGS` | | Extra clangd argument, repeatable |
| `-socket` | `CLANGD_MCP_SOCKET` | `$XDG_RUNTIME_DIR/clangd-mcp/<hash>.sock` | Unix socket path for daemon/CLI mode |

The server passes `--log=error` to clangd unless a `--log` argument is given.

Pass `-clangd-arg=--enable-config=0` if the source tree contains a `.clangd`
file for a different toolchain (e.g. MSVC flags for a Windows clangd); otherwise
clangd applies it on top of the compilation database.

clangd indexes all files of the compilation database in the background on the
first start and persists the index in `<compile-commands-dir>/.cache/clangd/index`,
so later starts are fast. `clangd_status` (`status` in CLI mode) shows the
progress; index-based results are incomplete until it is done.

Tool calls accept workspace-relative paths, WSL paths and Windows paths
(`C:\Users\...` is mapped to `/mnt/c/Users/...`).

## CLI / Unix-socket daemon mode

When invoked with a subcommand instead of no arguments, `clangd-mcp` talks to a
persistent background daemon over a local Unix domain socket (`0600` in
`$XDG_RUNTIME_DIR/clangd-mcp/<hash>.sock`, keyed by `(compile-commands-dir,
workspace)` so multiple compilation databases can run side by side).

The first CLI call automatically starts the daemon in the background; it stays
warm until you run `stop` or WSL exits.

```bash
# Check status (auto-starts daemon if needed)
clangd-mcp -compile-commands-dir /build/clangd/753_COR -workspace /mnt/c/Users/<user>/git/sum -clangd-arg=--enable-config=0 status

# Query symbols, definitions, callers, references, ...
clangd-mcp -compile-commands-dir /build/clangd/753_COR -workspace /mnt/c/Users/<user>/git/sum -clangd-arg=--enable-config=0 get_callers -symbol TriggerMonitor::refresh -depth 2
clangd-mcp -compile-commands-dir /build/clangd/753_COR -workspace /mnt/c/Users/<user>/git/sum -clangd-arg=--enable-config=0 get_definition -file SAPup/SAPupphexe.c -line 42 -symbol doExec
clangd-mcp -compile-commands-dir /build/clangd/753_COR -workspace /mnt/c/Users/<user>/git/sum -clangd-arg=--enable-config=0 find_references -symbol ul_reallocR -limit 50

# Stop the background daemon (or run it in the foreground with 'daemon')
clangd-mcp -compile-commands-dir /build/clangd/753_COR -workspace /mnt/c/Users/<user>/git/sum stop
```

From Windows (e.g. when MCP is blocked by enterprise allowlists), invoke through
`wsl.exe -- bash -lc "clangd-mcp ..."`. Global flags can also be provided via
the `CLANGD_MCP_*` environment variables above.

## Cursor MCP config

Windows path: `%USERPROFILE%\.cursor\mcp.json` (all projects) or
`.cursor/mcp.json` in the repo.

```json
{
  "mcpServers": {
    "clangd": {
      "command": "wsl.exe",
      "args": [
        "-e", "/home/<wsl-user>/.local/bin/clangd-mcp",
        "-clangd", "/home/<wsl-user>/.local/bin/clangd",
        "-compile-commands-dir", "/build/clangd/753_COR",
        "-workspace", "/mnt/c/Users/<user>/git/sum",
        "-clangd-arg=--enable-config=0"
      ]
    }
  }
}
```

`wsl.exe -e` runs without a login shell, so use absolute paths for both binaries.

## VS Code + GitHub Copilot MCP config

VS Code uses a different schema than Cursor: top-level key is `servers` (not
`mcpServers`), and `type` should be set explicitly.

- Workspace: `.vscode/mcp.json`
- User profile: Command Palette → **MCP: Open User Configuration**

```json
{
  "servers": {
    "clangd": {
      "type": "stdio",
      "command": "wsl.exe",
      "args": [
        "-e", "/home/<wsl-user>/.local/bin/clangd-mcp",
        "-clangd", "/home/<wsl-user>/.local/bin/clangd",
        "-compile-commands-dir", "/build/clangd/753_COR",
        "-workspace", "/mnt/c/Users/<user>/git/sum",
        "-clangd-arg=--enable-config=0"
      ]
    }
  }
}
```

Use **Agent** mode in Copilot Chat so MCP tools are available.

## GitHub Copilot CLI MCP config

`~/.copilot/mcp-config.json`, same `args` as above:

```json
{
  "mcpServers": {
    "clangd": {
      "type": "local",
      "command": "wsl.exe",
      "args": ["-e", "/home/<wsl-user>/.local/bin/clangd-mcp", "..."],
      "tools": ["*"]
    }
  }
}
```

## Claude Code MCP config

Claude Code uses the same `mcpServers` shape as Cursor (`.mcp.json` in the repo
or `~/.claude.json`), or add it via CLI:

```bash
claude mcp add --scope user clangd -- wsl.exe -e /home/<wsl-user>/.local/bin/clangd-mcp -clangd /home/<wsl-user>/.local/bin/clangd -compile-commands-dir /build/clangd/753_COR -workspace /mnt/c/Users/<user>/git/sum -clangd-arg=--enable-config=0
```

If a client runs inside WSL itself, drop `wsl.exe -e` and start `clangd-mcp`
directly.

## Tools

| Tool | Purpose |
|---|---|
| `clangd_status` | clangd version, compilation database, background index progress |
| `find_symbol` | Fuzzy symbol search in the index |
| `get_definition` | Declaration and definition sites |
| `find_references` | All references, grouped by file |
| `get_callers` | Incoming call tree (`depth` 1-5) |
| `get_callees` | Outgoing call tree (`depth` 1-5) |
| `find_implementations` | Overrides of a virtual method, derived classes of a class |
| `get_type_hierarchy` | Base and derived class trees |
| `get_hover` | Type, signature, documentation, macro expansion |
| `list_file_symbols` | Outline of a file |

Symbol tools take either `symbol` (plain or qualified, optionally narrowed by
`file`) or a position (`file` + `line` + `column`, or `file` + `line` + `symbol`).

## Develop / test

```bash
go vet ./...
go test ./...
```

Integration test against a real compilation database (all variables are listed
in `cmd/clangd-mcp/integration_test.go`):

```bash
CLANGD_MCP_TEST_CDB=/build/clangd/753_COR CLANGD_MCP_TEST_WORKSPACE=/mnt/c/Users/<user>/git/sum CLANGD_MCP_TEST_SYMBOLS=ULThread::exec,ULThread::start CLANGD_MCP_TEST_CLASS=ULThread CLANGD_MCP_TEST_CLANGD_ARGS=--enable-config=0 go test -v -count=1 -timeout 30m -run TestIntegration ./cmd/clangd-mcp
```
