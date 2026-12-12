# Uninstalling asksh

Follow these steps to remove `asksh`, its shell hooks, and its local data from your machine.

1. Remove the `# asksh` block (`export PATH=...` or `fish_add_path ...`, and the `asksh init` line) from your shell startup file:

    - **zsh**: `~/.zshrc` (or `$ZDOTDIR/.zshrc`)
    - **bash**: `~/.bashrc` or `~/.bash_profile`
    - **fish**: `~/.config/fish/config.fish`

2. Delete the `asksh` binary. By default, the installer places it in `~/.local/bin`:

    ```sh
    rm -f ~/.local/bin/asksh
    ```

    If you installed to a custom `$ASKSH_INSTALL_DIR` or built from source elsewhere, remove that binary instead.

3. Delete the configuration and data directories:

    ```sh
    rm -rf ~/.config/asksh ~/.local/share/asksh
    ```

    For custom paths, remove only the Asksh directories. Under `$XDG_CONFIG_HOME` and `$XDG_DATA_HOME` these are the `asksh` subdirectories. Direct overrides use `$ASKSH_CONFIG_DIR` and `$ASKSH_DATA_DIR`.

4. Optionally remove any `.asksh/` directories inside your repositories if you created project-local `permissions.toml`, `memory.toml`, `runbooks/`, or `skills/` files.

Restart your shell after updating your startup file so the old keybindings and hooks are unloaded.
