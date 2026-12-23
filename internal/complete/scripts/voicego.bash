# bash completion for voicego (bash 4+). Source this file or install it as
# ~/.local/share/bash-completion/completions/voicego.
_voicego_complete() {
    local -a logical=() committed=() reply=()
    local current="" raw_current="" response="" line value f
    local directive="none" inline_prefix="" value_prefix="" path_prefix=""
    local -i i=1 cword=$COMP_CWORD await=0 first=1 split_inline=0 last=0

    COMPREPLY=()
    if (( cword < 1 )); then
        return 0
    fi

    raw_current="${COMP_WORDS[cword]:-}"

    # Reconstruct logical words from COMP_WORDS[1..COMP_CWORD]. Bash splits
    # --flag=value at COMP_WORDBREAKS (`=`): join "--flag", "=" and the
    # following value token back into one logical word.
    while (( i <= cword )); do
        local t="${COMP_WORDS[i]}"
        if (( await )); then
            if [[ -z "$t" && i -eq cword ]]; then
                # Cursor is after a space following `--flag=`.
                await=0
                logical+=("$t")
                i+=1
                continue
            fi
            last=$(( ${#logical[@]} - 1 ))
            logical[last]="${logical[last]}${t}"
            await=0
            i+=1
            continue
        fi
        if [[ "$t" == =* && ${#logical[@]} -gt 0 ]]; then
            last=$(( ${#logical[@]} - 1 ))
            if [[ "${logical[last]}" == --[!-]* ]]; then
                logical[last]="${logical[last]}${t}"
                if [[ "$t" == "=" ]]; then
                    await=1
                fi
                i+=1
                continue
            fi
        fi
        logical+=("$t")
        i+=1
    done

    if (( ${#logical[@]} == 0 )); then
        return 0
    fi
    last=$(( ${#logical[@]} - 1 ))
    current="${logical[last]}"
    if (( last > 0 )); then
        committed=("${logical[@]:0:last}")
    fi

    # If readline broke the current word at `=`, COMPREPLY replaces only the
    # value part; the `--flag=` prefix stays on the command line.
    if [[ "$current" == --*=* ]]; then
        if [[ "$raw_current" != *=* || "$raw_current" == "=" ]]; then
            split_inline=1
            inline_prefix="${current%%=*}="
            value_prefix="${current#*=}"
        fi
    fi

    response=$(voicego __complete --shell=bash --current="$current" -- "${committed[@]}" 2>/dev/null) || response=""

    if [[ -n "$response" ]]; then
        while IFS= read -r line; do
            if (( first )); then
                first=0
                case "$line" in
                    "# vgc1 file") directive="file" ;;
                    "# vgc1 none") directive="none" ;;
                    *) directive="none"; break ;;
                esac
                continue
            fi
            value="${line%%$'\t'*}"
            [[ -n "$value" ]] || continue
            reply+=("$value")
        done <<< "$response"
    fi

    if (( split_inline )); then
        local -a stripped=()
        for value in "${reply[@]}"; do
            stripped+=("${value#"$inline_prefix"}")
        done
        reply=("${stripped[@]}")
    fi

    if [[ "$directive" == "file" ]]; then
        local -a files=()
        if (( split_inline )); then
            path_prefix="$value_prefix"
        elif [[ "$current" == --*=* ]]; then
            path_prefix="${current#*=}"
        else
            path_prefix="$current"
        fi
        mapfile -t files < <(compgen -f -- "$path_prefix" 2>/dev/null)
        for f in "${files[@]}"; do
            [[ -n "$f" ]] || continue
            if (( split_inline )); then
                reply+=("$f")
            elif [[ "$current" == --*=* ]]; then
                reply+=("${current%%=*}=$f")
            else
                reply+=("$f")
            fi
        done
        compopt -o filenames 2>/dev/null
    fi

    COMPREPLY=("${reply[@]}")
    return 0
}

complete -F _voicego_complete voicego
