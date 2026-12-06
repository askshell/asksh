// Package shellinit generates standalone shell hooks for `?` / `Alt+?` inline assist and command telemetry.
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
zmodload zsh/datetime 2>/dev/null || true

_asksh_cmd=""
_asksh_cmd_start=""

_asksh_preexec() {
  local cmd="${1:-}"
  if [[ -z "${cmd//[[:space:]]/}" ]]; then
    _asksh_cmd=""
    _asksh_cmd_start=""
    return 0
  fi
  if [[ "${cmd}" =~ ^[[:space:]]*asksh([[:space:]]|$) ]]; then
    _asksh_cmd=""
    _asksh_cmd_start=""
    return 0
  fi
  _asksh_cmd="${cmd}"
  _asksh_cmd_start="${EPOCHREALTIME:-}"
}

_asksh_precmd() {
  local exit_code=$?
  if [[ -z "${_asksh_cmd:-}" ]]; then
    return "${exit_code}"
  fi
  local cmd="${_asksh_cmd}"
  local start_ts="${_asksh_cmd_start:-}"
  _asksh_cmd=""
  _asksh_cmd_start=""

  local -i dur_ms=0
  if [[ -n "${start_ts}" && -n "${EPOCHREALTIME:-}" ]]; then
    dur_ms=$(( (EPOCHREALTIME - start_ts) * 1000 ))
    (( dur_ms < 0 )) && dur_ms=0
  fi

  (asksh record --shell zsh --exit "${exit_code}" --duration "${dur_ms}" --cmd "${cmd}" >/dev/null 2>&1 &!)
  return "${exit_code}"
}

autoload -Uz add-zsh-hook
add-zsh-hook preexec _asksh_preexec
add-zsh-hook precmd _asksh_precmd

_asksh_reset_prompt() {
  local -a _prompt_lines=("${(@f)${(%%)PROMPT}}")
  local -i _pad=$(( ${#_prompt_lines} - 1 ))
  (( _pad > 0 )) && printf '\n%.0s' {1..$_pad} >/dev/tty
  zle reset-prompt
}

_asksh_run_inline() {
  local orig_buf="${1:-}"
  local -i orig_cursor="${2:-0}"
  local query_buf="${3:-}"
  printf '\033]133;C\007' >/dev/tty
  local output=""
  local -i rc=0
  if [[ -n "${query_buf}" ]]; then
    output=$(ASKSH_SHELL=zsh asksh inline --hook --buffer "${query_buf}" 3>&1 1>&2 2>&3) || rc=$?
  else
    output=$(ASKSH_SHELL=zsh asksh inline --hook 3>&1 1>&2 2>&3) || rc=$?
  fi

  if (( rc != 0 )); then
    [[ -n "${output}" ]] && print -r -- "${output}" >/dev/tty
    BUFFER="${orig_buf}"
    CURSOR=${orig_cursor}
    _asksh_reset_prompt
  elif [[ "${output}" == __asksh_cancel__ ]]; then
    BUFFER="${orig_buf}"
    CURSOR=${orig_cursor}
    _asksh_reset_prompt
  elif [[ "${output}" == __asksh_execute__:* ]]; then
    RBUFFER=""
    LBUFFER="${output#__asksh_execute__:}"
    _asksh_reset_prompt
    zle accept-line
  elif [[ "${output}" == __asksh_insert__:* ]]; then
    RBUFFER=""
    LBUFFER="${output#__asksh_insert__:}"
    _asksh_reset_prompt
  elif [[ -n "${output}" ]]; then
    RBUFFER=""
    LBUFFER="${output}"
    _asksh_reset_prompt
  else
    BUFFER="${orig_buf}"
    CURSOR=${orig_cursor}
    _asksh_reset_prompt
  fi
}

self-asksh-question-mark() {
  local orig_buf="${BUFFER:-}"
  local -i orig_cursor="${CURSOR:-0}"
  if [[ -z "${orig_buf}" || "${orig_buf}" == "?" ]]; then
    BUFFER=""
    _asksh_run_inline "" 0 ""
  elif [[ "${orig_buf}" == *" " || "${orig_buf}" == *" ?" ]]; then
    local query_buf="${orig_buf%\?}"
    _asksh_run_inline "${orig_buf}" "${orig_cursor}" "${query_buf}"
  else
    zle self-insert
  fi
}

_asksh_assist() {
  local orig_buf="${BUFFER:-}"
  local -i orig_cursor="${CURSOR:-0}"
  if [[ -z "${orig_buf}" || "${orig_buf}" == "?" ]]; then
    BUFFER=""
    _asksh_run_inline "" 0 ""
  else
    local query_buf="${orig_buf%\?}"
    _asksh_run_inline "${orig_buf}" "${orig_cursor}" "${query_buf}"
  fi
}

zle -N self-asksh-question-mark
zle -N _asksh_assist
bindkey '?' self-asksh-question-mark
bindkey '\e?' _asksh_assist`

const bashInit = `# asksh bash integration
_asksh_cmd=""
_asksh_cmd_start=0
_asksh_armed=0
_asksh_now=0

_asksh_now_ms() {
  if [[ -n "${EPOCHREALTIME:-}" ]]; then
    local sec="${EPOCHREALTIME%.*}"
    local usec="${EPOCHREALTIME#*.}000"
    _asksh_now=$(( sec * 1000 + 10#${usec:0:3} ))
  else
    _asksh_now=$(( SECONDS * 1000 ))
  fi
}

_asksh_debug_trap() {
  (( BASH_SUBSHELL > 0 )) && return 0
  [[ "${_asksh_armed:-0}" != "1" ]] && return 0
  [[ -n "${COMP_LINE:-}" ]] && return 0
  local cmd="${BASH_COMMAND:-}"
  [[ "${cmd}" == _asksh_* ]] && return 0

  _asksh_armed=0
  if [[ -z "${cmd//[[:space:]]/}" ]]; then
    _asksh_cmd=""
    _asksh_cmd_start=0
    return 0
  fi
  if [[ "${cmd}" =~ ^[[:space:]]*asksh([[:space:]]|$) ]]; then
    _asksh_cmd=""
    _asksh_cmd_start=0
    return 0
  fi

  _asksh_cmd="${cmd}"
  _asksh_now_ms
  _asksh_cmd_start="${_asksh_now}"
}

_asksh_precmd() {
  local exit_code=$?
  _asksh_armed=0
  if [[ -z "${_asksh_cmd:-}" ]]; then
    return "${exit_code}"
  fi
  local cmd="${_asksh_cmd}"
  local start_ms="${_asksh_cmd_start:-0}"
  _asksh_cmd=""
  _asksh_cmd_start=0

  _asksh_now_ms
  local dur_ms=$(( _asksh_now - start_ms ))
  (( dur_ms < 0 )) && dur_ms=0

  (asksh record --shell bash --exit "${exit_code}" --duration "${dur_ms}" --cmd "${cmd}" >/dev/null 2>&1 &)
  return "${exit_code}"
}

_asksh_arm() {
  _asksh_armed=1
}

if [[ "${PROMPT_COMMAND[*]:-}" != *_asksh_precmd* ]]; then
  if [[ "$(declare -p PROMPT_COMMAND 2>/dev/null)" == "declare -a "* ]]; then
    PROMPT_COMMAND=(_asksh_precmd "${PROMPT_COMMAND[@]}" _asksh_arm)
  else
    _asksh_pc="${PROMPT_COMMAND:-}"
    while [[ "${_asksh_pc}" == *[[:space:]\;] ]]; do
      _asksh_pc="${_asksh_pc%?}"
    done
    while [[ "${_asksh_pc}" == [[:space:]\;]* ]]; do
      _asksh_pc="${_asksh_pc#?}"
    done
    if [[ -n "${_asksh_pc}" ]]; then
      # shellcheck disable=SC2178
      PROMPT_COMMAND="_asksh_precmd; ${_asksh_pc}; _asksh_arm"
    else
      # shellcheck disable=SC2178
      PROMPT_COMMAND="_asksh_precmd; _asksh_arm"
    fi
    unset _asksh_pc
  fi
fi
trap '_asksh_debug_trap' DEBUG

_asksh_run_inline() {
  local orig_buf="${1:-}"
  local orig_point="${2:-0}"
  local query_buf="${3:-}"
  printf '\033]133;C\007' >/dev/tty
  local output=""
  local rc=0
  if [[ -n "${query_buf}" ]]; then
    output=$(ASKSH_SHELL=bash asksh inline --hook --buffer "${query_buf}" 3>&1 1>&2 2>&3) || rc=$?
  else
    output=$(ASKSH_SHELL=bash asksh inline --hook 3>&1 1>&2 2>&3) || rc=$?
  fi

  if (( rc != 0 )); then
    [[ -n "${output}" ]] && printf '%s\n' "${output}" >/dev/tty
    READLINE_LINE="${orig_buf}"
    READLINE_POINT="${orig_point}"
    bind '"\C-x\C-a": ""'
  elif [[ "${output}" == __asksh_cancel__ ]]; then
    READLINE_LINE="${orig_buf}"
    READLINE_POINT="${orig_point}"
    bind '"\C-x\C-a": ""'
  elif [[ "${output}" == __asksh_execute__:* ]]; then
    READLINE_LINE="${output#__asksh_execute__:}"
    READLINE_POINT="${#READLINE_LINE}"
    bind '"\C-x\C-a": accept-line'
  elif [[ "${output}" == __asksh_insert__:* ]]; then
    READLINE_LINE="${output#__asksh_insert__:}"
    READLINE_POINT="${#READLINE_LINE}"
    bind '"\C-x\C-a": ""'
  elif [[ -n "${output}" ]]; then
    READLINE_LINE="${output}"
    READLINE_POINT="${#READLINE_LINE}"
    bind '"\C-x\C-a": ""'
  else
    READLINE_LINE="${orig_buf}"
    READLINE_POINT="${orig_point}"
    bind '"\C-x\C-a": ""'
  fi
}

_asksh_question_mark() {
  local orig_buf="${READLINE_LINE:-}"
  local orig_point="${READLINE_POINT:-0}"
  if [[ -z "${orig_buf}" || "${orig_buf}" == "?" ]]; then
    READLINE_LINE=""
    READLINE_POINT=0
    _asksh_run_inline "" 0 ""
  elif [[ "${orig_buf}" == *" " || "${orig_buf}" == *" ?" ]]; then
    local query_buf="${orig_buf%\?}"
    _asksh_run_inline "${orig_buf}" "${orig_point}" "${query_buf}"
  else
    READLINE_LINE="${orig_buf:0:orig_point}?${orig_buf:orig_point}"
    READLINE_POINT=$(( orig_point + 1 ))
    bind '"\C-x\C-a": ""'
  fi
}

_asksh_assist() {
  local orig_buf="${READLINE_LINE:-}"
  local orig_point="${READLINE_POINT:-0}"
  if [[ -z "${orig_buf}" || "${orig_buf}" == "?" ]]; then
    READLINE_LINE=""
    READLINE_POINT=0
    _asksh_run_inline "" 0 ""
  else
    local query_buf="${orig_buf%\?}"
    _asksh_run_inline "${orig_buf}" "${orig_point}" "${query_buf}"
  fi
}

if ((BASH_VERSINFO[0] >= 4)); then
  bind -x '"\C-x\C-q": _asksh_question_mark'
  bind -x '"\C-x\C-p": _asksh_assist'
  bind '"\C-x\C-a": ""'
  bind '"?": "\C-x\C-q\C-x\C-a"'
  bind '"\e?": "\C-x\C-p\C-x\C-a"'
fi`

const fishInit = `# asksh fish integration
set -g _asksh_cmd ""

function _asksh_preexec --on-event fish_preexec
  set -l cmd "$argv[1]"
  if not string match -rq '\S' -- "$cmd"
    set -g _asksh_cmd ""
    return
  end
  if string match -rq '^\s*asksh(\s|$)' -- "$cmd"
    set -g _asksh_cmd ""
    return
  end
  set -g _asksh_cmd "$cmd"
end

function _asksh_postexec --on-event fish_postexec
  set -l exit_code $status
  if not set -q _asksh_cmd[1]; or not string length -q -- "$_asksh_cmd"
    return
  end
  set -l cmd "$_asksh_cmd"
  set -g _asksh_cmd ""
  set -l dur_ms 0
  if set -q CMD_DURATION[1]; and string length -q -- "$CMD_DURATION"
    set dur_ms "$CMD_DURATION"
  end
  asksh record --shell fish --exit "$exit_code" --duration "$dur_ms" --cmd "$cmd" >/dev/null 2>&1 &
  disown $last_pid 2>/dev/null
end

function _asksh_run_inline --argument-names orig_buf orig_cursor query_buf
  printf '\033]133;C\007' >/dev/tty
  set -l output ""
  if string length -q -- "$query_buf"
    set output (ASKSH_SHELL=fish asksh inline --hook --buffer "$query_buf" 3>&1 1>&2 2>&3 | string collect)
  else
    set output (ASKSH_SHELL=fish asksh inline --hook 3>&1 1>&2 2>&3 | string collect)
  end
  set -l asksh_status $pipestatus[1]

  if test $asksh_status -ne 0
    if string length -q -- "$output"
      printf '%s\n' "$output" >/dev/tty
    end
    commandline -r -- "$orig_buf"
    commandline -C "$orig_cursor"
    commandline -f repaint
  else if string match --quiet -- '__asksh_cancel__' "$output"
    commandline -r -- "$orig_buf"
    commandline -C "$orig_cursor"
    commandline -f repaint
  else if string match --quiet -- '__asksh_execute__:*' "$output"
    set -l cmd (string replace "__asksh_execute__:" "" -- "$output" | string collect)
    commandline -r -- "$cmd"
    commandline -f repaint
    commandline -f execute
  else if string match --quiet -- '__asksh_insert__:*' "$output"
    set -l cmd (string replace "__asksh_insert__:" "" -- "$output" | string collect)
    commandline -r -- "$cmd"
    commandline -f repaint
  else if string length -q -- "$output"
    commandline -r -- "$output"
    commandline -f repaint
  else
    commandline -r -- "$orig_buf"
    commandline -C "$orig_cursor"
    commandline -f repaint
  end
end

function _asksh_question_mark
  set -l orig_buf (commandline -b | string collect)
  set -l orig_cursor (commandline -C)
  if not string length -q -- "$orig_buf"; or string match --quiet -- '?' "$orig_buf"
    commandline -r ""
    _asksh_run_inline "" 0 ""
  else if string match --quiet -- '* ' "$orig_buf"; or string match --quiet -- '* ?' "$orig_buf"
    set -l query_buf (string replace --regex '\?$' '' -- "$orig_buf" | string collect)
    _asksh_run_inline "$orig_buf" "$orig_cursor" "$query_buf"
  else if not contains -- "$fish_key_bindings" fish_vi_key_bindings fish_hybrid_key_bindings
    commandline -i "?"
  end
end

function _asksh_assist
  set -l orig_buf (commandline -b | string collect)
  set -l orig_cursor (commandline -C)
  if not string length -q -- "$orig_buf"; or string match --quiet -- '?' "$orig_buf"
    commandline -r ""
    _asksh_run_inline "" 0 ""
  else
    set -l query_buf (string replace --regex '\?$' '' -- "$orig_buf" | string collect)
    _asksh_run_inline "$orig_buf" "$orig_cursor" "$query_buf"
  end
end

bind "?" _asksh_question_mark
bind \e\? _asksh_assist`
