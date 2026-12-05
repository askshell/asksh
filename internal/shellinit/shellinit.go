// Package shellinit generates standalone shell hooks for binding `?` at an empty prompt.
package shellinit

import "fmt"

// Hook protocol prefixes written to stderr when asksh runs with --hook.
const (
	DirectiveExecute = "__asksh_execute__:"
	DirectiveInsert  = "__asksh_insert__:"
	DirectiveCancel  = "__asksh_cancel__"
)

// Script returns the shell integration snippet for zsh, bash, or fish.
func Script(shell string) (string, error) {
	switch shell {
	case "zsh":
		return zshInit, nil
	case "bash":
		return bashInit, nil
	case "fish":
		return fishInit, nil
	default:
		return "", fmt.Errorf("unsupported shell %q (expected zsh, bash, or fish)", shell)
	}
}

const zshInit = `# asksh zsh integration
_asksh_reset_prompt() {
    local -a _prompt_lines=("${(@f)${(%%)PROMPT}}")
    local -i _pad=$(( ${#_prompt_lines} - 1 ))
    (( _pad > 0 )) && printf '\n%.0s' {1..$_pad} >/dev/tty
    zle reset-prompt
}

self-asksh-question-mark() {
    if [[ -z "$BUFFER" || "$BUFFER" == "?" ]]; then
        BUFFER=""
        printf '\033]133;C\007' >/dev/tty
        local output
        if ! output=$(ASKSH_SHELL=zsh asksh inline --hook 3>&1 1>&2 2>&3); then
            [[ -n $output ]] && print -r -- "$output" >/dev/tty
            _asksh_reset_prompt
        elif [[ $output == __asksh_cancel__ ]]; then
            _asksh_reset_prompt
        elif [[ $output == __asksh_execute__:* ]]; then
            RBUFFER=""
            LBUFFER=${output#__asksh_execute__:}
            _asksh_reset_prompt
            zle accept-line
        elif [[ $output == __asksh_insert__:* ]]; then
            RBUFFER=""
            LBUFFER=${output#__asksh_insert__:}
            _asksh_reset_prompt
        elif [[ -n $output ]]; then
            RBUFFER=""
            LBUFFER=$output
            _asksh_reset_prompt
        else
            _asksh_reset_prompt
        fi
    else
        zle self-insert
    fi
}

zle -N self-asksh-question-mark
bindkey '?' self-asksh-question-mark`

const bashInit = `# asksh bash integration
_asksh_question_mark() {
    if [[ -z "$READLINE_LINE" || "$READLINE_LINE" == "?" ]]; then
        READLINE_LINE=""
        READLINE_POINT=0
        printf '\033]133;C\007' >/dev/tty
        local output
        if ! output=$(ASKSH_SHELL=bash asksh inline --hook 3>&1 1>&2 2>&3); then
            [[ -n $output ]] && printf '%s\n' "$output" >/dev/tty
            bind '"\C-x\C-a": ""'
        elif [[ $output == __asksh_cancel__ ]]; then
            bind '"\C-x\C-a": ""'
        elif [[ $output == __asksh_execute__:* ]]; then
            READLINE_LINE=${output#__asksh_execute__:}
            READLINE_POINT=${#READLINE_LINE}
            bind '"\C-x\C-a": accept-line'
        elif [[ $output == __asksh_insert__:* ]]; then
            READLINE_LINE=${output#__asksh_insert__:}
            READLINE_POINT=${#READLINE_LINE}
            bind '"\C-x\C-a": ""'
        elif [[ -n $output ]]; then
            READLINE_LINE=$output
            READLINE_POINT=${#READLINE_LINE}
            bind '"\C-x\C-a": ""'
        else
            bind '"\C-x\C-a": ""'
        fi
    else
        READLINE_LINE="${READLINE_LINE:0:READLINE_POINT}?${READLINE_LINE:READLINE_POINT}"
        ((READLINE_POINT++))
        bind '"\C-x\C-a": ""'
    fi
}

if ((BASH_VERSINFO[0] >= 4)); then
    bind -x '"\C-x\C-q": _asksh_question_mark'
    bind '"\C-x\C-a": ""'
    bind '"?": "\C-x\C-q\C-x\C-a"'
fi`

const fishInit = `# asksh fish integration
function _asksh_question_mark
    set -l buf (commandline -b)
    if test -z "$buf" -o "$buf" = "?"
        commandline -r ""
        printf '\033]133;C\007' >/dev/tty
        set -l output (ASKSH_SHELL=fish asksh inline --hook 3>&1 1>&2 2>&3 | string collect)
        set -l asksh_status $pipestatus[1]

        if test $asksh_status -ne 0
            test -n "$output"; and printf '%s\n' "$output" >/dev/tty
            commandline -f repaint
        else if test "$output" = "__asksh_cancel__"
            commandline -f repaint
        else if string match --quiet '__asksh_execute__:*' "$output"
            set -l cmd (string replace "__asksh_execute__:" "" -- "$output" | string collect)
            commandline -r "$cmd"
            commandline -f repaint
            commandline -f execute
        else if string match --quiet '__asksh_insert__:*' "$output"
            set -l cmd (string replace "__asksh_insert__:" "" -- "$output" | string collect)
            commandline -r "$cmd"
            commandline -f repaint
        else if test -n "$output"
            commandline -r "$output"
            commandline -f repaint
        else
            commandline -f repaint
        end
    else if not contains -- "$fish_key_bindings" fish_vi_key_bindings fish_hybrid_key_bindings
        commandline -i "?"
    end
end

bind "?" _asksh_question_mark`
