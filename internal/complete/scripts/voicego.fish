# fish completion for voicego. Source this file or install it as
# ~/.config/fish/completions/voicego.fish.

function __voicego_complete
    set -l tokens (commandline -opc)
    if set -q tokens[1]
        set -e tokens[1]
    end
    set -l current (commandline -ct)

    set -l response (voicego __complete --shell=fish --current="$current" -- $tokens 2>/dev/null)
    if not set -q response[1]
        return
    end

    set -l directive none
    switch $response[1]
        case '# vgc1 file'
            set directive file
        case '# vgc1 none'
            set directive none
        case '*'
            return
    end

    set -l i 2
    while test $i -le (count $response)
        set -l line $response[$i]
        if test -n "$line"
            printf '%s\n' $line
        end
        set i (math $i + 1)
    end

    if test "$directive" = file
        if functions -q __fish_complete_path
            set -l flagprefix ""
            set -l pathprefix $current
            if string match -q -- '--*=*' $current
                set flagprefix (string replace -r -- '^(--[^=]*=).*' '$1' $current)
                set pathprefix (string replace -r -- '^--[^=]*=' '' $current)
            end
            for line in (__fish_complete_path $pathprefix 2>/dev/null)
                printf '%s%s\n' $flagprefix $line
            end
        end
    end
    return
end

complete -e -c voicego
complete -c voicego -f -a '(__voicego_complete)'
