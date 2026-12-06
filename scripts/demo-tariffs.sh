#!/usr/bin/env bash
# Demo of the stand: tariffs for the subtypes the simulators' devices get
# (see approve-devices.sh), all from 2026-01-01:
#
#   cold_water     180.00 per m3
#   natural_gas     30.50 per m3
#   active_energy   25.69 per kWh
#   heat            — none on purpose: its lines show "price": null and the
#                     bill "needs_review": true (spec п. 8.2)
#
#   set -a; . ./.env; set +a        # ADMIN_LOGIN, ADMIN_PASSWORD
#   scripts/demo-tariffs.sh         # BASE_URL defaults to http://localhost:8080
#
# Running it again is harmless: a tariff already there answers 409 and is
# reported as such. At the end it prints the bill of demo for this month (in
# TIMEZONE, default Asia/Almaty), as GET /api/bills/<YYYY-MM>?owner=demo gives
# it. Needs curl, jq and column; the token goes through a file in a private
# temp directory.
set -euo pipefail

BASE_URL=${BASE_URL:-http://localhost:8080}
: "${ADMIN_LOGIN:?set ADMIN_LOGIN (e.g. set -a; . ./.env; set +a)}"
: "${ADMIN_PASSWORD:?set ADMIN_PASSWORD}"
export ADMIN_LOGIN ADMIN_PASSWORD
VALID_FROM=2026-01-01

umask 077
tmp=$(mktemp -d "${TMPDIR:-/tmp}/tariffs.XXXXXX")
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
: >"$tmp/req"

jq -n '{login: env.ADMIN_LOGIN, password: env.ADMIN_PASSWORD}' >"$tmp/req"
call POST /api/user/login
[ "$code" = 200 ] || die "admin login: $code"
jq -er '"Authorization: Bearer " + .token' "$tmp/body" >"$tmp/auth" || die "no token in the answer"

failed=0
for t in cold_water:180.00 natural_gas:30.50 active_energy:25.69; do
	subtype=${t%%:*} price=${t#*:}
	jq -n --arg s "$subtype" --arg p "$price" --arg d "$VALID_FROM" \
		'{subtype_code: $s, price: $p, valid_from: $d}' >"$tmp/req"
	call POST /api/admin/tariffs
	case $code in
	201) printf 'tariff %-14s %8s from %s\n' "$subtype" "$price" "$VALID_FROM" ;;
	409) printf 'tariff %-14s from %s already exists\n' "$subtype" "$VALID_FROM" ;;
	*)
		printf 'tariff %s: %s %s\n' "$subtype" "$code" "$(jq -r '.error // empty' "$tmp/body")" >&2
		failed=$((failed + 1))
		;;
	esac
done
echo "heat has no tariff on purpose: its bill lines need review"

# The bill of demo for this month in TIMEZONE, as the server counts it.
month=$(TZ=${TIMEZONE:-Asia/Almaty} date +%Y-%m)
call GET "/api/bills/$month?owner=demo"
[ "$code" = 200 ] || die "bill of demo for $month: $code"
printf '\nbill of demo for %s:\n' "$month"
jq -r '.lines[] | [.serial, .subtype, .consumption, (.price // "—"), (.amount // "—"), (.reasons | join(","))] | @tsv' "$tmp/body" |
	column -t -s $'\t'
jq -r '"total \(.total), needs_review \(.needs_review), \(.lines | length) lines"' "$tmp/body"
[ "$failed" = 0 ]
