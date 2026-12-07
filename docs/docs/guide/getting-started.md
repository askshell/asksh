# Getting started

This guide walks through setting up `asksh` one step at a time. If you only want the install command, use the [quickstart on the home page](../index.md#quickstart).

Setting up `asksh` takes four steps:

1. [Install `asksh`](installation.md)
2. Configure a provider and model
3. Load the shell integration
4. Run your first prompts

## 1. Install `asksh`

On macOS or Linux, run the install script:

```sh
curl -fsSL https://setup.asksh.ai | sh
```

The installer downloads the release archive for your OS and architecture, verifies its SHA-256 checksum, places the binary in `~/.local/bin/asksh`, starts `asksh setup` if no config exists yet, and adds the shell hook to your startup file.

If you prefer to download a release archive manually or build from source, see [Installation](installation.md).

## 2. Configure a provider and model

If you skipped the wizard during installation, or want to reconfigure later, run:

```sh
asksh setup
```

The wizard lets you choose a preset (`OpenRouter`, `OpenCode Go`, `OpenCode Zen`, `DeepSeek`, `GitHub Copilot`, or `Custom URL`), pick a model, and choose how to supply your API key (environment variable, subprocess command such as `op read ...`, literal string, or none for unauthenticated endpoints).

On the review screen, press `t` to run a live connection test, then press ++enter++ to write `~/.config/asksh/config.toml` with `0600` permissions.

!!! note "Anthropic and Gemini endpoints"
    The setup wizard targets OpenAI-compatible endpoints and GitHub Copilot. To use the native Anthropic Messages API or native Gemini API instead, set `provider = "anthropic"` or `provider = "gemini"` in `~/.config/asksh/config.toml`. See [Config](../configuration/config.md#providers).

## 3. Load the shell integration

Restart your shell, or source the startup file that the installer updated:

=== "zsh"

    ```sh
    source ~/.zshrc
    ```

=== "bash"

    ```sh
    source ~/.bashrc
    ```

=== "fish"

    ```sh
    source ~/.config/fish/config.fish
    ```

See [Shell integration](shell-integration.md) if you want to inspect or customize the hook.

## 4. Run your first prompts

At an empty prompt, press ++question++ to open the inline TUI and ask for a command:

```text
find all Go files modified in the last 24 hours
```

Press ++enter++ to run a suggested low-danger command immediately, or press ++tab++ to place it on your command line for editing without running it.

If you already started typing a command, press ++alt+question++ anywhere in the line (or type a trailing ` ?`) to pass your current buffer into `asksh` for completion or repair. You can also run `asksh` directly from the CLI:

```sh
asksh "show disk usage sorted by size in the current directory"
```

## Next steps

- [Basic usage](basic-usage.md): confirmation for dangerous commands, dry-run sandboxing, multi-step plans, and session history
- [Permissions](../configuration/permissions.md): allow, deny, and prompt rules in `permissions.toml`
- [Keybindings and slash commands](../configuration/keybindings.md): every TUI key and `/command`
- [Config](../configuration/config.md): model profiles, fast/strong routing, and environment overrides
