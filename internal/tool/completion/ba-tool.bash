# bash completion of ba-tool, written by "ba-tool completion bash". For this shell only:
#
#   source <(ba-tool completion bash)
#
# ba-tool gives the words, without reading a file or calling a server.

_ba_tool() {
	local line=$COMP_LINE words=() word blank i
	# bash also cuts the words at = and :, as in --output=json. Put them together again.
	for ((i = 0; i <= COMP_CWORD; i++)); do
		word=${COMP_WORDS[i]}
		blank=${line%%[![:space:]]*}
		line=${line#"$blank"}
		if ((i == COMP_CWORD)); then # Only what is before the cursor counts.
			local after=${COMP_LINE:COMP_POINT}
			line=${line%"$after"}
			((${#word} > ${#line})) && word=$line
		fi
		line=${line#"$word"}
		if ((i > 0)) && [[ -z $blank ]]; then
			words[${#words[@]} - 1]+=$word
		else
			words+=("$word")
		fi
	done

	local answer last=${words[${#words[@]} - 1]}
	COMPREPLY=()
	((${#words[@]} > 1)) || return
	answer=$("${1/#\~/$HOME}" __complete "${words[@]:1}" 2>/dev/null) || return
	# Without any word, bash completes a file, with its own rules for the quotes.
	[[ $answer == files* ]] && return
	compopt +o default 2>/dev/null

	# bash only replaces what is after the last = or :.
	local cut=
	[[ $last == *[=:]* ]] && cut=${last%"${last##*[=:]}"}
	while IFS=$'\t' read -r word _; do
		COMPREPLY+=("${word#"$cut"}")
	done < <(tail -n +2 <<<"$answer")
	[[ -n ${COMPREPLY[0]-} ]] || COMPREPLY=()
}

complete -o default -F _ba_tool ba-tool
