# asksh

A standalone shell command assistant and control plane. Bind it to `?` / `Alt+?` in your shell, run it non-interactively in pipes, execute runbooks, target remote hosts or containers, dry-run risky commands in a sandbox, and run background/watch jobs via `askshd`.

Full documentation: [docs.asksh.ai](https://docs.asksh.ai)

## Install

```sh
curl -fsSL https://setup.asksh.ai | sh
```

Or build from source:

```sh
CGO_ENABLED=0 go build -o asksh ./cmd/asksh
```

## Quick Start

1. Run the setup wizard or copy [`config.example.toml`](config.example.toml) to `~/.config/asksh/config.toml`:

   ```sh
   asksh setup
   ```

   Supports OpenAI-compatible endpoints, OpenAI Responses (`provider = "openai-responses"`), native Anthropic (`provider = "anthropic"`), native Gemini (`provider = "gemini"`), and GitHub Copilot (`provider = "copilot"` via `asksh auth copilot` or `asksh setup`), plus opt-in `[routing]` between `fast_model` and `strong_model`. API keys accept a literal string, `{ env = "VAR" }`, or `{ cmd = { run = "op", args = ["read", "..."] } }`.

2. Add the shell integration to your rc file:

   ```sh
   # ~/.zshrc
   eval "$(asksh init zsh)"

   # ~/.bashrc (Bash 4.0+)
   eval "$(asksh init bash)"

   # ~/.config/fish/config.fish
   asksh init fish | source
   ```

3. Press `?` at an empty prompt or `Alt+?` mid-buffer to refine an in-progress command, or run `asksh "find files over 50MB modified this week"`.

## CLI Commands & Flags

- `asksh [flags] [prompt...]` / `asksh inline [flags] [prompt...]` — launch the inline TUI or non-interactive pipe mode (`-p`/`--pipe`, `-x`/`--exec`, `--json`, `--yolo`, `--target <uri>`, `--buffer <cmd>`, `--base-url`, `--api-key`, `--model`, `--config`, `-v`/`--verbose`)
- `asksh fix [--last] [flags...]` — diagnose and fix the most recent failed shell command
- `asksh dry-run [--dir path] [--json] <command...>` — run a command in an ephemeral copy-on-temp sandbox (`sandbox-exec` on macOS, `bwrap` on Linux, or isolated `tempdir` fallback) and report exit code, modified files, and output
- `asksh daemon <start|stop|status|serve>` — manage the `askshd` Unix-socket daemon (`~/.local/share/asksh/askshd.sock`)
- `asksh bg [--target uri] <prompt...>` — queue a background task on `askshd`
- `asksh watch --cmd <cmd> [--interval 5s] [--on-fail <prompt>] [--target uri]` — poll a command periodically and diagnose failures automatically
- `asksh jobs [list|logs <id>|cancel <id>]` — inspect or cancel daemon jobs
- `asksh prompt` — fast (`<=50ms`) status badge (`[asksh: 1 bg, 1 watch, 1 alert]`) for shell prompts
- `asksh record` — record command telemetry (routes through `askshd` when running, falls back to SQLite)
- `asksh undo [--session id] [--file path]` / `asksh diff [--session id]` — inspect or restore pre-edit file snapshots
- `asksh sessions [--all]`, `asksh search <query>`, `asksh export <id> [--format md|sh]` — browse, full-text search, and export session history
- `asksh run <name> [key=val...] [--yolo]` / `asksh runbooks` — list and deterministically execute parameterized `RUNBOOK.md` workflows (`.asksh/runbooks/` or `~/.config/asksh/runbooks/`)
- `asksh memory [list|set <k> <v>|rm <k>] [--global]` — manage project (`.asksh/memory.toml`) and global (`~/.config/asksh/memory.toml`) procedural memory
- `asksh stats [--session id]` — view token usage and estimated cost
- `asksh setup`, `asksh auth copilot`, `asksh init <zsh|bash|fish>`, `asksh update`, `asksh version`

## Keybindings

- `?` (empty shell prompt) / `Alt+?` (mid-buffer) — invoke inline or mid-buffer assist from your shell
- `Enter` — send prompt, execute suggested command when input is empty (medium/high danger requires a second `Enter` within 5s), or execute selected step in plan review
- `Tab` — insert suggested command onto your shell prompt without running it, or accept top `/command` autocomplete
- `s` — dry-run a dangerous suggested command in the ephemeral sandbox (when input is empty)
- `Space` — toggle skip on the selected step during plan review
- `Shift+Enter` / `Ctrl+J` — insert a newline
- `↑` / `↓` — recall prior prompts or navigate permission, model, and plan pickers
- `Esc` / `Ctrl+C` — interrupt running tools/streams, cancel confirmation, or exit

## Slash Commands

- `/help`, `/new`, `/model [name]`
- `/target [uri]` — show or switch execution target (`local`, `local?env=prod`, `ssh://[user@]host[:port][?env=prod]`, `docker://<container>[?env=staging]`, `k8s://<ns>/<pod>[/<container>][?env=prod]`)
- `/diff [path]`, `/undo [path]`, `/fix`
- `/sessions`, `/resume [id]`, `/fork`, `/export [md|sh]`
- `/save-runbook <name>`, `/remember <key>=<value>`, `/cost`
- `/<skill> [args]` — invoke skills from `.asksh/skills/<name>/SKILL.md` or `~/.config/asksh/skills/<name>/SKILL.md`

## Tools, MCP & Permissions

Built-in tools include `shell_history`, `read_file`, `edit_file`, `write_file`, `grep_files`, `glob_files`, `command_help` (`--help`/`man`), `execute_shell_command`, `load_skill`, `propose_plan`, and `suggest_command`. External servers configured under `[[mcp_servers]]` (`stdio` or `http`) register as `mcp__<server>__<tool>`.

Rules in `.asksh/permissions.toml` (walked upward to `/`) and `~/.config/asksh/permissions.toml` use `ask > deny > allow` precedence. Environment-specific overrides under `[targets.<env>]` are evaluated before base `[permissions]` when `--target ...?env=<env>` or `/target ...?env=<env>` is active:

```toml
[permissions]
allow = [
  "ShellHistory",
  "CommandHelp(git*)",
  "Read(**/*.md)",
  "Shell(git status)",
  "Shell(git diff *)",
  "MCP(greendale/*)",
]
deny = [
  "Read(.env)",
  "Shell(rm)",
  "MCP(greendale/drop_table)",
]

[targets.prod]
ask = ["Shell(*)"]
deny = ["Write(*)"]
```
