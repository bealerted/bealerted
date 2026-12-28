#compdef ba-tool
# zsh completion of ba-tool, written by "ba-tool completion zsh". For this shell only, after compinit:
#
#   source <(ba-tool completion zsh)
#
# ba-tool gives the words, without reading a file or calling a server.

_ba-tool() {
	local answer line text
	local -a lines words_found
	answer=$(${(Q)~words[1]} __complete "${(@Q)words[2,CURRENT-1]}" "${(Q)PREFIX}" 2>/dev/null) || {
		_files
		return
	}
	lines=("${(@f)answer}")
	if [[ $lines[1] == files ]]; then
		[[ $PREFIX == -*=* ]] && compset -P 1 '*='
		_files
		return
	fi
	for line in "${(@)lines[2,-1]}"; do
		text=${line%%$'\t'*}
		words_found+=("${text//:/\\:}:${line#*$'\t'}")
	done
	_describe -V 'ba-tool' words_found
}

if [[ $funcstack[1] == _ba-tool ]]; then
	_ba-tool "$@"
else
	compdef _ba-tool ba-tool
fi
