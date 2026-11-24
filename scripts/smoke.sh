#!/usr/bin/env bash
# Smoke test of a running stand: admin login, customer registration, role
# checks, meter type catalogue (L1); gateways and batches of readings (L2);
# heartbeat, gateway status and the status page (L4); device approval,
# readings and consumption (L5); device state and anomalies (L6); tariffs
# and monthly bills (L7). Exits non-zero on the first failure.
#
#   ( set -a; . ./.env; set +a; scripts/smoke.sh )
#
# .env gives ADMIN_LOGIN, ADMIN_PASSWORD and KEY; the subshell keeps them
# out of the calling shell. BASE_URL defaults to http://localhost:8080.
#
# KEY must be the server's HashSHA256 key; empty means the server runs
# without signing, and the signature checks are skipped.
#
# Needs curl, jq, openssl, and go when KEY is set: the HMAC helper
# scripts/hmac.go is built into the temp directory, because openssl takes an
# HMAC key only as an argument. Passwords, tokens and keys never appear on a
# command line (they would be visible in ps): request bodies and the
# Authorization and X-Gateway-Key headers go through files in a private temp
# directory; jq and the helper read secrets from the environment. Each run
# registers a new customer (random password), adds one subtype
# (smoke_<time>) to "gas", creates a gateway smoke-<time> and a device
# SMOKE-<time>, approved for the customer and holding one reading, and a
# second customer smoke-<time>-b;
# the gateway's heartbeat makes it "online" on the status page for 30 s.
# L7 adds a second device SMOKE-<time>-2 of the subtype smoke_<time> and a
# tariff of that subtype from 2000-01-01: the subtype is new on each run, so
# the bill's numbers do not depend on other tariffs of the stand. The month
# is taken in TIMEZONE (default Asia/Almaty, as on the server).
set -euo pipefail

BASE_URL=${BASE_URL:-http://localhost:8080}
: "${ADMIN_LOGIN:?set ADMIN_LOGIN (run it as shown in the header)}"
: "${ADMIN_PASSWORD:?set ADMIN_PASSWORD}"
export ADMIN_LOGIN ADMIN_PASSWORD
KEY=${KEY:-}
export KEY

umask 077
tmp=$(mktemp -d "${TMPDIR:-/tmp}/smoke.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

if [ -n "$KEY" ]; then
	go build -o "$tmp/hmac" "$(dirname "$0")/hmac.go" || { echo "error: cannot build scripts/hmac.go (needs go)" >&2; exit 1; }
fi

run_id=$(date +%s)
CUSTOMER_LOGIN="smoke-$run_id"
CUSTOMER_PASSWORD=$(openssl rand -hex 12)
SUBTYPE_CODE="smoke_$run_id"
export CUSTOMER_LOGIN CUSTOMER_PASSWORD

pass=0
ok() { pass=$((pass + 1)); printf '  ok   %s\n' "$1"; }
fail() {
	printf '  FAIL %s\n' "$1" >&2
	if [ -s "$tmp/body" ]; then printf '       body: %s\n' "$(head -c 300 "$tmp/body")" >&2; fi
	exit 1
}

# call METHOD PATH [TOKEN] — sends $tmp/req (if not empty) as JSON, leaves the
# status in $code and the response in $tmp/body.
call() {
	local method=$1 path=$2 token=${3:-}
	local args=(-sS -o "$tmp/body" -w '%{http_code}' -X "$method")
	if [ -s "$tmp/req" ]; then
		args+=(-H 'Content-Type: application/json' --data-binary "@$tmp/req")
	fi
	if [ -n "$token" ]; then
		printf 'Authorization: Bearer %s\n' "$token" >"$tmp/auth"
		args+=(-H "@$tmp/auth")
	fi
	code=$(curl "${args[@]}" "$BASE_URL$path")
	: >"$tmp/req"
	rm -f "$tmp/auth"
}

expect() { # expect CODE DESCRIPTION
	if [ "$code" = "$1" ]; then ok "$2 → $1"; else fail "$2: got $code, want $1"; fi
}

token() { jq -er '.token' "$tmp/body" || fail "no token in the response"; }

subtype_req() {
	jq -n --arg code "$SUBTYPE_CODE" '{type_code: "gas", code: $code, name: "Smoke test", unit: "m3"}' >"$tmp/req"
}

echo "smoke test against $BASE_URL"
: >"$tmp/req"

call GET /ping
expect 200 "GET /ping"

jq -n '{login: env.ADMIN_LOGIN, password: env.ADMIN_PASSWORD}' >"$tmp/req"
call POST /api/user/login
expect 200 "admin login"
admin=$(token)

# The customer's random password is certainly not the admin's.
jq -n '{login: env.ADMIN_LOGIN, password: env.CUSTOMER_PASSWORD}' >"$tmp/req"
call POST /api/user/login
expect 401 "admin login with a wrong password"

jq -n '{login: env.CUSTOMER_LOGIN, password: env.CUSTOMER_PASSWORD}' >"$tmp/req"
call POST /api/user/register
expect 200 "register customer $CUSTOMER_LOGIN"
customer=$(token)

jq -n '{login: env.CUSTOMER_LOGIN, password: env.CUSTOMER_PASSWORD}' >"$tmp/req"
call POST /api/user/register
expect 409 "register the same login again"

call GET /api/meter-types
expect 401 "GET /api/meter-types without a token"

call GET /api/meter-types "$customer"
expect 200 "GET /api/meter-types as customer"
n=$(jq '[.[].subtypes[]] | length' "$tmp/body")
if [ "$n" -ge 8 ]; then ok "catalogue has $n subtypes (8 from the migration)"; else fail "catalogue has $n subtypes, want at least 8"; fi

subtype_req
call POST /api/admin/meter-types "$customer"
expect 403 "customer adds a subtype"

subtype_req
call POST /api/admin/meter-types "$admin"
expect 201 "admin adds subtype gas/$SUBTYPE_CODE"

subtype_req
call POST /api/admin/meter-types "$admin"
expect 409 "admin adds the same subtype again"

call GET /api/meter-types "$customer"
expect 200 "GET /api/meter-types after the change"
if jq -e --arg code "$SUBTYPE_CODE" '.[] | select(.code == "gas") | .subtypes[] | select(.code == $code)' "$tmp/body" >/dev/null; then
	ok "new subtype is visible to the customer"
else
	fail "new subtype is not in the catalogue"
fi

# --- L2: gateways and readings ---------------------------------------------

# sign FILE — hex HMAC-SHA256 of the file with $KEY (read from the environment).
sign() {
	"$tmp/hmac" <"$1"
}

# gw_send MODE [PATH FILE] — POSTs FILE (default $tmp/batch) to PATH
# (default /gateway/v1/readings) as the smoke gateway. MODE: ok, nokey (no
# X-Gateway-Key), badsig (wrong signature). Leaves the status in $code, the
# body in $tmp/body, headers in $tmp/headers.
gw_send() {
	local mode=$1 path=${2:-/gateway/v1/readings} file=${3:-$tmp/batch}
	local args=(-sS -o "$tmp/body" -D "$tmp/headers" -w '%{http_code}' -X POST
		-H 'Content-Type: application/json' --data-binary "@$file")
	if [ "$mode" != nokey ]; then args+=(-H "@$tmp/gwkey"); fi
	if [ -n "$KEY" ]; then
		if [ "$mode" = badsig ]; then
			args+=(-H "HashSHA256: $(printf '%064d' 0)")
		else
			args+=(-H "HashSHA256: $(sign "$file")")
		fi
	fi
	code=$(curl "${args[@]}" "$BASE_URL$path")
}

# signed — the answer carries a valid HashSHA256 (skipped without KEY).
signed() {
	[ -n "$KEY" ] || return 0
	local got
	got=$(awk 'tolower($1) == "hashsha256:" { print $2 }' "$tmp/headers" | tr -d '\r')
	if [ -n "$got" ] && [ "$got" = "$(sign "$tmp/body")" ]; then ok "answer is signed"; else fail "answer signature: got '$got'"; fi
}

# batch ID [VALUE [AGE_S [STATE]]] — the smoke device with a state and one
# reading (default "1.000" an hour ago, a healthy state).
healthy='{"battery_pct": 90, "rssi": -100, "error_codes": []}'
batch() {
	jq -n --arg id "$1" --arg serial "SMOKE-$run_id" --arg v "${2:-1.000}" --argjson age "${3:-3600}" \
		--argjson state "${4:-$healthy}" '{
		batch_id: $id,
		items: [{device_serial: $serial, model: "Smoke-1", device_status: $state,
			readings: [{measured_at: (now - $age | floor | todate), value: $v}]}]
	}' >"$tmp/batch"
}

jq -n --arg name "smoke-$run_id" '{name: $name}' >"$tmp/req"
call POST /api/admin/gateways "$customer"
expect 403 "customer creates a gateway"

jq -n --arg name "smoke-$run_id" '{name: $name}' >"$tmp/req"
call POST /api/admin/gateways "$admin"
expect 201 "admin creates gateway smoke-$run_id"
gw_id=$(jq -er '.id' "$tmp/body") || fail "no id in the response"
jq -er '"X-Gateway-Key: " + .key' "$tmp/body" >"$tmp/gwkey" || fail "no key in the response"

call GET /api/admin/gateways "$admin"
expect 200 "GET /api/admin/gateways"
if jq -e --argjson id "$gw_id" 'any(.[]; .id == $id) and all(.[]; has("key") | not)' "$tmp/body" >/dev/null; then
	ok "gateway is listed, no keys in the list"
else
	fail "gateway $gw_id is not listed or a key is shown"
fi

batch "smoke-$run_id-1"
gw_send ok
expect 200 "batch with a new device"
signed
if jq -e --arg serial "SMOKE-$run_id" '.accepted == 0 and .rejected == [{device_serial: $serial, index: 0, reason: "device_not_active"}]' "$tmp/body" >/dev/null; then
	ok "new device is pending: device_not_active"
else
	fail "unexpected answer for a new device"
fi
cp "$tmp/body" "$tmp/first"

gw_send ok
expect 200 "the same batch_id again"
if cmp -s "$tmp/first" "$tmp/body"; then ok "repeat returns the same answer"; else fail "repeat answered differently"; fi

gw_send nokey
expect 401 "batch without X-Gateway-Key"
signed

if [ -n "$KEY" ]; then
	gw_send badsig
	expect 400 "batch with a wrong HashSHA256"
	signed
else
	echo "  skip signature checks: KEY is not set"
fi

call POST "/api/admin/gateways/$gw_id/block" "$admin"
expect 200 "block the gateway"
batch "smoke-$run_id-2"
gw_send ok
expect 403 "batch from a blocked gateway"
signed

call POST "/api/admin/gateways/$gw_id/unblock" "$admin"
expect 200 "unblock the gateway"
gw_send ok
expect 200 "batch after unblocking"

# --- L4: heartbeat, status, status page ------------------------------------

# heartbeat SEQ — a snapshot of the smoke gateway with boot_id $boot_id.
heartbeat() {
	jq -n --arg boot "$boot_id" --argjson seq "$1" '{
		boot_id: $boot, seq: $seq, sent_at: (now | floor | todate), report_interval_s: 10,
		uptime_s: 60, buffered_readings: 0, devices_heard: 1,
		totals: {readings_collected: 1, batches_sent: 1, send_errors: 0, send_retries: 0},
		host: {mem_total_bytes: 1073741824, mem_free_bytes: 536870912, cpu_pct: [12.5, 3], disk_free_bytes: 1073741824},
		runtime: {heap_alloc_bytes: 1048576, goroutines: 10}
	}' >"$tmp/hb"
}
# A random UUID v4 (RFC 9562): version 4, variant 10xx.
h=$(openssl rand -hex 16)
boot_id="${h:0:8}-${h:8:4}-4${h:13:3}-$(printf %x $((0x${h:16:1} & 3 | 8)))${h:17:3}-${h:20:12}"

call GET "/api/admin/gateways/$gw_id/status" "$admin"
expect 404 "status before the first heartbeat"

heartbeat 1
gw_send ok /gateway/v1/heartbeat "$tmp/hb"
expect 200 "heartbeat seq 1"
signed
if jq -e '.applied == true' "$tmp/body" >/dev/null; then ok "snapshot applied"; else fail "snapshot not applied"; fi

gw_send ok /gateway/v1/heartbeat "$tmp/hb"
expect 200 "the same heartbeat again"
if jq -e '.applied == false' "$tmp/body" >/dev/null; then ok "repeat is not applied"; else fail "repeat was applied"; fi

heartbeat 0
gw_send ok /gateway/v1/heartbeat "$tmp/hb"
expect 400 "heartbeat with seq 0"
signed

call GET "/api/admin/gateways/$gw_id/status" "$customer"
expect 403 "customer reads the gateway status"

call GET "/api/admin/gateways/$gw_id/status" "$admin"
expect 200 "GET /api/admin/gateways/$gw_id/status"
if jq -e --arg boot "$boot_id" '.heartbeat.boot_id == $boot and .heartbeat.seq == 1 and .received_at != null' "$tmp/body" >/dev/null; then
	ok "status shows the applied snapshot"
else
	fail "status does not show the snapshot"
fi

call GET /api/admin/gateways "$admin"
expect 200 "GET /api/admin/gateways after the heartbeat"
if jq -e --argjson id "$gw_id" '.[] | select(.id == $id) | .connection == "online" and .last_heartbeat_at != null' "$tmp/body" >/dev/null; then
	ok "gateway is online"
else
	fail "gateway $gw_id is not online"
fi

call GET /
expect 200 "GET / (status page, no token)"
if grep -q "smoke-$run_id" "$tmp/body"; then ok "status page lists gateway smoke-$run_id"; else fail "gateway smoke-$run_id is not on the page"; fi

# --- L5: devices, readings, consumption ------------------------------------

call GET /api/devices "$customer"
expect 200 "customer lists devices"
if jq -e 'length == 0' "$tmp/body" >/dev/null; then ok "customer has no devices yet"; else fail "customer sees devices before approval"; fi

call GET '/api/devices?status=pending' "$admin"
expect 200 "admin lists pending devices"
dev_id=$(jq -er --arg serial "SMOKE-$run_id" '.[] | select(.serial == $serial) | .id' "$tmp/body") ||
	fail "device SMOKE-$run_id is not pending"
ok "device SMOKE-$run_id is pending (id $dev_id)"

approve_req() {
	jq -n --arg o "$CUSTOMER_LOGIN" --arg v "$1" \
		'{subtype_code: "cold_water", owner_login: $o, address: "Smoke test", initial_value: $v}' >"$tmp/req"
}
approve_req 0.5
call POST "/api/admin/devices/$dev_id/approve" "$customer"
expect 403 "customer approves a device"

jq -n '{subtype_code: "cold_water", owner_login: "nobody-here", address: "Smoke test", initial_value: "0"}' >"$tmp/req"
call POST "/api/admin/devices/$dev_id/approve" "$admin"
expect 422 "approve for an unknown owner"

approve_req 0.5
call POST "/api/admin/devices/$dev_id/approve" "$admin"
expect 200 "admin approves SMOKE-$run_id for $CUSTOMER_LOGIN"
if jq -e --arg o "$CUSTOMER_LOGIN" '.status == "active" and .owner_login == $o and .initial_value == "0.500" and .unit == "m3"' "$tmp/body" >/dev/null; then
	ok "device is active with owner, unit and initial value"
else
	fail "unexpected approved device"
fi

approve_req 0.5
call POST "/api/admin/devices/$dev_id/approve" "$admin"
expect 409 "approve the same device again"

batch "smoke-$run_id-3" 2.000 1800
gw_send ok
expect 200 "batch of the approved device"
if jq -e '.accepted == 1 and .rejected == []' "$tmp/body" >/dev/null; then ok "reading accepted"; else fail "reading not accepted"; fi

call GET /api/devices "$customer"
expect 200 "customer lists devices after approval"
if jq -e --arg serial "SMOKE-$run_id" 'length == 1 and .[0].serial == $serial and (.[0] | has("owner_login") | not)' "$tmp/body" >/dev/null; then
	ok "customer sees the device, without owner_login"
else
	fail "customer's device list is wrong"
fi

from=$(jq -nr 'now - 7200 | floor | todate')
to=$(jq -nr 'now + 3600 | floor | todate')
call GET "/api/devices/$dev_id/readings?from=$from&to=$to" "$customer"
expect 200 "customer reads the readings"
if jq -e 'length == 1 and .[0].value == "2.000" and .[0].is_decrease == false' "$tmp/body" >/dev/null; then
	ok "the reading is there"
else
	fail "unexpected readings"
fi

# Yesterday to the day after tomorrow (UTC dates) covers today in any
# TIMEZONE: consumption = the reading 2.000 - the initial 0.500.
day_from=$(jq -nr 'now - 86400 | strftime("%Y-%m-%d")')
day_to=$(jq -nr 'now + 2 * 86400 | strftime("%Y-%m-%d")')
call GET "/api/devices/$dev_id/consumption?from=$day_from&to=$day_to&granularity=day" "$customer"
expect 200 "customer reads the consumption by days"
if jq -e '.unit == "m3" and (.periods | length == 3) and ([.periods[].consumption | tonumber] | add == 1.5)' "$tmp/body" >/dev/null; then
	ok "consumption over 3 days is 1.500"
else
	fail "unexpected consumption"
fi

OTHER_LOGIN="smoke-$run_id-b"
export OTHER_LOGIN
jq -n '{login: env.OTHER_LOGIN, password: env.CUSTOMER_PASSWORD}' >"$tmp/req"
call POST /api/user/register
expect 200 "register a second customer $OTHER_LOGIN"
other=$(token)
call GET "/api/devices/$dev_id/readings?from=$from&to=$to" "$other"
expect 404 "another customer reads the device"

call POST "/api/admin/devices/$dev_id/block" "$admin"
expect 200 "block the device"
batch "smoke-$run_id-4" 2.500 900
gw_send ok
expect 200 "batch of the blocked device"
if jq -e '.accepted == 0 and .rejected[0].reason == "device_blocked"' "$tmp/body" >/dev/null; then ok "reading refused: device_blocked"; else fail "a blocked device's reading was not refused"; fi

call POST "/api/admin/devices/$dev_id/unblock" "$admin"
expect 200 "unblock the device"

# --- L6: device state and anomalies ---------------------------------------
# The states below are newer than every earlier one of the smoke device
# (the last was 15 min ago), so each is accepted.

open_codes() { # open_codes TOKEN — the open anomaly codes of the caller, sorted
	call GET '/api/anomalies?status=open' "$1"
	[ "$code" = 200 ] || fail "GET /api/anomalies: $code"
	jq -r --arg serial "SMOKE-$run_id" '[.[] | select(.device_serial == $serial) | .code] | sort | join(",")' "$tmp/body"
}

batch "smoke-$run_id-5" 2.100 600 '{"battery_pct": 10, "rssi": -110, "error_codes": ["E1"]}'
gw_send ok
expect 200 "batch with a low battery and an error code"

call GET /api/devices "$customer"
expect 200 "customer lists devices with state"
if jq -e '.[0].state.battery_pct == 10 and .[0].state.error_codes == ["E1"] and .[0].state.reported_at != null' "$tmp/body" >/dev/null; then
	ok "device state: 10 %, E1"
else
	fail "unexpected device state"
fi

got=$(open_codes "$customer")
if [ "$got" = "device_error,low_battery" ]; then ok "open anomalies: device_error, low_battery"; else fail "open anomalies: '$got'"; fi

call GET /api/anomalies "$other"
expect 200 "another customer lists anomalies"
if jq -e --arg serial "SMOKE-$run_id" 'all(.[]; .device_serial != $serial)' "$tmp/body" >/dev/null; then
	ok "another customer does not see them"
else
	fail "another customer sees the smoke device's anomalies"
fi

batch "smoke-$run_id-6" 2.200 300 '{"battery_pct": 25, "error_codes": []}'
gw_send ok
expect 200 "batch with a new battery and no errors"
got=$(open_codes "$customer")
if [ -z "$got" ]; then ok "both anomalies closed by the device"; else fail "still open: '$got'"; fi

batch "smoke-$run_id-7" 1.500 120
gw_send ok
expect 200 "batch with a reading below the previous one"
got=$(open_codes "$customer")
if [ "$got" = "decrease" ]; then ok "open anomaly: decrease"; else fail "open anomalies: '$got'"; fi
anomaly_id=$(jq -er --arg serial "SMOKE-$run_id" '[.[] | select(.device_serial == $serial and .code == "decrease")][0].id' "$tmp/body") ||
	fail "no decrease anomaly id"

call POST "/api/admin/anomalies/$anomaly_id/resolve" "$customer"
expect 403 "customer resolves an anomaly"
call POST "/api/admin/anomalies/$anomaly_id/resolve" "$admin"
expect 200 "admin resolves the decrease"
if jq -e '.status == "resolved" and .resolved_at != null' "$tmp/body" >/dev/null; then ok "anomaly resolved"; else fail "anomaly not resolved"; fi
call POST "/api/admin/anomalies/$anomaly_id/resolve" "$admin"
expect 200 "resolve it again"

call GET /
expect 200 "GET / with anomaly counters"
if grep -q "Открытые аномалии" "$tmp/body"; then ok "status page shows open anomalies"; else fail "no anomaly block on the page"; fi

# --- L7: tariffs and monthly bills ------------------------------------------
# SMOKE-<time>-2 (subtype smoke_<time>, initial 1) gets one reading 3.500 an
# hour ago: this month's consumption is 2.500 wherever the hour falls (the
# reading is before the month's end; the start counts from the initial
# value, the device being approved now). 2.500 × 10.002 = 25.005 → 25.01.

month=$(TZ=${TIMEZONE:-Asia/Almaty} date +%Y-%m)
serial2="SMOKE-$run_id-2"
jq -n --arg id "smoke-$run_id-8" --arg serial "$serial2" '{
	batch_id: $id,
	items: [{device_serial: $serial, model: "Smoke-1", device_status: {"battery_pct": 90, "error_codes": []},
		readings: [{measured_at: (now - 3600 | floor | todate), value: "3.500"}]}]
}' >"$tmp/batch"
gw_send ok
expect 200 "batch of a new device $serial2"

call GET '/api/devices?status=pending' "$admin"
expect 200 "admin lists pending devices"
dev2_id=$(jq -er --arg serial "$serial2" '.[] | select(.serial == $serial) | .id' "$tmp/body") ||
	fail "device $serial2 is not pending"
jq -n --arg s "$SUBTYPE_CODE" --arg o "$CUSTOMER_LOGIN" \
	'{subtype_code: $s, owner_login: $o, address: "Smoke test", initial_value: "1"}' >"$tmp/req"
call POST "/api/admin/devices/$dev2_id/approve" "$admin"
expect 200 "admin approves $serial2 as $SUBTYPE_CODE"
batch2() { # the same reading again: it was refused while pending
	jq --arg id "$1" '.batch_id = $id' "$tmp/batch" >"$tmp/batch2" && mv "$tmp/batch2" "$tmp/batch"
}
batch2 "smoke-$run_id-9"
gw_send ok
expect 200 "the reading of $serial2 again, now accepted"
if jq -e '.accepted == 1' "$tmp/body" >/dev/null; then ok "reading 3.500 accepted"; else fail "reading of $serial2 not accepted"; fi

# line SERIAL — the line of the device in $tmp/body (a bill).
line() { jq -c --arg serial "$1" '.lines[] | select(.serial == $serial)' "$tmp/body"; }

call GET "/api/bills/$month" "$customer"
expect 200 "customer's bill for $month before the tariff"
if line "$serial2" | jq -e '.price == null and .amount == null and .reasons == ["no_tariff"] and .consumption == "2.500"' >/dev/null &&
	jq -e '.needs_review == true' "$tmp/body" >/dev/null; then
	ok "no tariff: price and amount are null, needs_review"
else
	fail "unexpected line without a tariff: $(line "$serial2")"
fi

tariff_req() { # tariff_req SUBTYPE PRICE VALID_FROM
	jq -n --arg s "$1" --arg p "$2" --arg d "$3" '{subtype_code: $s, price: $p, valid_from: $d}' >"$tmp/req"
}
tariff_req "$SUBTYPE_CODE" 10.002 2000-01-01
call POST /api/admin/tariffs "$customer"
expect 403 "customer creates a tariff"
tariff_req "$SUBTYPE_CODE" 10.002 2000-01-01
call POST /api/admin/tariffs "$admin"
expect 201 "admin creates a tariff of $SUBTYPE_CODE"
if jq -e '.price == "10.002" and .valid_from == "2000-01-01" and .unit == "m3"' "$tmp/body" >/dev/null; then
	ok "tariff 10.002 from 2000-01-01"
else
	fail "unexpected tariff"
fi
tariff_req "$SUBTYPE_CODE" 20 2000-01-01
call POST /api/admin/tariffs "$admin"
expect 409 "a second tariff on the same date"
tariff_req "nope_$run_id" 1 2000-01-01
call POST /api/admin/tariffs "$admin"
expect 422 "a tariff of an unknown subtype"
tariff_req "$SUBTYPE_CODE" 1.23456 2000-02-01
call POST /api/admin/tariffs "$admin"
expect 400 "a price with 5 fraction digits"

call GET "/api/admin/tariffs?subtype=$SUBTYPE_CODE" "$admin"
expect 200 "admin lists the subtype's tariffs"
if jq -e 'length == 1 and .[0].price == "10.002"' "$tmp/body" >/dev/null; then ok "one tariff listed"; else fail "unexpected tariff list"; fi

call GET "/api/bills/$month" "$customer"
expect 200 "customer's bill for $month"
if line "$serial2" | jq -e '.price == "10.002" and .amount == "25.01" and .consumption == "2.500" and .reasons == []' >/dev/null; then
	ok "2.500 × 10.002 = 25.01 (half-up from 25.005)"
else
	fail "unexpected line: $(line "$serial2")"
fi
# The decrease of SMOKE-<time> (L6) was resolved, but it was in this month.
if line "SMOKE-$run_id" | jq -e '.reasons | index("decrease")' >/dev/null &&
	jq -e '.needs_review == true and (.lines | length == 2)' "$tmp/body" >/dev/null; then
	ok "the resolved decrease still asks for review"
else
	fail "unexpected bill: $(head -c 400 "$tmp/body")"
fi
if jq -e '(.total | test("^[0-9]+\\.[0-9]{2}$")) and ([.lines[].amount | select(. != null) | tonumber] | add * 100 | round) == (.total | tonumber * 100 | round)' "$tmp/body" >/dev/null; then
	ok "total is the sum of the lines"
else
	fail "total does not add up"
fi

call GET "/api/bills/$month" "$other"
expect 200 "another customer's bill"
if jq -e '.lines == [] and .total == "0.00" and .needs_review == false' "$tmp/body" >/dev/null; then ok "another customer has no lines"; else fail "another customer sees lines"; fi

call GET "/api/bills/$month?owner=$CUSTOMER_LOGIN" "$admin"
expect 200 "admin's bill of $CUSTOMER_LOGIN"
if jq -e --arg o "$CUSTOMER_LOGIN" '(.lines | length == 2) and all(.lines[]; .owner_login == $o)' "$tmp/body" >/dev/null; then
	ok "admin sees the customer's two lines"
else
	fail "unexpected admin bill"
fi

call GET /api/bills/2026-13 "$customer"
expect 400 "a bill for month 13"

echo "all $pass checks passed"
