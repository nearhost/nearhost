#!/bin/sh
# nearhost.sh is how the nearhost skill talks to Nearhost: the agent API on
# ~/.nearhost/<id>.sock, which Nearhost serves on the laptop it runs on and
# forwards to each server it is connected to. On a Windows server, whose
# sshd forwards no socket, it forwards a loopback port instead, named in
# ~/.nearhost/<id>.addr. It needs only sh and curl.
#
#   nearhost.sh socket                                  find Nearhost
#   nearhost.sh use <socket>                            use that Nearhost for this session
#   nearhost.sh status [--all] [path]                   the project holding path
#   nearhost.sh propose [--web N] [--name X] [path]     ask to add the project
#   nearhost.sh wait <id>                               wait up to 50s for the answer
#   nearhost.sh doctor [path]                           check how the project is served
#   nearhost.sh reload [path]                           make Nearhost re-read .nearhostrc
#   nearhost.sh passthrough <port> [--label X] [--on H] open a server's port on the laptop
#   nearhost.sh passthrough-wait <id> [--on H]          wait up to 50s for the answer
#   nearhost.sh passthrough-close --session <id> | <id> [--on H]
#                                                       close a session's passthroughs, or one
#   nearhost.sh open <path> [--label X]                 open a document in the user's browser
#   nearhost.sh open-wait <id>                          wait up to 50s for the answer
#   nearhost.sh show <file>... [--title X] [--caption X]...
#                                                       show images, video and audio; each
#                                                       caption goes after its file
#   nearhost.sh show-wait <id>                          wait up to 50s for the answer
#   nearhost.sh notify <title> [--body X] [--link URL]  send the user a notification
#       [--priority low|normal|high] [--key K]
#
# It prints the API's JSON. Exit status: 0 done, 1 refused or failed,
# 2 no Nearhost reachable, no curl to reach it with or no token it accepts, 3 Nearhost has no page or window to ask the user in, 4 Nearhost
# answers from several machines and no app is open on any, so the user chooses, 5 API mismatch or a call this Nearhost lacks, 6 declined
# by the user, or refused as the user declined one moments ago, 7 expired, 8 superseded: the change waited on no longer waits.
# passthrough-close always exits 0: it runs when a session ends.
#
# --on H runs the command on H, an SSH host this machine reaches, where the
# dev server runs: the script sends itself there and Nearhost lists the
# passthrough under that server. A Windows host, which has no sh, gets
# nearhost.ps1, from beside this script, instead. When SSH cannot reach H,
# it exits 2.

set -u

API=1

# SHOW_PATHS is set by show: the absolute paths of its files, one a line.
SHOW_PATHS=""

# nothing_shown ends what the script says with the paths of the files show
# was given, for the agent to give the user.
nothing_shown() {
	printf '%s\n' "Nothing was shown. Tell the user the files are at:" "$SHOW_PATHS" >&2
}

die() {
	code=$1
	shift
	printf '%s\n' "$*" >&2
	# DOCUMENT is set by open, which must leave the agent with the path to
	# give the user when Nearhost cannot show it.
	if [ -n "${DOCUMENT:-}" ]; then
		case $code in
		2) if [ -n "${DENIED:-}" ]; then
			printf '%s\n' "Nothing was opened. Tell the user the document is at $DOCUMENT." >&2
		elif [ "${1#curl}" = "$1" ]; then
			printf '%s\n' "Nearhost isn't running or connected, so nothing was opened. Tell the user the document is at $DOCUMENT." >&2
		fi ;;
		3 | 5) printf '%s\n' "Nothing was opened. Tell the user the document is at $DOCUMENT." >&2 ;;
		esac
	fi
	if [ -n "$SHOW_PATHS" ]; then
		case $code in
		2 | 3 | 5) nothing_shown ;;
		esac
	fi
	# SOFT is set by passthrough-close, which always exits 0.
	[ -n "${SOFT:-}" ] && exit 0
	exit "$code"
}

# field NAME JSON prints the last top-level NAME in JSON. The API writes
# objects with their keys sorted and nests only the project, which sorts
# before the fields read here, so the last match is the top-level one.
field() {
	printf '%s' "$2" | sed -n "s/.*\"$1\":\"\{0,1\}\([^\",}]*\)\"\{0,1\}.*/\1/p"
}

# text_field NAME JSON prints the first string NAME in JSON in full, where
# field stops at the first comma. Of the escapes, \n, \t and \r become a
# space, as do \u2028 and \u2029; \u003c, \u003e and \u0026 (the ones Go's
# JSON encoder writes) become <, > and &. Any other escape drops its
# backslash and keeps the rest.
text_field() {
	printf '%s' "$2" | NAME=$1 awk '{
		key = "\"" ENVIRON["NAME"] "\":\""
		i = index($0, key)
		if (!i)
			next
		s = substr($0, i + length(key))
		out = ""
		while (s != "") {
			c = substr(s, 1, 1)
			if (c == "\"")
				break
			if (c == "\\") {
				s = substr(s, 2)
				c = substr(s, 1, 1)
				if (c == "n" || c == "t" || c == "r")
					c = " "
				else if (c == "u") {
					u = tolower(substr(s, 2, 4))
					if (u == "003c" || u == "003e" || u == "0026" || u == "2028" || u == "2029") {
						c = (u == "003c") ? "<" : (u == "003e") ? ">" : (u == "0026") ? "&" : " "
						s = substr(s, 5)
					}
				}
			}
			out = out c
			s = substr(s, 2)
		}
		print out
		exit
	}'
}

# call SOCKET SECONDS CURL-ARGS... sets STATUS and BODY, or fails when
# nothing answers on SOCKET, leaving curl's exit status in CURL_RC: 28 is a
# timeout, which a socket that is there but slow gives. A Nearhost on Windows answers only requests
# with its token, which it leaves beside the socket as a header line: curl
# reads it from the file, so the token never shows on a command line.
# SOCKET may be an address file, as on a Windows server, which names a port
# on 127.0.0.1: the calls go there in place of http://nearhost/, never
# through a proxy, which would be given the token.
call() {
	sock=$1
	limit=$2
	shift 2
	CURL_RC=0
	case $sock in
	*.addr)
		headers=${sock%.addr}.token
		call_addr=""
		{ IFS= read -r call_addr <"$sock"; } 2>/dev/null || [ -n "$call_addr" ] || return 1
		call_addr=$(printf '%s' "$call_addr" | tr -d '\r')
		# Only a loopback port: the token goes nowhere else.
		case $call_addr in
		127.0.0.1:[0-9]*) ;;
		*) return 1 ;;
		esac
		case ${call_addr#127.0.0.1:} in
		*[!0-9]*) return 1 ;;
		esac
		for call_arg do
			shift
			case $call_arg in
			http://nearhost/*) call_arg="http://$call_addr/${call_arg#http://nearhost/}" ;;
			esac
			set -- "$@" "$call_arg"
		done
		set -- --noproxy '*' "$@"
		;;
	*)
		headers=${sock%.sock}.token
		set -- --unix-socket "$sock" "$@"
		;;
	esac
	if [ -r "$headers" ]; then
		set -- -H "@$headers" "$@"
	fi
	out=$(curl -sS --max-time "$limit" -w '\n%{http_code}' "$@" 2>/dev/null) || {
		CURL_RC=$?
		return 1
	}
	STATUS=$(printf '%s\n' "$out" | tail -n 1)
	BODY=$(printf '%s\n' "$out" | sed '$d')
}

# no_nearhost says what to do when no Nearhost answers here.
no_nearhost() {
	# A session's close run by --on: with no Nearhost here, its passthroughs
	# ended with that Nearhost's connection, so there is nothing to close.
	[ -n "${NONE_OK:-}" ] && exit 0
	# An address file is left only on a Windows server, whose agents may
	# run without ssh, as through Herdr: it is a server all the same.
	server=""
	for nn_a in "$HOME"/.nearhost/*.addr; do
		[ -f "$nn_a" ] && server=1 && break
	done
	if [ -n "${SSH_CONNECTION:-}" ] || [ -n "$server" ]; then
		host=$(hostname 2>/dev/null | cut -d. -f1)
		if [ -n "${PASSPORT:-}" ]; then
			die 2 "Nearhost isn't connected to this server. On your laptop, select ${host:-<server>} in Nearhost and press c, then ask again. Or forward it yourself: ssh -N -L $PASSPORT:localhost:$PASSPORT ${host:-<server>}"
		fi
		# Nearhost forwards its socket only while it holds a connection to
		# the server, which it makes when one of the server's projects starts
		# or when the user connects it.
		die 2 "No Nearhost reaches this server. On your laptop, start nearhost there and connect this server: $(connect_steps "${host:-<server>}") If this server is not in Nearhost yet, run this on the laptop instead: nearhost add --server ${host:-<server>} ${TARGET:-$(native "$PWD")}"
	fi
	if command -v nearhost >/dev/null 2>&1; then
		die 2 "Nearhost is not running on this machine. Run: nearhost add <path>, then start nearhost to serve it."
	fi
	# No ssh, and no nearhost command: this is a server an agent reaches some
	# other way, such as a remote session of its own, or a machine without
	# Nearhost. The script cannot tell which, so it says both.
	host=$(hostname 2>/dev/null | cut -d. -f1)
	die 2 "No Nearhost reaches this machine. If you reach it from a laptop that runs Nearhost, connect it there: start nearhost, $(connect_steps "${host:-<server>}") Then ask again. If ${host:-this machine} is not in Nearhost yet, run this on the laptop: nearhost add --server ${host:-<server>} ${TARGET:-$(native "$PWD")}. To serve projects on this machine itself, install Nearhost here: https://nearhost.dev/docs/"
}

# connect_steps says how to connect the server called $1 in Nearhost: from
# its row, or from the first screen while there is nothing to serve.
connect_steps() {
	printf 'select %s and press c, or, while Nearhost has nothing to serve, press c on its first screen and choose %s.' "$1" "$1"
}

# no_token exits 2 with what a Nearhost that wants a token said when the
# request had none it accepts: the error in BODY, a 401's.
no_token() {
	DENIED=1
	msg=$(text_field error "$BODY")
	die 2 "${msg:-this request has no valid Nearhost token: update the Nearhost skill on this machine}"
}

# flag NAME JSON prints 1 when JSON's top-level NAME is true, else 0, as
# for an older Nearhost without NAME. Within a string, a quote is escaped,
# so NAME there does not count.
flag() {
	case $2 in
	*"{\"$1\":true,"* | *"{\"$1\":true}"* | *",\"$1\":true,"* | *",\"$1\":true}"*) echo 1 ;;
	*) echo 0 ;;
	esac
}

# pick_core chooses among the Nearhosts in cores, found by find_socket,
# most likely first: the laptop's, forwarded over SSH, then by machine, and
# sets ORDER to their numbers in that order. The one with an app open wins,
# or the first of several; with none open, it exits 4 with the choices, but
# for a follow-up by id (FOLLOW set), which takes the first: follow_id then
# looks for the id on each.
pick_core() {
	tab=$(printf '\t')
	cores=$(printf '%s' "$cores" | LC_ALL=C sort -t "$tab" -k1,1 -k2,2 -k6)
	ORDER=$(printf '%s\n' "$cores" | cut -f5 | tr '\n' ' ')
	opened=$(printf '%s\n' "$cores" | awk -F "$tab" '$3 == 1 { n++ } END { print n + 0 }')
	if [ "$opened" -eq 0 ] && [ -n "${FOLLOW:-}" ]; then
		num=$(printf '%s\n' "$cores" | sed -n '1p' | cut -f5)
		eval "SOCK=\$sock_$num HELLO=\$hello_$num"
		return
	fi
	if [ "$opened" -gt 0 ]; then
		choice=$(printf '%s\n' "$cores" | awk -F "$tab" '$3 == 1 { print; exit }')
		kind=$(printf '%s\n' "$choice" | cut -f1)
		machine=$(printf '%s\n' "$choice" | cut -f2)
		num=$(printf '%s\n' "$choice" | cut -f5)
		eval "SOCK=\$sock_$num HELLO=\$hello_$num"
		# The socket ends the line, to tell it from another of the same name.
		if [ "$opened" -eq 1 ]; then
			printf 'Using Nearhost on %s: its app is open. NEARHOST_SOCKET=%s\n' "$machine" "$SOCK" >&2
		else
			apps=both
			[ "$opened" -gt 2 ] && apps=several
			laptop=""
			[ "$kind" = 0 ] && laptop=", the laptop"
			printf 'Using Nearhost on %s%s: apps are open on %s. NEARHOST_SOCKET=%s\n' "$machine" "$laptop" "$apps" "$SOCK" >&2
		fi
		return
	fi
	either=either
	[ "$found" -gt 2 ] && either=any
	if [ -n "${REMOTE:-}" ]; then
		# The agent cannot choose one here: NEARHOST_SOCKET and use stay on
		# its own machine. An app opened on one makes the choice.
		here=$(hostname 2>/dev/null | cut -d. -f1)
		printf "Nearhost answers on %s from %s machines, and --on cannot choose between them: no app or interface is open on %s. Ask the user to open Nearhost's app or page on the one to use, then ask again.\n" \
			"${here:-this server}" "$found" "$either" >&2
	else
		printf 'Nearhost answers here from %s machines, and no app or interface is open on %s. Ask the user which to use:\n' "$found" "$either" >&2
	fi
	printf '%s\n' "$cores" | REMOTE=${REMOTE:-} awk -F "$tab" '{
		path = $6
		for (i = 7; i <= NF; i++)
			path = path FS $i
		if ($1 == 0)
			how = "the laptop, over SSH"
		else if ($4 == 1)
			how = "this machine, networked, for a paired device such as a tablet"
		else
			how = "this machine"
		if (ENVIRON["REMOTE"] != "")
			printf "%d. %s (%s)\n", NR, $2, how
		else
			printf "%d. %s (%s): NEARHOST_SOCKET=%s\n", NR, $2, how, path
	}' >&2
	[ -n "${SOFT:-}" ] && exit 0
	exit 4
}

# chosen_file prints where use keeps the Nearhost chosen for the agent's
# session, or fails without a session. Run by --on, there is none here.
chosen_file() {
	[ -z "${REMOTE:-}" ] || return 1
	cf_sid=$(session)
	plain_word "$cf_sid" || return 1
	printf '%s/chosen/%s' "$(state_dir)" "$cf_sid"
}

# use_chosen sets SOCK and HELLO to the Nearhost chosen for this session
# while it answers. One that no longer does is forgotten, saying so, and it
# fails, as it does with none chosen.
use_chosen() {
	cf=$(chosen_file) || return 1
	[ -f "$cf" ] || return 1
	chosen=""
	IFS= read -r chosen <"$cf" || :
	if [ -n "$chosen" ] && call "$chosen" 2 http://nearhost/v1 && [ "$STATUS" = 200 ]; then
		SOCK=$chosen
		HELLO=$BODY
		return 0
	fi
	rm -f "$cf"
	printf 'The Nearhost chosen for this session no longer answers on %s, so the script looks for Nearhost again.\n' "$chosen" >&2
	return 1
}

# find_socket sets SOCK and HELLO, the answer to GET /v1, or exits. It
# takes NEARHOST_SOCKET, then the Nearhost chosen for this session with use,
# then the one Nearhost that answers in ~/.nearhost, or picks among several.
# Each that answers is numbered: sock_<n> and hello_<n>, in ORDER.
find_socket() {
	command -v curl >/dev/null 2>&1 || die 2 "curl is needed to reach Nearhost and is not installed here. Install curl, then run this again."
	ORDER=""
	if [ -n "${NEARHOST_SOCKET:-}" ]; then
		if ! call "$NEARHOST_SOCKET" 2 http://nearhost/v1; then
			die 2 "Nothing answers on NEARHOST_SOCKET ($NEARHOST_SOCKET). Unset it to look in ~/.nearhost."
		fi
		[ "$STATUS" = 401 ] && no_token
		[ "$STATUS" = 200 ] || die 2 "Nothing answers on NEARHOST_SOCKET ($NEARHOST_SOCKET). Unset it to look in ~/.nearhost."
		SOCK=$NEARHOST_SOCKET
		HELLO=$BODY
	elif use_chosen; then
		# A follow-up by id may be for an id another Nearhost issued, as
		# before the choice: follow_id looks on the others when the chosen
		# one does not know it.
		if [ -n "${FOLLOW:-}" ]; then
			sock_1=$SOCK hello_1=$HELLO
			ORDER=1
			n=1
			for s in "$HOME"/.nearhost/*.sock "$HOME"/.nearhost/*.addr; do
				is_core "$s" || continue
				[ "$s" = "$SOCK" ] && continue
				call "$s" 2 http://nearhost/v1 && [ "$STATUS" = 200 ] || continue
				n=$((n + 1))
				eval "sock_$n=\$s hello_$n=\$BODY"
				ORDER="$ORDER $n"
			done
			SOCK=$sock_1 HELLO=$hello_1
		fi
	else
		found=0
		# cores holds a line for each Nearhost that answers: forwarded (0,
		# the laptop's, over SSH) or this machine's own (1), its machine up
		# to the first dot, whether an app is open on it, whether it is
		# networked, its number and its socket, which comes last as it may
		# hold any character.
		cores=""
		# denied holds the answer of a socket that wants a token this
		# machine lacks. It is the one to report only when no other
		# socket answers.
		denied=""
		for s in "$HOME"/.nearhost/*.sock "$HOME"/.nearhost/*.addr; do
			is_core "$s" || continue
			# Sockets that do not answer are left by runs that have ended,
			# as are address files whose port nothing answers on.
			call "$s" 2 http://nearhost/v1 || continue
			if [ "$STATUS" = 401 ]; then
				denied=$BODY
				continue
			fi
			[ "$STATUS" = 200 ] || continue
			found=$((found + 1))
			SOCK=$s
			HELLO=$BODY
			eval "sock_$found=\$s hello_$found=\$BODY"
			kind=0
			[ "$(field origin "$BODY")" = local ] && kind=1
			machine=$(text_field machine "$BODY")
			[ -n "$machine" ] || machine=$(text_field laptop "$BODY")
			machine=${machine%%.*}
			cores="$cores$kind	${machine:-?}	$(flag attached "$BODY")	$(flag networked "$BODY")	$found	$s
"
		done
		case $found in
		0)
			if [ -n "$denied" ]; then
				BODY=$denied
				no_token
			fi
			no_nearhost
			;;
		1) ORDER=1 ;;
		*) pick_core ;;
		esac
	fi
	api=$(field api "$HELLO")
	if [ "$api" != "$API" ]; then
		laptop=$(field laptop "$HELLO")
		if [ "${api:-0}" -gt "$API" ] 2>/dev/null; then
			die 5 "Nearhost on $laptop speaks API $api and this skill speaks $API: update the nearhost plugin."
		fi
		die 5 "Nearhost on $laptop speaks API ${api:-?} and this skill speaks $API: update Nearhost on $laptop."
	fi
}

# several succeeds for a follow-up by id (FOLLOW set) with more than one
# Nearhost answering, which follow_id looks for the id on in turn.
several() {
	[ -n "${FOLLOW:-}" ] || return 1
	case $ORDER in
	*[0-9]" "*[0-9]*) return 0 ;;
	esac
	return 1
}

# follow_id SECONDS CURL-ARGS... makes a call on an id, such as a wait: on
# the Nearhost find_socket took, then, while the answer is a 404, as from
# one that does not know the id, on each other that answered, in ORDER. It
# leaves SOCK and HELLO on the one that knew it, or STATUS and BODY as the
# first answered. It fails when the first does not answer.
follow_id() {
	call "$SOCK" "$@" || return 1
	[ "$STATUS" = 404 ] || return 0
	fi_status=$STATUS
	fi_body=$BODY
	fi_sock=""
	for fi_n in $ORDER; do
		eval "fi_sock=\$sock_$fi_n"
		[ "$fi_sock" = "$SOCK" ] && continue
		call "$fi_sock" "$@" || continue
		if [ "$STATUS" != 404 ]; then
			SOCK=$fi_sock
			eval "HELLO=\$hello_$fi_n"
			return 0
		fi
	done
	STATUS=$fi_status
	BODY=$fi_body
}

# has CAP succeeds when this Nearhost lists CAP in its capabilities. An older
# Nearhost has no such list, which counts as lacking every one.
has() {
	caps=$(printf '%s' "$HELLO" | sed -n 's/.*"capabilities":\[\([^]]*\)\].*/\1/p')
	case $caps in
	*\"$1\"*) return 0 ;;
	esac
	return 1
}

# need CAP exits 5 unless this Nearhost has CAP.
need() {
	has "$1" || die 5 "Nearhost on $(field laptop "$HELLO") doesn't support $1 yet: update Nearhost there."
}

# absolute PATH prints PATH as an absolute directory, as the shell sees it:
# a symlink on the way stays.
absolute() {
	(cd "$1" 2>/dev/null && pwd) || die 1 "$1 is not a directory here."
}

# resolved PATH prints PATH as an absolute directory with its symlinks
# resolved. The project may be in Nearhost's config either way.
resolved() {
	(cd "$1" 2>/dev/null && pwd -P)
}

# native PATH prints the absolute PATH as Nearhost knows it. Git Bash on
# Windows sees C:\Users\x as /c/Users/x, which the core does not take, so
# there it goes as C:/Users/x: from cygpath, or Git Bash's pwd -W. Elsewhere,
# and when neither can say, PATH goes as it is.
native() {
	case $(uname -s 2>/dev/null) in
	MINGW* | MSYS* | CYGWIN*) ;;
	*)
		printf '%s' "$1"
		return
		;;
	esac
	case $1 in
	/*) ;;
	*)
		printf '%s' "$1"
		return
		;;
	esac
	np=""
	if command -v cygpath >/dev/null 2>&1; then
		np=$(cygpath -m "$1" 2>/dev/null) || np=""
	fi
	if [ -z "$np" ]; then
		np=$( (cd "$1" 2>/dev/null && pwd -W) 2>/dev/null) || np=""
	fi
	printf '%s' "${np:-$1}"
}

# quote STRING prints STRING as a JSON string. awk reads it from the
# environment, which leaves backslashes as they are, and escapes it a
# character at a time: awks disagree on backslashes in gsub's replacement,
# and mawk 1.3.4 20200120, Debian 12's and Ubuntu 22.04's, gets them wrong.
# Every other control character goes as \u00XX, as JSON requires.
quote() {
	QUOTE=$1 awk 'BEGIN {
		for (i = 1; i < 32; i++) ctl[sprintf("%c", i)] = sprintf("\\u%04x", i)
		s = ENVIRON["QUOTE"]
		out = ""
		for (i = 1; i <= length(s); i++) {
			c = substr(s, i, 1)
			if (c == "\\") c = "\\\\"
			else if (c == "\"") c = "\\\""
			else if (c == "\t") c = "\\t"
			else if (c == "\n") c = "\\n"
			else if (c == "\r") c = "\\r"
			else if (c in ctl) c = ctl[c]
			out = out c
		}
		printf "\"%s\"", out
	}'
}

# utf8 STRING succeeds when STRING is UTF-8, as JSON must be. It reads the
# bytes as numbers, as awks differ on what is not ASCII.
utf8() {
	printf '%s' "$1" | od -An -v -tu1 | awk '{
		for (i = 1; i <= NF; i++) {
			b = $i + 0
			if (more) {
				if (b < low || b > high) { bad = 1; exit }
				more--
				low = 128
				high = 191
			} else if (b >= 128) {
				if (b < 194 || b > 244) { bad = 1; exit }
				more = b < 224 ? 1 : b < 240 ? 2 : 3
				# The byte after these four has less room: no longer form
				# than needed, no surrogate, nothing past U+10FFFF.
				low = b == 224 ? 160 : b == 240 ? 144 : 128
				high = b == 237 ? 159 : b == 244 ? 143 : 191
			}
		}
	}
	END { exit (bad || more) }'
}

# quoted WHAT VALUE sets QUOTED to VALUE as a JSON string. It exits 1, naming
# it WHAT, for one that is not UTF-8, or too long for quote, which passes it
# to awk in the environment.
quoted() {
	utf8 "$2" || die 1 "$1 is not valid UTF-8, so it was not sent."
	# The shell says "Argument list too long" itself, which says no more.
	QUOTED=$(quote "$2" 2>/dev/null) || die 1 "$1 is too long to send."
}

# json_field NAME VALUE adds the string VALUE, unless it is empty, to the
# members of a JSON object in JSON, as quoted does.
json_field() {
	[ -n "$2" ] || return 0
	quoted "The notification's text" "$2"
	JSON="$JSON${JSON:+,}\"$1\":$QUOTED"
}

# approve_link prints on stderr where the user can answer the request in
# BODY, a 202, on Nearhost's page, when the API gave the link. On a
# networked core it gives the page's network address alone, which opens on
# the user's other devices; an older core gives it in network_approve_url
# only. For a proposal to add a project, which the page cannot accept, it
# gives the advice and the link to decline it. It returns.
approve_link() {
	url=$(text_field network_approve_url "$BODY")
	[ -n "$url" ] || url=$(text_field approve_url "$BODY")
	[ -n "$url" ] || return 0
	laptop=$(field laptop "$HELLO")
	advice=""
	[ "${1:-}" = add ] && advice=$(text_field advice "$BODY")
	if [ -n "$advice" ]; then
		printf '%s Or decline it at %s\n' "$advice" "$url" >&2
	else
		printf 'Answer in Nearhost on %s, or open %s\n' "$laptop" "$url" >&2
	fi
}

# answer prints BODY and exits for STATUS: 0 for success, otherwise with the
# API's error. It gives the link to answer a 202 first, as approve_link does
# for KIND.
answer() {
	printf '%s\n' "$BODY"
	[ "$STATUS" = 202 ] && approve_link "${1:-}"
	case $STATUS in
	2??) exit 0 ;;
	409) exit 3 ;;
	*) exit 1 ;;
	esac
}

# held_back exits 6 when Nearhost refused the request because the user said
# No to one of its KIND from this machine moments ago, printing BODY and
# saying when the agent may ask again. It never asks again by itself.
# Otherwise it returns.
held_back() {
	[ "$STATUS" = 429 ] || return 0
	n=$(text_field error "$BODY" | sed -n 's/^refused; ask again in \([0-9][0-9]*\) s$/\1/p')
	[ -n "$n" ] || return 0
	printf '%s\n' "$BODY"
	# A No to a document holds back media too, and the other way round.
	# Nearhost doesn't say here which of them it was.
	hb_what=$1
	[ "$1" != passthrough ] && has media && hb_what="document or media"
	if [ -n "${DOCUMENT:-}" ]; then
		said_no "The user said No to a $hb_what from this machine in Nearhost, so nothing was opened." "$n" " Tell the user the document is at $DOCUMENT."
	fi
	said_no "The user said No to a $hb_what from this machine in Nearhost." "$n"
}

# held exits 6 for a request in BODY that Nearhost ended without asking,
# as the user said No to another of its KIND from this machine, saying when
# the agent may ask again. It returns for any other. Nearhost's reason says
# what the No was to, as one to a document ends requests for media too, and
# the other way round.
held() {
	[ "$(field held "$BODY")" = true ] || return 0
	h_what=$1
	case $(text_field reason "$BODY") in
	*"another document request"*) h_what=document ;;
	*"another media request"*) h_what="request to show media" ;;
	esac
	said_no "The user said No to another $h_what from this machine in Nearhost, so this one was not asked." "$(field retry_after "$BODY")"
}

# said_no exits 6 saying WHAT, that the agent must not ask again by itself,
# and when it may if the user asks, which is after N seconds, then AFTER.
said_no() {
	if [ "${2:-0}" -gt 0 ] 2>/dev/null; then
		printf '%s\n' "$1 Do not ask again on your own; if the user asks you to, ask again in $2 seconds or later.${3:-}" >&2
	else
		printf '%s\n' "$1 Do not ask again on your own; if the user asks you to, you may ask again now.${3:-}" >&2
	fi
	[ -n "$SHOW_PATHS" ] && nothing_shown
	exit 6
}

# requester prints who is asking: claude-code inside Claude Code, otherwise
# agent. Codex documents no variable to tell it by, so it sends agent. Run
# by --on, it is the requester the agent's machine sent.
requester() {
	if [ -n "${REMOTE:-}" ]; then
		printf '%s' "$REMOTE_REQUESTER"
	elif [ "${CLAUDECODE:-}" = 1 ]; then
		printf 'claude-code'
	else
		printf 'agent'
	fi
}

# session prints the agent's session ID: Claude Code's, or, run by --on, the
# one the agent's machine sent.
session() {
	if [ -n "${REMOTE:-}" ]; then
		printf '%s' "$REMOTE_SESSION"
	else
		printf '%s' "${CLAUDE_CODE_SESSION_ID:-}"
	fi
}

# sq STRING prints STRING single-quoted for a POSIX shell, each ' in it
# written as '\'', so sh -s on the other end of ssh reads it byte for byte.
sq() {
	rest=$1
	done_=""
	while :; do
		case $rest in
		*\'*)
			done_="$done_${rest%%\'*}'\\''"
			rest=${rest#*\'}
			;;
		*) break ;;
		esac
	done
	printf "'%s%s'" "$done_" "$rest"
}

# good_host HOST succeeds when HOST is an SSH host name that ssh cannot read
# as an option: letters, digits, dot, underscore, @ and dash, not starting
# with a dash.
good_host() {
	case $1 in
	'' | -* | *[!A-Za-z0-9._@-]*) return 1 ;;
	esac
}

# check_host HOST exits 1 unless HOST is a good_host.
check_host() {
	good_host "$1" || die 1 "--on needs the SSH host the dev server runs on, such as: --on apollo"
	[ -z "${REMOTE:-}" ] || die 1 "--on cannot be used on a host reached with --on"
}

# run_on HOST CMD ARGS... runs this script's CMD ARGS on HOST over SSH, with
# the requester and session from here, and exits with its status. Its
# output passes through, but for an SSH failure, which exits 2. When CMD
# opened a passthrough there, or asked for one, the session's marker here
# gains HOST, so the session's end closes it. A Windows host, which has no
# sh, runs nearhost.ps1 instead, with run_windows.
run_on() {
	host=$1
	shift
	check_host "$host"
	[ -f "$0" ] && [ -r "$0" ] || die 1 "--on needs this script as a file to send, not $0"
	ssh=$(command -v ssh 2>/dev/null) || ssh=""
	[ -n "$ssh" ] || die 2 "ssh is needed for --on and is not installed here."
	# The marker names the ssh that opened the passthrough, to close it the
	# same way; a path it can run from anywhere.
	case $ssh in
	/*) ;;
	*) die 2 "ssh is needed for --on and is not installed here." ;;
	esac
	# sshd runs the command through the user's login shell, which may not be
	# POSIX (fish, csh), so it is the constant sh -s and nothing else. The
	# arguments go on stdin ahead of the script, where sh reads them. ssh's
	# stderr is caught to tell its own failure apart, and its stdout to see
	# what the command did; both are passed on. A Windows host's shell, cmd
	# or PowerShell, says sh is not recognized: the subshell then exits
	# with win_host, a status neither nearhost.sh nor sh gives, and says
	# nothing. A Windows in another language says it in other words: a
	# failure whose words are not those exits with maybe_win, and leaves
	# its status and stderr after on_mark, at the end of its output, for
	# the check below, which needs to see whether the command printed
	# anything.
	win_host=125
	maybe_win=124
	on_mark=nearhost-on-status:
	rc=0
	out=$(
		rc=0
		{ err=$(remote_input "$@" 3>&- | "$ssh" -o BatchMode=yes -o ConnectTimeout=5 -- "$host" 'sh -s' 2>&1 1>&3 3>&-) || rc=$?; } 3>&1
		if [ "$rc" -eq 255 ]; then
			first=$(printf '%s\n' "$err" | sed -n '1p')
			die 2 "SSH could not reach $host: ${first:-ssh exited with status 255}"
		fi
		if [ "$rc" -ne 0 ]; then
			case $err in
			(*"is not recognized"*) exit "$win_host" ;;
			esac
			printf '\n%s%s\n%s' "$on_mark" "$rc" "$err"
			exit "$maybe_win"
		fi
		[ -n "$err" ] && printf '%s\n' "$err" >&2
		exit "$rc"
	) || rc=$?
	if [ "$rc" -eq "$maybe_win" ]; then
		nl='
'
		rest=${out##*"$on_mark"}
		out=${out%"$on_mark"*}
		while :; do
			case $out in
			*"$nl") out=${out%"$nl"} ;;
			*) break ;;
			esac
		done
		rc=${rest%%"$nl"*}
		err=""
		case $rest in
		*"$nl"*) err=${rest#*"$nl"} ;;
		esac
		# sh failed and printed nothing: Windows' sshd says it is Windows,
		# in any language. Only a failure pays for asking.
		if [ -z "$out" ] && windows_banner "$ssh" "$host"; then
			rc=$win_host
		else
			[ -n "$err" ] && printf '%s\n' "$err" >&2
		fi
	fi
	target="ssh $ssh $host"
	if [ "$rc" -eq "$win_host" ]; then
		run_windows "$ssh" "$host" "$@"
		out=$WIN_OUT
		rc=$WIN_RC
		target="ssh-win $WIN_ID $ssh $host"
	fi
	[ -n "$out" ] && printf '%s\n' "$out"
	if [ "$rc" -eq 0 ]; then
		# As here: a passthrough that opened, or one the user is asked about,
		# whose answer, a 202's, has no state.
		case $1:$(field state "$out") in
		passthrough:open | passthrough: | passthrough-wait:open)
			SESSION=$(session)
			save_session "$target"
			;;
		esac
	fi
	exit "$rc"
}

# windows_banner SSH HOST succeeds when HOST's sshd announces Windows'
# OpenSSH, OpenSSH_for_Windows, in the banner ssh -v shows: the same in
# every language Windows speaks. ssh -v names this machine's own client
# first, OpenSSH_for_Windows on a Windows laptop, and then each host's
# software as "remote software version", a jump host's before the
# target's: only the last of those is HOST's.
windows_banner() {
	wb=$("$1" -v -o BatchMode=yes -o ConnectTimeout=5 -- "$2" exit </dev/null 2>&1) || :
	wb=$(printf '%s\n' "$wb" | sed -n 's/.*remote software version //p' | sed -n '$p')
	case $wb in
	OpenSSH_for_Windows*) return 0 ;;
	esac
	return 1
}

# win_word ARGS... prints ARGS joined by NUL in base64url without padding:
# one word that cmd and PowerShell, which each re-parse a command line and
# quote differently, pass on as it is, for nearhost.ps1 to decode.
win_word() {
	{
		printf '%s' "$1"
		shift
		for arg in "$@"; do
			printf '\000%s' "$arg"
		done
	} | base64 | tr -d '\n=' | tr '+/' '-_'
}

# win_command ID ARGS... prints the command that runs nearhost.ps1's ARGS
# on a Windows host, as --on, from the copy copy_windows made in .nearhost
# there, named by its ID.
win_command() {
	wc_id=$1
	shift
	printf 'powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File .nearhost\\nearhost-%s-%s.ps1 --remote --args-b64 %s' \
		"$API" "$wc_id" "$(win_word "$(requester)" "$(session)" "$@")"
}

# win_id FILE prints FILE's id: the first 12 hex digits of its SHA-256, or
# fails without a tool to hash it with.
win_id() {
	if command -v sha256sum >/dev/null 2>&1; then
		wi=$(sha256sum <"$1") || return 1
	elif command -v shasum >/dev/null 2>&1; then
		wi=$(shasum -a 256 <"$1") || return 1
	else
		return 1
	fi
	wi=$(printf '%s' "$wi" | cut -c1-12)
	plain_id "$wi" || return 1
	printf '%s' "$wi"
}

# plain_id WORD succeeds when WORD is a copy's id, 12 lower-case hex digits.
plain_id() {
	case $1 in
	[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]) ;;
	*) return 1 ;;
	esac
}

# copy_windows SSH HOST copies nearhost.ps1, beside this script, to HOST's
# .nearhost, where Nearhost keeps its files once it has connected, and sets
# WIN_ID to its id, or exits 2. The copy is named by its content, so another
# version of the skill, from this machine or another, runs its own, and the
# session's end closes with the one that opened. Without that folder the
# copy fails, and it is made, with SSH, first.
copy_windows() {
	ps1=$(dirname "$0")/nearhost.ps1
	[ -f "$ps1" ] || die 1 "--on $2 needs nearhost.ps1 beside this script, at $ps1, as $2 is a Windows host"
	# A path that is not absolute starts ./, so scp cannot read a colon in
	# it as a host's.
	case $ps1 in
	/*) ;;
	*) ps1=./$ps1 ;;
	esac
	WIN_ID=$(win_id "$ps1") || die 2 "sha256sum or shasum is needed for --on a Windows host and is not installed here."
	scp=$(command -v scp 2>/dev/null) || die 2 "scp is needed for --on a Windows host and is not installed here."
	dest="$2:.nearhost/nearhost-$API-$WIN_ID.ps1"
	"$scp" -q -o BatchMode=yes -o ConnectTimeout=5 "$ps1" "$dest" </dev/null >/dev/null 2>&1 && return 0
	# shellcheck disable=SC2016 # $HOME is for PowerShell on the host.
	"$1" -o BatchMode=yes -o ConnectTimeout=5 -- "$2" 'powershell -NoProfile -Command "New-Item -ItemType Directory -Force $HOME\.nearhost | Out-Null"' </dev/null >/dev/null 2>&1
	err=$("$scp" -q -o BatchMode=yes -o ConnectTimeout=5 "$ps1" "$dest" </dev/null 2>&1 >/dev/null) && return 0
	first=$(printf '%s\n' "$err" | sed -n '1p')
	die 2 "SSH could not copy nearhost.ps1 to $2: ${first:-scp failed}"
}

# run_windows SSH HOST ARGS... runs nearhost.ps1's ARGS on HOST, a Windows
# host, from a fresh copy, whose id it sets WIN_ID to, and sets WIN_OUT to what it printed and WIN_RC to
# its status, passing its stderr on. A Windows host's sshd gives the
# command's status as 0 or 1, so the status is the one nearhost.ps1 prints
# last, nearhost-exit:N, and a run without it did not finish: that exits 2.
run_windows() {
	rw_ssh=$1
	rw_host=$2
	shift 2
	command -v base64 >/dev/null 2>&1 || die 2 "base64 is needed for --on a Windows host and is not installed here."
	copy_windows "$rw_ssh" "$rw_host"
	rw_cmd=$(win_command "$WIN_ID" "$@")
	WIN_OUT=$(
		rc=0
		# shellcheck disable=SC2086 # rw_cmd is words that need no quoting.
		{ err=$("$rw_ssh" -o BatchMode=yes -o ConnectTimeout=5 -- "$rw_host" $rw_cmd </dev/null 2>&1 1>&3 3>&-) || rc=$?; } 3>&1
		if [ "$rc" -eq 255 ]; then
			first=$(printf '%s\n' "$err" | sed -n '1p')
			die 2 "SSH could not reach $rw_host: ${first:-ssh exited with status 255}"
		fi
		[ -n "$err" ] && printf '%s\n' "$err" >&2
		exit 0
	) || exit $?
	WIN_OUT=$(printf '%s\n' "$WIN_OUT" | tr -d '\r')
	WIN_RC=$(printf '%s\n' "$WIN_OUT" | sed -n '$s/^nearhost-exit:\([0-9][0-9]*\)$/\1/p')
	[ -n "$WIN_RC" ] || die 2 "--on $rw_host ran, but Nearhost's script there did not finish"
	WIN_OUT=$(printf '%s\n' "$WIN_OUT" | sed '$d')
}

# remote_input ARGS... prints what run_on sends to sh -s: a line setting the
# arguments to --remote, the requester, the session and ARGS, each one
# single-quoted, then this script.
remote_input() {
	printf 'set -- --remote %s %s' "$(sq "$(requester)")" "$(sq "$(session)")"
	for arg in "$@"; do
		printf ' %s' "$(sq "$arg")"
	done
	printf '\n'
	cat "$0"
}

# state_dir prints where the skill keeps tokens and session markers.
state_dir() {
	printf '%s/nearhost' "${XDG_STATE_HOME:-$HOME/.local/state}"
}

# plain_word WORD succeeds when WORD is safe in a file name and a URL: letters,
# digits, dot, underscore and dash, not starting with a dot.
plain_word() {
	case $1 in
	'' | .* | *[!A-Za-z0-9._-]*) return 1 ;;
	esac
}

# private_dir DIR... makes each directory, and gives it mode 0700 even when
# it existed already. It fails when a directory cannot be made or chmod'd.
private_dir() {
	for d in "$@"; do
		if [ ! -d "$d" ]; then
			(umask 077 && mkdir -p "$d") || return 1
		fi
		chmod 700 "$d" || return 1
	done
}

# private_file FILE TEXT writes TEXT and a newline to FILE with mode 0600.
private_file() {
	rm -f "$1"
	(umask 077 && printf '%s\n' "$2" >"$1")
}

# token_file [KIND] prints the path of this requester's token for this
# laptop: the passthrough token, or KIND's, documents or media, next to it
# and apart from it.
token_file() {
	lid=$(field id "$HELLO")
	plain_word "$lid" || return 1
	printf '%s/tokens/%s/%s%s' "$(state_dir)" "$lid" "$REQUESTER" "${1:+.$1}"
}

# save_token [FILE] stores the token in BODY, if it has one, in FILE or by
# default in the passthrough token file. An agent that can't be told apart
# from others never keeps one.
save_token() {
	[ "$REQUESTER" = agent ] && return 0
	tok=$(field token "$BODY")
	case $tok in
	'' | *[!A-Za-z0-9_-]*) return 0 ;;
	esac
	if [ $# -gt 0 ]; then
		tf=$1
	else
		tf=$(token_file) || return 0
	fi
	[ -n "$tf" ] || return 0
	private_dir "$(state_dir)" "$(state_dir)/tokens" "$(dirname "$tf")" || return 0
	private_file "$tf" "$tok"
}

# show_body prints BODY without the one-time token, which belongs in the
# token file and never in what an agent reads.
show_body() {
	printf '%s\n' "$BODY" | sed 's/"token":"[^"]*",\{0,1\}//; s/,}$/}/'
}

# save_session [TARGET] notes that this session has a passthrough open, or
# asked for, at TARGET, so that passthrough-close --session can find it
# without looking. The marker has a line per target: the socket of a
# Nearhost here, SOCK by default, or "ssh <ssh> <host>" for one opened on
# host with --on. A target already in it is not added again. Each target
# is appended, the first too, so two saves at once both stay.
save_session() {
	# Run by --on, the session ends on the agent's machine, not here.
	[ -z "${REMOTE:-}" ] || return 0
	plain_word "${SESSION:-}" || return 0
	target=${1:-$SOCK}
	private_dir "$(state_dir)" "$(state_dir)/sessions" || return 0
	sm="$(state_dir)/sessions/$SESSION"
	if [ -f "$sm" ] && grep -Fqx -- "$target" "$sm" 2>/dev/null; then
		return 0
	fi
	(umask 077 && printf '%s\n' "$target" >>"$sm")
}

# is_socket PATH succeeds when PATH is a socket. Git Bash on Windows sees a
# Windows Nearhost's socket as a plain file, so there a file counts.
is_socket() {
	[ -S "$1" ] && return 0
	case $(uname -s 2>/dev/null) in
	MINGW* | MSYS* | CYGWIN*) [ -f "$1" ] ;;
	*) return 1 ;;
	esac
}

# is_core PATH succeeds when PATH is a Nearhost to call: a socket, or an
# address file, as a Windows server has.
is_core() {
	case $1 in
	*.addr) [ -f "$1" ] ;;
	*) [ -S "$1" ] ;;
	esac
}

# may_close PATH succeeds when PATH may be a Nearhost to close a session's
# passthroughs on: an address file, or a socket as is_socket sees one.
may_close() {
	case $1 in
	*.addr) [ -f "$1" ] ;;
	*) is_socket "$1" ;;
	esac
}

# close_socket SOCK SESSION closes SESSION's passthroughs on the Nearhost at
# SOCK, and fails unless that Nearhost confirms it. A socket that is gone
# succeeds: that Nearhost is not running, and its passthroughs ended with it.
# One from a drive letter, as nearhost.ps1 writes it on Windows, is only
# looked for: Git Bash, which runs the hook there, sees a Windows socket as
# a plain file. An address file, as on a Windows server, is one too.
close_socket() {
	case $1 in
	*.addr | [A-Za-z]:[\\/]*) [ -e "$1" ] || return 0 ;;
	*) is_socket "$1" || return 0 ;;
	esac
	command -v curl >/dev/null 2>&1 || return 1
	call "$1" 1 -X DELETE "http://nearhost/v1/passthroughs?session=$2" && [ "$STATUS" = 204 ]
}

# close_all SESSION closes SESSION's passthroughs on every Nearhost that
# answers in ~/.nearhost, or on NEARHOST_SOCKET's alone when it is set, and
# fails unless each accepts it. One that wants a token this machine lacks,
# or lacks the call (404), has none of them. A socket nothing is listening on
# is left by a Nearhost that ended, and has none either; one that does not
# answer within the second (a timeout) may have them still, so it fails.
close_all() {
	command -v curl >/dev/null 2>&1 || return 1
	ca_rc=0
	if [ -n "${NEARHOST_SOCKET:-}" ]; then
		set -- "$1" "$NEARHOST_SOCKET"
	else
		set -- "$1" "$HOME"/.nearhost/*.sock "$HOME"/.nearhost/*.addr
	fi
	ca_sid=$1
	shift
	for ca_s in "$@"; do
		may_close "$ca_s" || continue
		if ! call "$ca_s" 1 -X DELETE "http://nearhost/v1/passthroughs?session=$ca_sid"; then
			[ "$CURL_RC" = 28 ] && ca_rc=1
			continue
		fi
		case $STATUS in
		204 | 401 | 404) ;;
		*) ca_rc=1 ;;
		esac
	done
	return "$ca_rc"
}

# runnable PATH prints PATH as this shell runs it. One from a drive letter,
# as nearhost.ps1 writes C:\Windows\System32\OpenSSH\ssh.exe, has no / for
# Git Bash, which runs the hook on Windows, so Git Bash would look for it on
# PATH: it gets its Unix form from cygpath, or its \ turned to /. Spaces in
# it stay; the caller keeps it one word.
runnable() {
	case $1 in
	[A-Za-z]:[\\/]*)
		if command -v cygpath >/dev/null 2>&1; then
			up=$(cygpath -u "$1" 2>/dev/null) || up=""
			if [ -n "$up" ]; then
				printf '%s' "$up"
				return
			fi
		fi
		printf '%s\n' "$1" | sed 's|\\|/|g'
		;;
	*) printf '%s' "$1" ;;
	esac
}

# close_ssh SSH HOST SESSION [ID] closes SESSION's passthroughs on HOST,
# running this script there with SSH, and fails unless it confirms that.
# With ID set, HOST is a Windows host: the copy of nearhost.ps1 with that
# id, which the passthrough's --on made there, runs it, and only its last line, nearhost-exit:0,
# confirms it, which is kept in a file to read. Sent TERM, it ends the ssh
# too.
close_ssh() {
	cs=""
	co=""
	trap 'if [ -n "$cs" ]; then kill "$cs" 2>/dev/null; fi; [ -z "$co" ] || rm -f "$co"; exit 1' TERM
	ssh_bin=$(runnable "$1")
	if [ -z "${4:-}" ]; then
		remote_input passthrough-close --session "$3" | "$ssh_bin" -o BatchMode=yes -o ConnectTimeout=2 -- "$2" 'sh -s' &
		cs=$!
		wait "$cs"
		return
	fi
	co=$(mktemp 2>/dev/null) || return 1
	cc=$(win_command "$4" passthrough-close --session "$3")
	# shellcheck disable=SC2086 # cc is words that need no quoting.
	"$ssh_bin" -o BatchMode=yes -o ConnectTimeout=2 -- "$2" $cc </dev/null >"$co" 2>/dev/null &
	cs=$!
	wait "$cs"
	last=$(sed -n '$p' "$co" | tr -d '\r')
	rm -f "$co"
	[ "$last" = nearhost-exit:0 ]
}

# parse_target LINE sets T_BIN, T_HOST and T_WIN from a marker's ssh or
# ssh-win LINE: the ssh to run, the host, and for ssh-win the id of the
# copy of nearhost.ps1 that opened it ("" for ssh). It fails for a line
# that names no target to close over ssh.
parse_target() {
	T_WIN=""
	case $1 in
	"ssh-win "*)
		pt_rest=${1#ssh-win }
		T_WIN=${pt_rest%% *}
		pt_rest=${pt_rest#* }
		plain_id "$T_WIN" || return 1
		;;
	"ssh "*) pt_rest=${1#ssh } ;;
	*) return 1 ;;
	esac
	T_HOST=${pt_rest##* }
	T_BIN=${pt_rest% *}
	[ "$T_BIN" != "$pt_rest" ] && good_host "$T_HOST" || return 1
	# An absolute path, or on Windows, where Git Bash runs the hook, one
	# with a drive letter as nearhost.ps1 writes it.
	case $T_BIN in
	/* | [A-Za-z]:[\\/]*) ;;
	*) return 1 ;;
	esac
}

# stale_dir DIR succeeds when DIR was made over two minutes ago: a claim or
# lock left by a close that was killed.
stale_dir() {
	[ -n "$(find "$1" -prune -mmin +2 2>/dev/null)" ]
}

# claim_close MARKER succeeds when it claims the close of the ssh-win line
# parse_target just read, in MARKER, for a closer in the background: the
# directory MARKER.closing-<id>-<host>, which the closer removes when it
# ends. A claim another closer holds fails, so no line is closed twice at
# once, unless it is stale. nearhost.ps1 claims the same way.
claim_close() {
	cc_dir="$1.closing-$T_WIN-$T_HOST"
	mkdir "$cc_dir" 2>/dev/null && return 0
	stale_dir "$cc_dir" || return 1
	rmdir "$cc_dir" 2>/dev/null
	mkdir "$cc_dir" 2>/dev/null
}

# lock_marker MARKER takes MARKER.lock, which every rewrite of a marker
# holds, waiting up to about two seconds, and breaking a stale one.
lock_marker() {
	lm_n=0
	while ! mkdir "$1.lock" 2>/dev/null; do
		lm_n=$((lm_n + 1))
		if [ "$lm_n" -ge 20 ]; then
			stale_dir "$1.lock" || return 1
			rmdir "$1.lock" 2>/dev/null
			lm_n=0
			continue
		fi
		sleep 0.1 2>/dev/null || lm_n=20
	done
}

# drop_lines MARKER DONE removes from MARKER, under its lock, the lines in
# DONE, one per line, and removes MARKER once it is empty. It reads MARKER
# afresh, so a line a closer in the background removed meanwhile stays
# removed. Without the lock it changes nothing: what stays is tried again.
drop_lines() {
	[ -n "$2" ] || return 0
	[ -f "$1" ] || return 0
	lock_marker "$1" || return 0
	dl_nl='
'
	dl_keep=""
	while IFS= read -r dl_line || [ -n "$dl_line" ]; do
		case "$dl_nl$2$dl_nl" in
		*"$dl_nl$dl_line$dl_nl"*) continue ;;
		esac
		dl_keep="$dl_keep$dl_line$dl_nl"
	done <"$1"
	if [ -n "$dl_keep" ]; then
		private_file "$1.new" "${dl_keep%?}" && mv -f "$1.new" "$1"
	else
		rm -f "$1"
	fi
	rmdir "$1.lock" 2>/dev/null
}

# close_detached SESSION LINE runs this script's passthrough-close --win in
# the background, detached from the hook: in a session of its own where
# setsid is, and immune to hangups, so the hook's end or its timeout leave
# it to finish. A Windows host's close takes longer than the hook has.
close_detached() {
	if command -v setsid >/dev/null 2>&1; then
		nohup setsid sh "$0" passthrough-close --win "$1" "$2" </dev/null >/dev/null 2>&1 &
	elif command -v nohup >/dev/null 2>&1; then
		nohup sh "$0" passthrough-close --win "$1" "$2" </dev/null >/dev/null 2>&1 &
	else
		(
			trap '' HUP
			exec sh "$0" passthrough-close --win "$1" "$2"
		) </dev/null >/dev/null 2>&1 &
	fi
}

# close_win SESSION LINE closes SESSION's passthroughs at LINE, a marker's
# ssh-win line that close_session claimed, and removes LINE from the
# marker once the Windows host confirms it, then gives up the claim. A
# close that fails leaves LINE for the next try.
close_win() {
	cw_marker="$(state_dir)/sessions/$1"
	parse_target "$2" && [ -n "$T_WIN" ] || return 0
	cw_claim="$cw_marker.closing-$T_WIN-$T_HOST"
	if close_ssh "$T_BIN" "$T_HOST" "$1" "$T_WIN"; then
		drop_lines "$cw_marker" "$2"
	fi
	rmdir "$cw_claim" 2>/dev/null
}

# close_session SESSION closes SESSION's passthroughs at every target in its
# marker at once, cutting off what has not finished after 2.5 seconds, and
# keeps in the marker only the targets that did not close. A Windows
# host's close takes longer than that: it is claimed, left in the marker,
# and handed to a closer in the background once the marker is written,
# which removes it when the host confirms the close. So it is never lost,
# as it leaves the marker only once closed, nor closed twice at once, as a
# claimed line is not handed off again.
close_session() {
	marker="$(state_dir)/sessions/$1"
	[ -f "$marker" ] || return 0
	# plan holds a word per line of the marker: the pid closing it, - for a
	# line that names no target and is dropped, or w for a Windows host's,
	# kept for its closer. read holds the lines in the same order, as they
	# were read: the marker itself may change meanwhile, as a closer in the
	# background removes its line.
	plan=""
	read=""
	running=""
	wins=""
	# shellcheck disable=SC2094 # claim_close makes a directory beside the marker, and writes nothing to it.
	while IFS= read -r line || [ -n "$line" ]; do
		job=-
		case $line in
		/* | [A-Za-z]:[\\/]*)
			(close_socket "$line" "$1") </dev/null >/dev/null 2>&1 &
			job=$!
			;;
		"ssh-win "*)
			if parse_target "$line"; then
				# Kept: the closer in the background removes it.
				job=w
				if claim_close "$marker"; then
					wins="$wins$line
"
				fi
			fi
			;;
		"ssh "*)
			if parse_target "$line"; then
				if [ -f "$0" ] && [ -r "$0" ]; then
					(close_ssh "$T_BIN" "$T_HOST" "$1") </dev/null >/dev/null 2>&1 &
				else
					(exit 1) &
				fi
				job=$!
			fi
			;;
		esac
		plan="$plan $job"
		read="$read$line
"
		case $job in
		- | w) ;;
		*) running="$running $job" ;;
		esac
	done <"$marker"
	# Every other Nearhost that answers here is told too, as a passthrough
	# the marker missed may be on any. Their answers change nothing kept.
	extra=""
	for s in "$HOME"/.nearhost/*.sock "$HOME"/.nearhost/*.addr; do
		may_close "$s" || continue
		grep -Fqx -- "$s" "$marker" 2>/dev/null && continue
		(close_socket "$s" "$1") </dev/null >/dev/null 2>&1 &
		extra="$extra $!"
	done
	running="$running$extra"
	if [ -n "$running" ]; then
		# The hook has 3 seconds. A sleep that takes no fraction fails at
		# once, and the cut-off falls back to 2 seconds.
		# Sent TERM, it ends the sleep it waits on: the one $! names once it
		# differs from the $! it started with. TERM before the trap is set
		# ends it before any sleep starts. KILL, as a sleep just forked may
		# still catch TERM with this shell's trap, and lose it as it starts.
		(
			was=$!
			trap 'if [ "$!" != "$was" ]; then kill -s KILL "$!" 2>/dev/null; fi; exit 0' TERM
			sleep 2.5 2>/dev/null &
			wd=$!
			if ! wait "$wd"; then
				sleep 2 &
				wd=$!
				wait "$wd"
			fi
			# shellcheck disable=SC2086 # running is a list of pids.
			kill $running 2>/dev/null
		) </dev/null >/dev/null 2>&1 &
		watchdog=$!
	fi
	cs_sid=$1
	done=""
	# shellcheck disable=SC2086 # plan is a list of words.
	set -- $plan
	while IFS= read -r line || [ -n "$line" ]; do
		[ $# -gt 0 ] || break
		job=$1
		shift
		case $job in
		w) continue ;;
		-) ;;
		*) wait "$job" || continue ;;
		esac
		done="$done$line
"
	done <<EOF
$read
EOF
	for job in $extra; do
		wait "$job"
	done
	if [ -n "$running" ]; then
		kill "$watchdog" 2>/dev/null
		# dash reports a watchdog ended before its trap was set.
		wait "$watchdog" 2>/dev/null
	fi
	drop_lines "$marker" "${done%?}"
	# Handed off only now: the marker is written, and each closer rewrites
	# it under its lock.
	printf '%s' "$wins" | while IFS= read -r line; do
		close_detached "$cs_sid" "$line"
	done
}

# pass_find finds Nearhost and checks that it has passthroughs. PORT is the
# port asked for, for the way to forward it by hand.
pass_find() {
	find_socket
	REQUESTER=$(requester)
	SESSION=$(session)
	case $(printf '%s' "$HELLO" | sed -n 's/.*"capabilities":\[\([^]]*\)\].*/\1/p') in
	*\"passthrough\"*) ;;
	*)
		# A follow-up by id among several Nearhosts looks for the id on
		# each, so the one it took first may lack passthroughs.
		several && return 0
		host=$(hostname 2>/dev/null | cut -d. -f1)
		by_hand=""
		[ -n "$PORT" ] && by_hand=" Meanwhile, forward it yourself: ssh -N -L $PORT:localhost:$PORT ${host:-<server>}"
		die 5 "Nearhost on $(field laptop "$HELLO") is too old for passthrough; update it there.$by_hand"
		;;
	esac
}

# send_with_token URL FILE BODY POSTS BODY, a JSON object without its closing
# brace, with the token stored in FILE. A token Nearhost no longer knows is
# dropped and the request asked again without it.
send_with_token() {
	tok=""
	if [ "$REQUESTER" != agent ] && [ -n "$2" ] && [ -f "$2" ]; then
		IFS= read -r tok <"$2" || :
		case $tok in
		*[!A-Za-z0-9_-]*) tok="" ;;
		esac
	fi
	while :; do
		with=""
		[ -n "$tok" ] && with=",\"token\":$(quote "$tok")"
		# The body goes on stdin, as it holds the token, which an argument
		# would show to anyone who lists this machine's processes.
		call "$SOCK" 60 -X POST -H 'Content-Type: application/json' --data-binary @- "$1" <<EOF ||
$3$with}
EOF
			die 2 "Nearhost stopped answering."
		[ "$STATUS" = 401 ] && [ -n "$tok" ] || break
		rm -f "$2"
		tok=""
	done
}

# pass_post POSTS the request, with the stored token.
pass_post() {
	body="{\"port\":$PORT,\"requester\":$(quote "$REQUESTER"),\"session\":$(quote "$SESSION")"
	[ -n "$LABEL" ] && body="$body,\"label\":$(quote "$LABEL")"
	send_with_token http://nearhost/v1/passthroughs "$(token_file)" "$body"
}

# refused exits 1 for a document or files Nearhost refused to show, leaving
# the agent with the paths to give the user.
refused() {
	if [ -n "$SHOW_PATHS" ]; then
		nothing_shown
	else
		printf '%s\n' "Nothing was opened. Tell the user the document is at $DOCUMENT." >&2
	fi
	exit 1
}

# find_for CAP finds Nearhost and checks that it shows CAP, documents or
# media.
find_for() {
	find_socket
	several || need "$1"
	REQUESTER=$(requester)
	SESSION=$(session)
}

# file_kind NAME prints what the file called NAME is by its extension, in
# any case: document for open, media for show, or nothing for neither. As in
# Nearhost, an extension alone, such as .png, names no kind.
file_kind() {
	case $1 in
	?*.*) ;;
	*) return ;;
	esac
	case $(printf '%s' "${1##*.}" | LC_ALL=C tr '[:upper:]' '[:lower:]') in
	md | markdown | html | htm) printf document ;;
	png | jpg | jpeg | gif | webp | avif | svg | ico | bmp) printf media ;;
	mp4 | m4v | mov | webm | ogv) printf media ;;
	mp3 | wav | ogg | oga | opus | m4a | aac | flac | weba) printf media ;;
	esac
}

# folder_of FILE prints the absolute folder of FILE with its symlinks
# resolved. cd -P goes up from where a symlink leads, as opening FILE does:
# without it, cd drops link/.. as text, and the folder may be another.
folder_of() {
	# A relative folder starts ./, so cd takes no option from it, and
	# doesn't look for it in CDPATH.
	case $1 in
	/*) fo_dir=${1%/*}/ ;;
	*/*) fo_dir=./${1%/*} ;;
	*) fo_dir=. ;;
	esac
	cd -P "$fo_dir" 2>/dev/null && pwd -P
}

# add_file NAME adds the file NAME to SHOW_FILES, the members of the request's
# files but for the last one's closing brace, which a caption may come
# before, and to SHOW_PATHS. Nothing holds the names as a list: each may
# have any character but a line break, which would make two paths of one.
add_file() {
	af_nl='
'
	af_cr=$(printf '\r')
	case $1 in
	*"$af_nl"* | *"$af_cr"*) line_break "$1" ;;
	esac
	[ -f "$1" ] || die 1 "$1 is not a file here, or can't be read."
	[ "$(file_kind "${1##*/}")" != document ] || die 1 "$1 is a document. Use open for it, and show for images, video and audio."
	# The . keeps a line break that ends the folder's name, which $() would
	# drop.
	af_dir=$(folder_of "$1" && printf .) || die 1 "$1 is not a file here, or can't be read."
	af_dir=${af_dir%"$af_nl".}
	case $af_dir in
	*"$af_nl"* | *"$af_cr"*) line_break "$af_dir" ;;
	esac
	af_dir=$(native "$af_dir")
	af_path=${af_dir%/}/${1##*/}
	quoted "The path $af_path" "$af_path"
	if [ -n "$SHOW_FILES" ]; then
		SHOW_FILES="$SHOW_FILES},"
		SHOW_PATHS=$SHOW_PATHS$af_nl
	fi
	SHOW_FILES="$SHOW_FILES{\"path\":$QUOTED"
	SHOW_PATHS=$SHOW_PATHS$af_path
}

# line_break PATH exits 1 for a path with a line break in it, which could not
# be told from two paths where the script lists them. It prints each as ?.
line_break() {
	die 1 "$(printf '%s' "$1" | tr '\n\r' '??') has a line break in its path, shown here as ?, so nothing was sent. Rename it, then show it again."
}

# show_answer KIND CAP exits for the answer to a request to show a KIND,
# keeping CAP's token when it gave one.
show_answer() {
	held_back "$1"
	case $STATUS in
	200 | 201)
		save_token "$(token_file "$2")"
		show_body
		exit 0
		;;
	202)
		printf '%s\n' "$BODY"
		approve_link
		exit 0
		;;
	409)
		# Nothing on the laptop can ask the user, or the server dropped off.
		# An older Nearhost says it runs as nearhost up.
		msg=$(text_field error "$BODY")
		case $BODY in
		*"has no page or window to ask you in"* | *"nearhost up"*) die 3 "${msg:-Nearhost on the laptop has no page or window to ask you in; open nearhost there, then ask again.}" ;;
		*"isn't connected"*) die 2 "$msg" ;;
		esac
		;;
	esac
	printf '%s\n' "$BODY"
	refused
}

# show_wait ID KIND CAP WHAT waits for the user's answer to the request ID to
# show a KIND, and exits for it. WHAT is what it shows, for a failure.
show_wait() {
	FOLLOW=1
	find_for "$3"
	follow_id 60 "http://nearhost/v1/$3/$1?wait=50" || die 2 "Nearhost stopped answering: it may have quit."
	[ "$STATUS" = 200 ] || {
		printf '%s\n' "$BODY"
		exit 1
	}
	state=$(field state "$BODY")
	[ "$state" = open ] && save_token "$(token_file "$3")"
	show_body
	case $state in
	declined)
		held "$2"
		# The user's No has no reason. A reason means the user said yes and
		# showing it failed.
		reason=$(text_field reason "$BODY")
		[ -n "$reason" ] && die 1 "Nearhost could not show $4: $reason"
		exit 6
		;;
	expired) exit 7 ;;
	esac
	exit 0
}

# --remote REQUESTER SESSION comes first when run_on runs the script on
# another host: sh -s reads the arguments and the script from stdin, over
# SSH. Nothing else may use it.
REMOTE=""
if [ "${1:-}" = --remote ]; then
	if [ -t 0 ] || [ -z "${SSH_CONNECTION:-}" ]; then
		die 1 "--remote is only for the script that --on runs over SSH."
	fi
	[ $# -ge 3 ] || die 1 "--remote needs the requester and the session"
	case $2 in
	claude-code | agent) ;;
	*) die 1 "--remote needs the requester claude-code or agent, not $2" ;;
	esac
	REMOTE=1
	REMOTE_REQUESTER=$2
	REMOTE_SESSION=$3
	shift 3
fi

cmd=${1:-}
[ $# -gt 0 ] && shift
case $cmd in
use)
	[ $# -eq 1 ] && [ -n "$1" ] || die 1 "use needs the socket of the Nearhost to use, as a NEARHOST_SOCKET= choice printed it"
	cf=$(chosen_file) || die 1 "use needs an agent session to remember the choice in, and there is none here: set NEARHOST_SOCKET=$1 on each run instead."
	command -v curl >/dev/null 2>&1 || die 2 "curl is needed to reach Nearhost and is not installed here. Install curl, then run this again."
	# The choice outlives this directory, so it is kept as an absolute path.
	case $1 in
	/* | [A-Za-z]:[\\/]*) chosen_sock=$1 ;;
	./*) chosen_sock=$(pwd)/${1#./} ;;
	*) chosen_sock=$(pwd)/$1 ;;
	esac
	call "$chosen_sock" 2 http://nearhost/v1 && [ "$STATUS" = 200 ] || die 2 "Nothing answers on $1: run the command again to see the choices."
	machine=$(text_field machine "$BODY")
	[ -n "$machine" ] || machine=$(text_field laptop "$BODY")
	machine=${machine%%.*}
	private_dir "$(state_dir)" "$(state_dir)/chosen" || die 1 "Could not keep the choice in $(state_dir)/chosen."
	private_file "$cf" "$chosen_sock" || die 1 "Could not keep the choice in $cf."
	printf 'Using Nearhost on %s for the rest of this session.\n' "${machine:-?}"
	;;
socket)
	find_socket
	printf '%s\n%s\n' "$SOCK" "$HELLO"
	;;
status)
	all=""
	if [ "${1:-}" = "--all" ]; then
		all=1
		shift
	fi
	find_socket
	if [ -n "$all" ]; then
		call "$SOCK" 10 http://nearhost/v1/projects || die 2 "Nearhost stopped answering."
	else
		dir=$(absolute "${1:-.}") || exit 1
		call "$SOCK" 10 -G --data-urlencode "path=$(native "$dir")" --data-urlencode "real=$(native "$(resolved "$dir")")" http://nearhost/v1/projects ||
			die 2 "Nearhost stopped answering."
	fi
	printf '%s\n' "$BODY"
	# 404: no project holds the path, so it is not in Nearhost yet.
	[ "$STATUS" = 200 ] || exit 1
	;;
propose)
	web=0
	name=""
	while [ $# -gt 0 ]; do
		case $1 in
		--web)
			# dash exits on a failed shift, so check the count first.
			[ $# -ge 2 ] || die 1 "--web needs a port"
			web=$2
			shift 2
			;;
		--name)
			[ $# -ge 2 ] || die 1 "--name needs a name"
			name=$2
			shift 2
			;;
		*) break ;;
		esac
	done
	case $web in
	'' | *[!0-9]*) die 1 "--web must be a port number, not $web" ;;
	esac
	dir=$(absolute "${1:-.}") || exit 1
	real=$(native "$(resolved "$dir")")
	dir=$(native "$dir")
	TARGET=$dir
	find_socket
	body="{\"path\":$(quote "$dir"),\"real\":$(quote "$real"),\"web\":$web"
	[ -n "$name" ] && body="$body,\"name\":$(quote "$name")"
	call "$SOCK" 10 -X POST -H 'Content-Type: application/json' --data-binary "$body}" http://nearhost/v1/proposals ||
		die 2 "Nearhost stopped answering."
	answer add
	;;
wait)
	id=${1:-}
	case $id in
	'' | *[!0-9a-f]*) die 1 "wait needs the id propose printed" ;;
	esac
	FOLLOW=1
	find_socket
	follow_id 60 "http://nearhost/v1/proposals/$id?wait=50" || die 2 "Nearhost stopped answering: it may have quit."
	printf '%s\n' "$BODY"
	[ "$STATUS" = 200 ] || exit 1
	case $(field state "$BODY") in
	declined) exit 6 ;;
	expired) exit 7 ;;
	superseded) exit 8 ;;
	esac
	;;
doctor)
	dir=$(absolute "${1:-.}") || exit 1
	real=$(native "$(resolved "$dir")")
	dir=$(native "$dir")
	TARGET=$dir
	find_socket
	need doctor
	call "$SOCK" 60 -G --data-urlencode "path=$dir" --data-urlencode "real=$real" http://nearhost/v1/doctor ||
		die 2 "Nearhost stopped answering."
	printf '%s\n' "$BODY"
	[ "$STATUS" = 200 ] || exit 1
	;;
reload)
	dir=$(absolute "${1:-.}") || exit 1
	real=$(native "$(resolved "$dir")")
	dir=$(native "$dir")
	TARGET=$dir
	find_socket
	need reload
	call "$SOCK" 60 -X POST -H 'Content-Type: application/json' --data-binary "{\"path\":$(quote "$dir"),\"real\":$(quote "$real")}" http://nearhost/v1/projects/reload ||
		die 2 "Nearhost stopped answering."
	# 200 is either applied or declined: the user already refused this change.
	if [ "$STATUS" = 200 ] && [ "$(field state "$BODY")" = declined ]; then
		printf '%s\n' "$BODY"
		exit 6
	fi
	answer
	;;
passthrough)
	PORT=""
	LABEL=""
	on=""
	while [ $# -gt 0 ]; do
		case $1 in
		--label)
			[ $# -ge 2 ] || die 1 "--label needs a name"
			LABEL=$2
			shift 2
			;;
		--on)
			[ $# -ge 2 ] || die 1 "--on needs the SSH host the dev server runs on"
			check_host "$2"
			on=$2
			shift 2
			;;
		*)
			[ -z "$PORT" ] || die 1 "passthrough takes one port"
			PORT=$1
			shift
			;;
		esac
	done
	case $PORT in
	'' | *[!0-9]* | 0*) die 1 "passthrough needs the server's port, such as: passthrough 3000" ;;
	esac
	[ "$PORT" -ge 1 ] && [ "$PORT" -le 65535 ] || die 1 "port must be between 1 and 65535, not $PORT"
	if [ -n "$on" ]; then
		if [ -n "$LABEL" ]; then
			run_on "$on" passthrough "$PORT" --label "$LABEL"
		fi
		run_on "$on" passthrough "$PORT"
	fi
	PASSPORT=$PORT
	pass_find
	pass_post
	held_back passthrough
	case $STATUS in
	200 | 201)
		save_token
		show_body
		[ "$(field state "$BODY")" = open ] && save_session
		exit 0
		;;
	202)
		printf '%s\n' "$BODY"
		approve_link
		save_session
		exit 0
		;;
	409)
		# Nothing on the laptop can ask the user, or the server dropped off.
		# An older Nearhost says it runs as nearhost up.
		case $BODY in
		*"has no page or window to ask you in"* | *"nearhost up"*) answer ;;
		*"isn't connected"*)
			host=$(hostname 2>/dev/null | cut -d. -f1)
			die 2 "Nearhost isn't connected to this server. On your laptop, select ${host:-<server>} in Nearhost and press c, then ask again. Or forward it yourself: ssh -N -L $PORT:localhost:$PORT ${host:-<server>}"
			;;
		esac
		printf '%s\n' "$BODY"
		exit 1
		;;
	*)
		printf '%s\n' "$BODY"
		exit 1
		;;
	esac
	;;
passthrough-wait)
	id=""
	on=""
	while [ $# -gt 0 ]; do
		case $1 in
		--on)
			[ $# -ge 2 ] || die 1 "--on needs the SSH host the dev server runs on"
			check_host "$2"
			on=$2
			shift 2
			;;
		*)
			[ -z "$id" ] || die 1 "passthrough-wait takes one id"
			id=$1
			shift
			;;
		esac
	done
	case $id in
	'' | *[!0-9a-f]*) die 1 "passthrough-wait needs the id passthrough printed" ;;
	esac
	[ -z "$on" ] || run_on "$on" passthrough-wait "$id"
	PORT=""
	FOLLOW=1
	pass_find
	follow_id 60 "http://nearhost/v1/passthroughs/$id?wait=50" || die 2 "Nearhost stopped answering: it may have quit."
	[ "$STATUS" = 200 ] || {
		printf '%s\n' "$BODY"
		exit 1
	}
	case $(field state "$BODY") in
	open)
		save_token
		save_session
		;;
	closed) save_token ;;
	esac
	show_body
	case $(field state "$BODY") in
	declined)
		held passthrough
		# The user's No has no reason. A reason means the user said yes and
		# opening the port failed, which is no answer to stop asking for.
		reason=$(text_field reason "$BODY")
		[ -n "$reason" ] && die 1 "Nearhost could not open the port: $reason"
		exit 6
		;;
	expired) exit 7 ;;
	esac
	;;
passthrough-close)
	# This runs when a session ends, wherever that was: it must stay quiet,
	# quick and successful.
	SOFT=1
	if [ "${1:-}" = --win ]; then
		# The closer close_session hands a Windows host's line to, in the
		# background.
		[ -z "$REMOTE" ] && [ $# -eq 3 ] && plain_word "$2" || exit 0
		close_win "$2" "$3"
		exit 0
	fi
	if [ "${1:-}" = --session ]; then
		sid=${2:-}
		plain_word "$sid" || exit 0
		if [ -z "$REMOTE" ]; then
			# The session is over, and so is its choice of a Nearhost.
			rm -f "$(state_dir)/chosen/$sid"
		fi
		if [ -n "$REMOTE" ]; then
			# Run by --on from the agent's machine, which keeps the marker:
			# the exit status says whether the close needs trying again.
			# It goes to every Nearhost here, as the passthroughs may be on
			# any; none answering means there is nothing left to close.
			close_all "$sid"
			exit
		fi
		close_session "$sid"
		exit 0
	fi
	id=""
	on=""
	while [ $# -gt 0 ]; do
		case $1 in
		--on)
			[ $# -ge 2 ] || die 1 "--on needs the SSH host the dev server runs on"
			check_host "$2"
			on=$2
			shift 2
			;;
		*)
			[ -z "$id" ] || die 1 "passthrough-close takes one id"
			id=$1
			shift
			;;
		esac
	done
	case $id in
	'' | *[!0-9a-f]*) die 1 "usage: passthrough-close --session <id> | <id> [--on host]" ;;
	esac
	[ -z "$on" ] || run_on "$on" passthrough-close "$id"
	FOLLOW=1
	find_socket
	follow_id 20 -X DELETE "http://nearhost/v1/passthroughs/$id" || exit 0
	[ "$STATUS" = 204 ] || printf '%s\n' "$BODY"
	exit 0
	;;
open)
	LABEL=""
	file=""
	while [ $# -gt 0 ]; do
		case $1 in
		--label)
			[ $# -ge 2 ] || die 1 "--label needs a name"
			LABEL=$2
			shift 2
			;;
		*)
			[ -z "$file" ] || die 1 "open takes one document"
			file=$1
			shift
			;;
		esac
	done
	[ -n "$file" ] || die 1 "open needs the document's path, such as: open docs/plan.md"
	[ -f "$file" ] || die 1 "$file is not a file here."
	[ "$(file_kind "${file##*/}")" != media ] || die 1 "$file is not a document. Use show for images, video and audio."
	# The folder is resolved, as git reports the root that way.
	fdir=$(folder_of "$file") || die 1 "$file is not a file here."
	DOC="$(native "$fdir")/${file##*/}"
	DOCUMENT=$DOC
	ROOT=$(git -C "$fdir" rev-parse --show-toplevel 2>/dev/null) || ROOT=""
	[ -n "$ROOT" ] || ROOT=$fdir
	ROOT=$(native "$ROOT")
	find_for documents
	body="{\"path\":$(quote "$DOC"),\"root\":$(quote "$ROOT"),\"requester\":$(quote "$REQUESTER"),\"session\":$(quote "$SESSION")"
	[ -n "$LABEL" ] && body="$body,\"label\":$(quote "$LABEL")"
	send_with_token http://nearhost/v1/documents "$(token_file documents)" "$body"
	show_answer document documents
	;;
open-wait)
	id=${1:-}
	case $id in
	'' | *[!0-9a-f]*) die 1 "open-wait needs the id open printed" ;;
	esac
	show_wait "$id" document documents "the document"
	;;
show)
	SHOW_FILES=""
	title=""
	captioned=""
	last=""
	ended=""
	while [ $# -gt 0 ]; do
		case $ended$1 in
		--title)
			[ $# -ge 2 ] || die 1 "--title needs the text"
			title=$2
			shift 2
			;;
		--caption)
			[ $# -ge 2 ] || die 1 "--caption needs the text"
			[ -n "$SHOW_FILES" ] || die 1 "--caption goes after the file it describes"
			[ -z "$captioned" ] || die 1 "$last already has a caption"
			captioned=1
			if [ -n "$2" ]; then
				quoted "The caption of $last" "$2"
				SHOW_FILES="$SHOW_FILES,\"caption\":$QUOTED"
			fi
			shift 2
			;;
		--)
			# The / is for the case above, where no option starts with one.
			ended=/
			shift
			;;
		-*) die 1 "show has no option $1. If it is a file, put ./ before its name." ;;
		*)
			add_file "$1"
			last=$1
			captioned=""
			shift
			;;
		esac
	done
	[ -n "$SHOW_FILES" ] || die 1 "show needs one or more files, such as: show art/hero.png"
	if [ -n "$title" ]; then
		quoted "The title" "$title"
		title=$QUOTED
	fi
	find_for media
	body="{\"files\":[$SHOW_FILES}],\"requester\":$(quote "$REQUESTER"),\"session\":$(quote "$SESSION")"
	[ -n "$title" ] && body="$body,\"title\":$title"
	send_with_token http://nearhost/v1/media "$(token_file media)" "$body"
	show_answer "document or media" media
	;;
show-wait)
	id=${1:-}
	case $id in
	'' | *[!0-9a-f]*) die 1 "show-wait needs the id show printed" ;;
	esac
	show_wait "$id" "request to show media" media "the files"
	;;
notify)
	title=""
	text=""
	link=""
	priority=""
	key=""
	while [ $# -gt 0 ]; do
		case $1 in
		--body)
			[ $# -ge 2 ] || die 1 "--body needs the text"
			text=$2
			shift 2
			;;
		--link)
			[ $# -ge 2 ] || die 1 "--link needs a URL"
			link=$2
			shift 2
			;;
		--priority)
			[ $# -ge 2 ] || die 1 "--priority needs low, normal or high"
			priority=$2
			shift 2
			;;
		--key)
			[ $# -ge 2 ] || die 1 "--key needs a key"
			key=$2
			shift 2
			;;
		-*)
			# With no title yet, it may be one that starts with a dash.
			dashed=""
			[ -n "$title" ] || dashed="The title can't start with a dash. "
			die 1 "${dashed}usage: notify <title> [--body <text>] [--link <url>] [--priority low|normal|high] [--key <key>]"
			;;
		*)
			[ -z "$title" ] || die 1 "notify takes one title"
			title=$1
			shift
			;;
		esac
	done
	[ -n "$title" ] || die 1 'notify needs a title, such as: notify "Tests passed"'
	JSON=""
	json_field title "$title"
	json_field body "$text"
	json_field link "$link"
	json_field priority "$priority"
	json_field app "$(requester)"
	json_field key "$key"
	find_socket
	need notifications
	# The request goes on stdin, where curl reads no option or @file from it,
	# and nobody who lists this machine's processes sees it. Nearhost answers
	# within 10 seconds.
	call "$SOCK" 12 -X POST -H 'Content-Type: application/json' --data-binary @- http://nearhost/v1/notifications <<EOF ||
{$JSON}
EOF
		die 2 "Nearhost stopped answering. The notification may have been sent."
	answer
	;;
*)
	die 1 "usage: nearhost.sh socket | use <socket> | status [--all] [path] | propose [--web N] [--name X] [path] | wait <id> | doctor [path] | reload [path] | passthrough <port> [--label X] [--on host] | passthrough-wait <id> [--on host] | passthrough-close --session <id> | <id> [--on host] | open <path> [--label X] | open-wait <id> | show <file>... [--title X] [--caption X]... | show-wait <id> | notify <title> [--body <text>] [--link <url>] [--priority low|normal|high] [--key <key>]"
	;;
esac
