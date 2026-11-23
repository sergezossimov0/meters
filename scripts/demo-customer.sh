#!/usr/bin/env bash
# Demo of the stand through the customer's eyes: logs in as demo (the owner
# approve-devices.sh gives the devices) and prints what the customer API
# shows — the number of devices, the open anomalies by code and the bill for
# this month (in TIMEZONE, default Asia/Almaty).
#
#   set -a; . ./.env; set +a        # DEMO_PASSWORD
#   scripts/demo-customer.sh        # BASE_URL defaults to http://localhost:8080
#
# Read-only: it changes nothing on the server. Needs curl and jq; the token
# goes through a file in a private temp directory.
set -euo pipefail

BASE_URL=${BASE_URL:-http://localhost:8080}
: "${DEMO_PASSWORD:?set DEMO_PASSWORD (e.g. set -a; . ./.env; set +a)}"
export DEMO_PASSWORD

umask 077
tmp=$(mktemp -d "${TMPDIR:-/tmp}/customer.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

die() {
	printf 'error: %s\n' "$1" >&2
	if [ -s "$tmp/body" ]; then printf '       %s\n' "$(head -c 300 "$tmp/body")" >&2; fi
	exit 1
}

# call METHOD PATH — sends $tmp/req if not empty, with the token in
# $tmp/auth if present; status in $code, answer in $tmp/body.
call() {
	local args=(-sS -o "$tmp/body" -w '%{http_code}' -X "$1")
	if [ -s "$tmp/req" ]; then args+=(-H 'Content-Type: application/json' --data-binary "@$tmp/req"); fi
	if [ -s "$tmp/auth" ]; then args+=(-H "@$tmp/auth"); fi
	code=$(curl "${args[@]}" "$BASE_URL$2") || die "cannot reach $BASE_URL"
	: >"$tmp/req"
}

jq -n '{login: "demo", password: env.DEMO_PASSWORD}' >"$tmp/req"
call POST /api/user/login
[ "$code" = 200 ] || die "demo login: $code"
jq -er '"Authorization: Bearer " + .token' "$tmp/body" >"$tmp/auth" || die "no token in the answer"
echo "logged in as demo (role customer)"

call GET /api/devices
[ "$code" = 200 ] || die "devices: $code"
jq -r '"devices: \(length) (" + (group_by(.status) | map("\(.[0].status) \(length)") | join(", ")) + ")"' "$tmp/body"

call GET '/api/anomalies?status=open'
[ "$code" = 200 ] || die "anomalies: $code"
jq -r '"open anomalies: \(length)" + (if length > 0 then " (" + (group_by(.code) | map("\(.[0].code) \(length)") | join(", ")) + ")" else "" end)' "$tmp/body"

month=$(TZ=${TIMEZONE:-Asia/Almaty} date +%Y-%m)
call GET "/api/bills/$month"
[ "$code" = 200 ] || die "bill for $month: $code"
jq -r --arg m "$month" '"bill for \($m): total \(.total), needs_review \(.needs_review), \(.lines | length) lines"' "$tmp/body"
