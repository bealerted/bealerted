# fish completion of ba-tool, written by "ba-tool completion fish". For this shell only:
#
#   ba-tool completion fish | source
#
# ba-tool gives the words, without reading a file or calling a server.

function __ba_tool_complete
    set -l words (commandline -opc)
    set -l last (commandline -ct)
    set -l program (string replace -r '^~' $HOME -- $words[1])
    set -l answer ($program __complete $words[2..-1] "$last" 2>/dev/null)
    if test "$answer[1]" = words
        test (count $answer) -gt 1; and printf '%s\n' $answer[2..-1]
        return
    end
    set -l option (string match -r '^-[^=]*=' -- $last)
    __fish_complete_path (string replace -r '^-[^=]*=' '' -- "$last") | string replace -r '^' -- "$option"
end

complete -c ba-tool -f -a '(__ba_tool_complete)'
