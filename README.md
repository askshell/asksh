# asksh

A small shell command assistant. Created to be bound to a key (e.g. `?`) to help
you quickly ask an agent for help.

## Install

```sh
curl -fsSL https://setup.asksh.ai | sh
```

Or install from source:

```sh
go install ./cmd/asksh
```

Or build a static binary directly:

```sh
CGO_ENABLED=0 go build -o asksh ./cmd/asksh
```

## Quick Start

1. Run the interactive setup wizard:

   ```sh
   asksh setup
   ```

   Or copy [`config.example.toml`](config.example.toml) to `~/.config/asksh/config.toml` and set your endpoint, key, and model manually:

   ```toml
   base_url = "https://openrouter.ai/api/v1"
   api_key = { env = "OPENROUTER_API_KEY" }
   model = "anthropic/claude-sonnet-4"
   ```

   API keys can be a literal string, `{ env = "VAR" }`, or `{ cmd = { run = "op", args = ["read", "..."] } }`. You can also override settings via `ASKSH_BASE_URL`, `ASKSH_API_KEY`, `ASKSH_MODEL`, or CLI flags (`--base-url`, `--api-key`, `--model`).

2. Add the shell hook to your rc file:

   ```sh
   # ~/.zshrc
   eval "$(asksh init zsh)"

   # ~/.bashrc (Bash 4.0+)
   eval "$(asksh init bash)"

   # ~/.config/fish/config.fish
   asksh init fish | source
   ```

3. Press `?` at an empty prompt (or run `asksh "find files over 50MB modified this week"` directly).

## Keybindings

- `Enter` — send your prompt, or run the suggested command when input is empty (medium/high danger commands require a second `Enter` within 5 seconds)
- `Tab` — insert the suggested command onto your shell prompt without running it, or accept the top `/command` autocomplete
- `Shift+Enter` / `Ctrl+J` — insert a newline
- `↑` / `↓` — recall prior prompts in the session (or navigate permission/model pickers)
- `Esc` — cancel streaming, confirmation, or exit

## Slash Commands

- `/help` — show commands and keybindings
- `/new` — archive the current session and start fresh
- `/model [name]` — switch between `[[models]]` profiles or set a model ID
- `/<skill> [args]` — invoke a skill from `.asksh/skills/<name>/SKILL.md` or `~/.config/asksh/skills/<name>/SKILL.md`

## Tools & Permissions

When enabled under `[capabilities]`, the model can call:

- `shell_history` (`ShellHistory`) — searches your native zsh, bash, or fish history file
- `read_file` (`Read(<glob>)`) — reads line-numbered slices or lists directories
- `edit_file` / `write_file` (`Write(<glob>)`) — modifies or creates files (requires prior read, saves pre-edit backups to `~/.local/share/asksh/snapshots/`)
- `execute_shell_command` (`Shell(<pattern>)`) — runs commands with streaming preview and `Ctrl+C` interrupt
- `load_skill` (`LoadSkill`) — loads project or global `SKILL.md` instructions

By default, every tool call asks for permission. Rules live in `.asksh/permissions.toml` (walked upward to `/`) and `~/.config/asksh/permissions.toml`:

```toml
[permissions]
allow = [
  "ShellHistory",
  "Read(**/*.md)",
  "Shell(git status)",
  "Shell(git diff *)",
]
deny = [
  "Read(.env)",
  "Shell(rm)",
]
```
