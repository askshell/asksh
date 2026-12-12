# asksh

Press `?` at your shell prompt and describe the command you want.

```text
? list all Go files recursively
$ find . -type f -name '*.go'
```

Press **Tab** to edit the command in your shell, **Enter** to run it, or **Esc** to return to your prompt. Type a follow-up to refine it. Already halfway through a command? Press **Alt+?**.

## Install

On macOS or Linux with zsh, Bash 4+ or fish, run the installer and restart your shell.

```sh
curl -fsSL https://setup.asksh.ai | sh
```

The installer offers provider setup and adds the shell hook. Run `asksh setup` to change models or sign in to GitHub Copilot. [Manual installation](docs/docs/guide/installation.md) · [Provider configuration](docs/docs/configuration/config.md)

## Use it in a pipeline

```sh
asksh -p "list all Go files recursively"
git diff --stat | asksh -p "summarize what changed"
```

`-p` prints the answer. `-x` runs a suggested command. Both can use enabled tools and send context to your provider. [Review permissions](docs/docs/configuration/permissions.md) before using private data.

For local commands flagged as risky, **Alt+S** tries the command on a temporary copy. [Dry-run limits](docs/docs/reference/dry-run.md) apply.

See [the guide](https://docs.asksh.ai) for remote targets and runbooks. Type `/help` inside asksh for shortcuts.
