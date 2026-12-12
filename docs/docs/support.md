# Supported platforms

`asksh` ships prebuilt binaries for macOS, Linux, and Windows, and provides shell integration for `zsh`, `bash`, and `fish`.

## Shells

All three [shell integrations](guide/shell-integration.md) record completed commands for `asksh fix`. The `?` and `Alt+?` shortcuts work in zsh, fish and Bash 4.0 or later.

## Operating systems and architectures

Official releases on [GitHub Releases](https://github.com/askshell/asksh/releases) provide binaries for these targets:

| OS | Architecture | Archive format | Installer script (`install.sh`) | Notes |
|---|---|---|---|---|
| macOS | `arm64` | `.tar.gz` | Supported | Default for Apple Silicon and Rosetta |
| macOS | `amd64` | `.tar.gz` | Supported | Automatically selects `arm64` if running under Rosetta |
| Linux | `arm64` | `.tar.gz` | Supported | Uses `bwrap` for OS dry-run sandboxing when installed |
| Linux | `amd64` | `.tar.gz` | Supported | Uses `bwrap` for OS dry-run sandboxing when installed |
| Windows | `arm64` | `.zip` | Not supported | Download `.zip` manually from GitHub Releases; MINGW/MSYS/CYGWIN are rejected by `install.sh` |
| Windows | `amd64` | `.zip` | Not supported | Download `.zip` manually from GitHub Releases |

## Dry-run sandbox backends

[Dry-run](reference/dry-run.md) requires `sandbox-exec` on macOS or Bubblewrap (`bwrap`) on Linux. It is unavailable on Windows. See [how the sandbox works](guide/targets-and-sandbox.md#dry-run-sandbox) for the limits on writes and network access.
