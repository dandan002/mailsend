#!/bin/sh
# Checks the models in this folder with TLC, which tries every order things can happen in. Needs Java.
set -eu
cd "$(dirname "$0")"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
jar=${TLA2TOOLS:-$tmp/tla2tools.jar}
if [ ! -f "$jar" ]; then
	curl -fsSL -o "$jar" https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar
	echo "936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88  $jar" | sha256sum -c - >/dev/null
fi
bad=0

# check <holds|fails> <what> <module> <constants> <checks>
check() {
	printf 'SPECIFICATION Spec\nCONSTANTS %s\n%b\n' "$4" "$5" >"$tmp/$3.cfg"
	cp "$3.tla" "$tmp/"
	(cd "$tmp" && java -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers auto -deadlock -metadir "$tmp/states" "$3.tla") >"$tmp/out" 2>&1 || true
	if grep -q 'No error has been found' "$tmp/out"; then got=holds; elif grep -qE 'is violated|were violated' "$tmp/out"; then got=fails; else got=broken; fi
	states=$(sed -n 's/.* \([0-9]*\) distinct states found.*/\1/p' "$tmp/out" | tail -1)
	if [ "$got" = "$1" ]; then
		echo "ok    $2: $got ($states states)"
	else
		echo "WRONG $2: $got, but should be $1"
		cat "$tmp/out"
		bad=1
	fi
}

outbox='Rcpts = {r1, r2} MaxAttempts = 3 MaxSlow = 2 CanSuspend = TRUE'
rules='INVARIANTS NobodyForgotten SettledStaysSettled FailedMeansNobody\nPROPERTY Ends'
check holds 'outbox' Outbox "$outbox Workers = {w1, w2} MaxCrashes = 1 Merge = TRUE" "$rules"
check holds 'outbox, one worker, no crash: once each' Outbox "$outbox Workers = {w1} MaxCrashes = 0 Merge = TRUE" 'INVARIANT OnlyOnce'
mailbox='Writers = {a, b, c} MaxDrops = 1'
check holds 'reading mail' Mailbox "$mailbox Lock = TRUE SubscribeFirst = TRUE" 'INVARIANTS NothingSkipped NoLostWakeup\nPROPERTY AllArrives'
webhook='Workers = {w1, w2} MaxAttempts = 2 MaxCrashes = 1 MaxSlow = 2 MaxRetries = 1'
check holds 'webhooks' Webhook "$webhook SuccessWins = TRUE" 'INVARIANTS DeliveredIsTrue FailedIsTrue\nPROPERTY Ends'

# Designs known to be wrong, to show the checks can tell.
check fails 'outbox where the last to record wins' Outbox "$outbox Workers = {w1, w2} MaxCrashes = 1 Merge = FALSE" "$rules"
check fails 'numbers given out without the lock' Mailbox "$mailbox Lock = FALSE SubscribeFirst = TRUE" 'INVARIANT NothingSkipped'
check fails 'looking for mail before listening' Mailbox "$mailbox Lock = TRUE SubscribeFirst = FALSE" 'INVARIANT NoLostWakeup'
check fails 'webhooks where a failure can hide a success' Webhook "$webhook SuccessWins = FALSE" 'INVARIANT FailedIsTrue'
exit $bad
