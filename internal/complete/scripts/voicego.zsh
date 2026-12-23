#compdef voicego
# zsh completion for voicego. Works both as an autoloaded $fpath file named
# _voicego and via eval "$(voicego completion zsh)" after compinit.

_voicego() {
    local -a committed values displays
    local response line value desc directive="none"
    local -i i first=1

    if (( CURRENT > 2 )); then
        committed=("${(@)words[2,CURRENT-1]}")
    fi

    response=$(voicego __complete --shell=zsh --current="$PREFIX" -- "${committed[@]}" 2>/dev/null) || response=""

    for line in "${(@f)response}"; do
        if (( first )); then
            first=0
            case "$line" in
                "# vgc1 file") directive="file" ;;
                "# vgc1 none") directive="none" ;;
                *) break ;;
            esac
            continue
        fi
        [[ -n "$line" ]] || continue
        if [[ "$line" == *$'\t'* ]]; then
            value="${line%%$'\t'*}"
            desc="${line#*$'\t'}"
        else
            value="$line"
            desc=""
        fi
        [[ -n "$value" ]] || continue
        values+=("$value")
        if [[ -n "$desc" ]]; then
            displays+=("$value -- $desc")
        else
            displays+=("$value")
        fi
    done

    if (( ${#values[@]} > 0 )); then
        compadd -d displays -a values
    fi

    if [[ "$directive" == "file" ]]; then
        if [[ "$PREFIX" == --*=* ]]; then
            compset -P '--*='
        fi
        _files
    fi
    return 0
}

if [[ "${funcstack[1]:-}" == "_voicego" ]]; then
    _voicego "$@"
else
    if (( $+functions[compdef] )); then
        compdef _voicego voicego
    fi
fi
