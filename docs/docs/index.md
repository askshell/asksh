# asksh

Press ++question++ at your shell prompt and ask for a command.

```text
? list all Go files recursively
$ find . -type f -name '*.go'
```

Press ++tab++ to edit it, ++enter++ to run it, or ++escape++ to cancel. To refine the answer, type a follow-up.

## Quickstart

Install `asksh` on macOS or Linux:

```sh
curl -fsSL https://setup.asksh.ai | sh
```

The installer offers provider setup and adds the shell hook. Restart your shell. Press ++question++ at an empty prompt or ++alt+question++ on a partial command.

[Getting started](guide/getting-started.md) walks through setup. See [Basic usage](guide/basic-usage.md) for shortcuts and [Permissions](configuration/permissions.md) for what tools can run.

## Supported platforms

`asksh` supports `zsh`, `bash` (4.0+ for keybindings), and `fish` on macOS and Linux, with prebuilt archives also published for Windows. See [Supported platforms](support.md) for the full compatibility matrix.

## Getting help

File issues on the [asksh repository](https://github.com/askshell/asksh/issues). When reporting a bug, pass `-v` or `--verbose` (or set `ASKSH_LOG=1`) and check for sensitive information before sharing excerpts from `~/.local/share/asksh/asksh.log`.
