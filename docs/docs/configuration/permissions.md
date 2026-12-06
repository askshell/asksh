# Permissions

`asksh` checks layered TOML rules in `permissions.toml` and runs a Bash AST preflight analyzer before executing tool calls or runbook steps.

## File lookup order

`asksh` searches for permission files from deepest directory to shallowest:

1. `<cwd>/.asksh/permissions.toml`
2. Each parent directory's `.asksh/permissions.toml` walking up to `/`
3. Global `~/.config/asksh/permissions.toml` (or `$ASKSH_CONFIG_DIR/permissions.toml`)

The deepest layer containing a matching `ask` or `deny` rule decides immediately; `allow` rules compose across layers (so a project `Shell(cargo *)` rule can combine with global `Shell(head *)` or built-in read-only subcommands in a pipeline).

## Rule precedence

Each file can define `[permissions]` and optional `[targets.<env>]` sections:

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

- When `--target ...?env=<env>` or `/target ...?env=<env>` is active, `[targets.<env>]` is evaluated **before** `[permissions]` in the same file.
- Within a section, precedence is **`ask > deny > allow`**.
- `allow` rules accumulate across layers unless a shallower layer's `ask` or `deny` rule matches first.
- Broad `Shell` or `Shell(*)` allow rules only auto-allow `low`-risk commands; commands flagged as `medium` or `high` risk by AST preflight, or rated `high` by the model's `danger` field, still prompt (unless `--yolo` or a targeted `Shell(<pattern>)` rule matches).

## Built-in safe defaults

When no rule in `permissions.toml` matches:

- **`CommandHelp`**, **`ShellHistory`**, and static **`LoadSkill`** (without embedded shell commands) default to `Allow`.
- **`Read`** (`read_file`, `grep_files`, `glob_files`) defaults to `Allow` inside the local workspace (VCS root or working directory, never `$HOME` itself), excluding system paths, critical dotfiles, `.env*`, credential/secret files, key/certificate files, and symlinks pointing outside the workspace.
- **`Shell`** defaults to `Allow` for curated read-only commands and pipelines without file-writing redirections, opaque syntax, or sensitive file arguments (such as `ls`, `cat`, `head`, `tail`, `rg`, `find` without `-exec`/`-delete`, read-only `git`/`jj`/`docker`/`kubectl` subcommands, `go version`/`env`/`list`/`doc`/`vet`, and `cargo metadata`/`tree`/`version`).
- **LLM risk auto-approval (`auto_approve_risk`)**: By default (`auto_approve_risk = "low"` in `config.toml`), unconfigured local `execute_shell_command` calls rated `danger = "low"` by the model also run without prompting, subject to hard safety floors: explicit `ask`/`deny` rules always win, missing or invalid `danger` fails closed, remote targets (`--target` / `/target`) never auto-approve, file-writing redirections and sensitive path arguments still prompt, and any `medium` or `high` AST preflight finding forces a prompt. Set `auto_approve_risk = "none"` (or `ASKSH_AUTO_APPROVE_RISK=none`) to rely solely on deterministic rules and built-in read-only defaults.
- **`Write`**, **`MCP`**, dynamic **`LoadSkill`**, reads outside the workspace or on sensitive paths, remote targets (`--target` / `/target`), and all other **`Shell`** commands default to `Ask`.

Explicit `ask` and `deny` rules always override these defaults.

## Saving rules from prompts

When you choose an "Always allow" option in the TUI permission prompt:

- **Always allow in this workspace / directory** writes an unscoped tool rule (for example `"Read"`, `"Write"`, or `"Shell"`) to `<root>/.asksh/permissions.toml`.
- **Always allow** (global) writes an unscoped rule for `Shell`, `ShellHistory`, `CommandHelp`, and `LoadSkill`, and a path- or tool-scoped rule for `Read`, `Write`, and `MCP`.
- Shell commands flagged as `medium` or `high` risk by AST preflight, or rated `high` by the model's `danger` field, show their risk findings in the prompt and only offer **Allow** (once) and **Deny**.

## Rule syntax

Rules follow `<ToolKind>` or `<ToolKind>(<scope>)`:

| Rule kind | Governed tools | Scope matching |
|---|---|---|
| `Read` / `Read(<glob-or-path>)` | `read_file`, `grep_files`, `glob_files` | Doublestar globs, basename, relative-to-CWD, `~`/`$VAR` expansion, and symlink resolution |
| `Write` / `Write(<glob-or-path>)` | `edit_file`, `write_file` | Same file matching as `Read`; **any `Write` rule also grants `Read`** for matching paths |
| `Shell` / `Shell(<pattern>)` | `execute_shell_command`, runbook steps | Parsed via Bash AST into subcommands and redirections (see below) |
| `ShellHistory` | `shell_history` | Unscoped |
| `CommandHelp` / `CommandHelp(<glob>)` | `command_help` | Glob matched against normalized command tokens (for example `CommandHelp(git *)`) |
| `LoadSkill` | `load_skill` | Unscoped |
| `MCP` / `MCP(<server>)` / `MCP(<server>/<tool>)` | `mcp__<server>__<tool>` | Supports `*` wildcards on `<server>` and `<tool>` |

There are no separate `Grep`, `Glob`, or `Edit` rule kinds; use `Read` and `Write`.

### How `Shell` rules match

`asksh` parses shell commands using `mvdan.cc/sh/v3` into subcommands and redirections:

- **`allow` rules**: every subcommand in a pipeline or list must be covered (either across `allow` layers or, for local `low`-risk commands without file-write redirections, combined with built-in read-only subcommands). Opaque or dynamic constructs (such as `eval`, dynamic command names or redirections, or parse failures) are never allowed by scoped patterns; broad `Shell` / `Shell(*)` rules still escalate `medium`- and `high`-risk commands to `Ask`. Patterns without `*` require an exact word match (`Shell(git status)` matches `git status` only); a trailing ` *` matches by word prefix (`Shell(git *)` matches `git` and `git status`, not `gitk`).
- **`deny` and `ask` rules**: match if any subcommand matches. Patterns without `*` match as a word prefix, so `Shell(rm)` matches `rm foo` as well as `rm`.

## AST preflight risk assessment

`asksh` inspects shell commands with `permissions.AnalyzeCommand` (`internal/permissions/preflight.go`) before suggesting or executing them. The analyzer unwraps wrappers (`sudo`, `env`, `command`, `nohup`, `nice`, `time`, `xargs`), recurses into `sh -c` / `bash -lc` up to depth 4, inspects `$(...)` and `<(...)`, and expands globs for `rm`, `mv`, `chmod`, and `chown` (up to 50 paths).

Detected risk findings raise the command's risk level:

- **High risk**: `eval`, `mkfs` / `mkfs.*`, downloader (`curl`, `wget`, `fetch`, `xh`, `http`, `https`) piped or process-substituted into a shell, `rm -rf`, `rm -r`, `rm` / `rm -f` on critical paths (`/`, `/*`, `~`, `$HOME`, `*`, `.`, `..`, system directories, or critical dotfiles), `dd of=/dev/...`, recursive `chmod 777` or `chmod 777` on critical paths, `git reset --hard`, `git clean` with `-f` and `-d`/`-x`/`-X`, `git push -f` / `--force` / `+ref`, `kubectl delete` (unless `--dry-run`), `docker system prune`, `docker rm -f`, and redirection overwrites to system paths or critical dotfiles (`.bashrc`, `.zshrc`, `.profile`, `.env`, `.netrc`, `.gitconfig`, `.ssh`, `.gnupg`, `.aws`, `.kube`, `.asksh`, and related shell rc files).
- **Medium risk**: `sudo`, opaque or unparseable commands, non-downloader pipe to shell, mutating or data-sending HTTP requests (`network_write` via `curl`, `wget`, `xh`, `http`, `https`), inline code execution (`inline_interpreter` via `python -c`, `node -e`, `bun -e`, `deno eval`, `ruby -e`, `perl -e`, `php -r`), `rm -f` outside `/tmp/` and `/var/tmp/`, `dd` writing to a non-device path, non-critical `chmod 777`, `git clean -f`, `git push --force-with-lease`, and redirection overwrites to non-critical dotfiles.
