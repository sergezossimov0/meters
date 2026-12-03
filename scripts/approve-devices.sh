#!/usr/bin/env bash
# Demo of the stand: approves every pending device for the customer "demo",
# so the server starts keeping the simulators' readings.
#
#   set -a; . ./.env; set +a        # ADMIN_LOGIN, ADMIN_PASSWORD, DEMO_PASSWORD
#   scripts/approve-devices.sh      # BASE_URL defaults to http://localhost:8080
#
# The customer "demo" is registered with DEMO_PASSWORD on the first run; then
# log in as demo to see the devices, readings and consumption. The subtype
# follows the simulator's model (SimWater-1 → cold_water, SimGas-1 →
# natural_gas, SimPower-1 → active_energy, SimHeat-1 → heat); other models
# are skipped. The address is "Демо, кв. <id>".
#
# The initial value is 0: the server does not know a pending device's count
# (its readings are not kept before approval, spec п. 5), and 0 never makes a
# false decrease. The cost: on the day of approval the consumption equals the
# whole count of the meter. Look at consumption from the next day on.
#
# Running it again approves the devices that appeared since. Needs curl and
# jq; passwords and tokens go through files in a private temp directory.
set -euo pipefail

BASE_URL=${BASE_URL:-http://localhost:8080}
: "${ADMIN_LOGIN:?set ADMIN_LOGIN (e.g. set -a; . ./.env; set +a)}"
: "${ADMIN_PASSWORD:?set ADMIN_PASSWORD}"
: "${DEMO_PASSWORD:?set DEMO_PASSWORD in .env (at least 8 bytes)}"
export ADMIN_LOGIN ADMIN_PASSWORD DEMO_PASSWORD
DEMO_LOGIN=demo

umask 077
tmp=$(mktemp -d "${TMPDIR:-/tmp}/approve.XXXXXX")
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

jq -n --arg login "$DEMO_LOGIN" '{login: $login, password: env.DEMO_PASSWORD}' >"$tmp/req"
call POST /api/user/register
case $code in
200) echo "registered customer $DEMO_LOGIN" ;;
409) echo "customer $DEMO_LOGIN already exists" ;;
*) die "register $DEMO_LOGIN: $code" ;;
esac

jq -n '{login: env.ADMIN_LOGIN, password: env.ADMIN_PASSWORD}' >"$tmp/req"
call POST /api/user/login
[ "$code" = 200 ] || die "admin login: $code"
jq -er '"Authorization: Bearer " + .token' "$tmp/body" >"$tmp/auth" || die "no token in the answer"

call GET '/api/devices?status=pending'
[ "$code" = 200 ] || die "list pending devices: $code"
jq -c '.[] | {id, model}' "$tmp/body" >"$tmp/pending"

approved=0 skipped=0 failed=0
while read -r dev; do
	id=$(jq -r .id <<<"$dev")
	model=$(jq -r .model <<<"$dev")
	case $model in
	SimWater-1) subtype=cold_water ;;
	SimGas-1) subtype=natural_gas ;;
	SimPower-1) subtype=active_energy ;;
	SimHeat-1) subtype=heat ;;
	*)
		printf 'skip device %s: unknown model %s\n' "$id" "$model" >&2
		skipped=$((skipped + 1))
		continue
		;;
	esac
	jq -n --arg s "$subtype" --arg o "$DEMO_LOGIN" --arg a "Демо, кв. $id" \
		'{subtype_code: $s, owner_login: $o, address: $a, initial_value: "0"}' >"$tmp/req"
	call POST "/api/admin/devices/$id/approve"
	if [ "$code" = 200 ]; then
		approved=$((approved + 1))
	else
		# 409: approved meanwhile by someone else; anything else is worth a look.
		printf 'device %s: %s %s\n' "$id" "$code" "$(jq -r '.error // empty' "$tmp/body")" >&2
		failed=$((failed + 1))
	fi
done <"$tmp/pending"

echo "approved $approved, skipped $skipped, failed $failed (owner: $DEMO_LOGIN)"
[ "$failed" = 0 ]
