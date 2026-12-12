# `dry-run`

## `asksh dry-run [--dir path] [--json] <command...>`

Runs the command on a temporary copy of the working directory and reports the exit code, duration, modified files, stdout, and stderr.

| Flag | Default | Description |
|---|---|---|
| `--dir` | Current directory | Directory copied into the temporary sandbox |
| `--json` | `false` | Emit JSON instead of text summary |

## Text output format

```text
Command:        rm -f notes.txt
Sandbox:        seatbelt
Exit code:      0
Duration:       18ms
Modified files: notes.txt
```

Dry-run requires an OS sandbox. If the program is missing, Asksh returns an error. If it refuses to start, check the exit code and stderr. Asksh never retries the command outside the sandbox.

## `--json` output schema

`asksh dry-run --json` serializes `sandbox.DryRunResult` with PascalCase keys and `Duration` in nanoseconds:

```json
{
  "Command": "rm -f notes.txt",
  "SandboxKind": "seatbelt",
  "Degraded": false,
  "Note": "",
  "ExitCode": 0,
  "Stdout": "",
  "Stderr": "",
  "ModifiedFiles": [
    "notes.txt"
  ],
  "Duration": 18240100
}
```

## Limits and exclusions

| Setting | Value |
|---|---|
| Default timeout | `15s` |
| Project copy file cap | `500` files |
| Project copy size cap | `10 MiB` (`10485760` bytes) |
| Skipped entries | `.git`, `.jj`, `node_modules`, symlinks, non-regular files |
| Stdout / stderr cap | `512 KiB` (`524288` bytes) each |
| OS backends | `seatbelt` (`sandbox-exec` on macOS), `bwrap` (Bubblewrap on Linux) |
