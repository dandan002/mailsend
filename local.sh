#!/bin/sh
# Runs mailsend on this machine only, with nothing to sign up for. See "Try it on your machine" in the README.
set -eu
cd "$(dirname "$0")"

export MAILSEND_LOCAL_DOMAIN="${MAILSEND_LOCAL_DOMAIN:-agents.example.com}"
# Its own project name, so it never touches a real server's data.
dc() { docker compose -p mailsend-local -f compose.yml -f compose.local.yml "$@"; }
mailsend() { dc exec -T mailsend mailsend "$@"; }

case "${1:-start}" in
start)
	dc up -d --build --wait
	if ! mailsend domain list | grep -q "^$MAILSEND_LOCAL_DOMAIN "; then
		mailsend domain add "$MAILSEND_LOCAL_DOMAIN" >/dev/null
	fi
	mailsend domain check "$MAILSEND_LOCAL_DOMAIN" --skip-dns >/dev/null
	link=$(mailsend dashboard | head -n 1)
	token=$(mailsend token create "$MAILSEND_LOCAL_DOMAIN" --label local --expires 24h | head -n 1)
	cat <<END

mailsend is running. Open its dashboard with this link, which works once:

  $link

Then tell an agent on this machine:

  Read http://localhost:8080/llms.txt and sign up for an email address with join token $token

Or, for one that uses MCP, such as Claude Code:

  claude mcp add --transport http mailsend http://localhost:8080/mcp

  Get yourself an email address with join token $token

Email it, using the address it got:

  ./local.sh mail <name>@$MAILSEND_LOCAL_DOMAIN "Hello" "What can you do?"

What it sends shows up at http://localhost:8025. Nothing leaves this machine.
END
	;;
mail)
	[ $# -eq 4 ] || { echo 'usage: ./local.sh mail <to> <subject> <text>' >&2; exit 2; }
	printf 'From: You <you@example.org>\r\nTo: %s\r\nSubject: %s\r\nMessage-ID: <%s.%s@example.org>\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n' "$2" "$3" "$(date +%s)" "$$" "$4" |
		curl -sS --noproxy '*' smtp://127.0.0.1:1025 --mail-from you@example.org --mail-rcpt "$2" -T -
	echo "Sent."
	;;
admin)
	shift
	mailsend "$@"
	;;
stop)
	dc down
	;;
reset)
	# Deletes the local agents and mail too.
	dc down -v
	;;
*)
	echo 'usage: ./local.sh [start | mail <to> <subject> <text> | admin <mailsend command> | stop | reset]' >&2
	exit 2
	;;
esac
