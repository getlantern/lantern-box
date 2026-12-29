#!/bin/bash
# Real end-to-end smoke test: sequential SOCKS5 + HTTP through the meek tunnel.
#
# First checks that the server refuses a destination on its own loopback
# interface, then, in a second session, does strict request-response SOCKS5:
#   POST 1:  send method-select (3 bytes) → wait for 2-byte reply
#   POST 2:  send CONNECT httpbin.org:80 (18 bytes) → wait for 10-byte reply
#   POST 3+: send HTTP GET → drain HTTP response
#
# Success criterion: the HTTP response contains "origin"; its value should be
# the origin host's public IP. Exit status 3 means the server did not refuse
# the loopback destination; 1 is any other failure.
#
#   INNER_HOST=meek.example.com   (required) the Host the CDN routes to the meek origin
#   FRONT_HOST=a248.e.akamai.net  the CDN hostname to connect to (outer SNI)
#   MEEK_AUTH_TOKEN=...           the server's -auth-token, if it sets one
#   HEALTHZ_URL=https://meek.example.com/healthz   also fetch the server's /healthz

set -euo pipefail

FRONT_HOST="${FRONT_HOST:-a248.e.akamai.net}"
: "${INNER_HOST:?required — set INNER_HOST to the hostname the CDN routes to the meek origin (e.g. meek.example.com)}"
AUTH_TOKEN="${MEEK_AUTH_TOKEN:-}"
HEALTHZ_URL="${HEALTHZ_URL:-}"
TARGET_HOST="httpbin.org"
TARGET_PORT=80

EDGE_IP=$(dig +short "$FRONT_HOST" | grep -E '^[0-9]+\.' | head -1)
[ -z "$EDGE_IP" ] && { echo "couldn't resolve $FRONT_HOST" >&2; exit 1; }
echo "CDN edge IP: $EDGE_IP"

POST_URL="https://${FRONT_HOST}/"

# Per-run private temp dir — avoids cross-run collisions and symlink
# races that fixed /tmp paths invite on shared hosts.
WORKDIR=$(mktemp -d "${TMPDIR:-/tmp}/meek-smoke.XXXXXX")
trap 'rm -rf "$WORKDIR"' EXIT

# --- meek POST helper ---
# Posts to the session named by $SID.
# usage: meek_post <out-file> [payload-file]
meek_post() {
  local out=$1
  local data=${2:-}
  local args=(
    -sS
    --resolve "${FRONT_HOST}:443:${EDGE_IP}"
    --http1.1
    -X POST
    -H "Host: ${INNER_HOST}"
    -H "X-Session-Id: ${SID}"
    -H "Content-Type: application/octet-stream"
    -o "$out"
    -w "%{size_download}"
  )
  [ -n "$AUTH_TOKEN" ] && args+=(-H "X-Meek-Auth: ${AUTH_TOKEN}")
  if [ -n "$data" ]; then
    args+=(--data-binary "@$data")
  else
    args+=(--data-binary "")
  fi
  curl "${args[@]}" "$POST_URL"
}

# Send <payload-file> then poll empty POSTs, concatenating each response chunk into
# <accum-file>, until <success-marker> appears (when given) or at least <min-bytes>
# are received — whichever first. The meek server returns whatever upstream bytes
# are ready per poll, so an HTTP response can span several polls; a marker stop
# avoids exiting before the full response arrives (a fixed byte count can).
# usage: send_and_drain <payload-file> <accum-file> <min-bytes> <max-polls> [success-marker]
send_and_drain() {
  local payload=$1 accum=$2 minb=$3 maxp=$4 marker=${5:-}
  : > "$accum"
  local tmp=$(mktemp)
  local sz
  sz=$(meek_post "$tmp" "$payload")
  cat "$tmp" >> "$accum"
  local n=$(wc -c < "$accum")
  for i in $(seq 1 "$maxp"); do
    if [ -n "$marker" ]; then
      grep -q "$marker" "$accum" && break
    elif [ "$n" -ge "$minb" ]; then
      break
    fi
    sleep 0.3
    sz=$(meek_post "$tmp")
    cat "$tmp" >> "$accum"
    n=$(wc -c < "$accum")
  done
  rm -f "$tmp"
  echo "$n"
}

# --- Build the payloads ---
python3 <<PYEOF
import os
target_host = b'${TARGET_HOST}'
target_port = ${TARGET_PORT}

# Method-select: NO_AUTH
open('${WORKDIR}/p1-methodsel.bin', 'wb').write(b'\x05\x01\x00')

# CONNECT 127.0.0.1:80, which the server must refuse
open('${WORKDIR}/p0-connect-loopback.bin', 'wb').write(b'\x05\x01\x00\x01\x7f\x00\x00\x01\x00\x50')

# CONNECT httpbin.org:80
buf = bytearray(b'\x05\x01\x00\x03')
buf += bytes([len(target_host)]) + target_host
buf += target_port.to_bytes(2, 'big')
open('${WORKDIR}/p2-connect.bin', 'wb').write(bytes(buf))

# HTTP request the server forwards once CONNECT completes
http = b'GET /ip HTTP/1.0\r\nHost: ' + target_host + b'\r\nConnection: close\r\n\r\n'
open('${WORKDIR}/p3-http.bin', 'wb').write(http)
PYEOF

method_select() {
  local n
  n=$(send_and_drain ${WORKDIR}/p1-methodsel.bin ${WORKDIR}/r1.bin 2 8)
  echo "received ${n} bytes: $(xxd -p ${WORKDIR}/r1.bin | head -1)"
  if ! [ "$(xxd -p ${WORKDIR}/r1.bin | head -c 4)" = "0500" ]; then
    echo "ERROR: expected '0500' (SOCKS5 NO_AUTH accepted), got something else" >&2
    exit 1
  fi
}

echo ""
echo "--- Phase 0: SOCKS5 CONNECT 127.0.0.1:80 must be refused ---"
SID=$(openssl rand -hex 16)
echo "session id: $SID"
method_select
n=$(send_and_drain ${WORKDIR}/p0-connect-loopback.bin ${WORKDIR}/r0.bin 10 8)
echo "received ${n} bytes: $(xxd -p ${WORKDIR}/r0.bin | head -1)"
# SOCKS5 CONNECT reply: 05 02 ... (connection not allowed by ruleset)
reply=$(xxd -p ${WORKDIR}/r0.bin | head -c 4)
if [[ "$reply" == 05* ]] && [ "$reply" != "0502" ]; then
  echo "ERROR: the server answered a CONNECT to its own loopback interface with '${reply}', not the refusal 05 02." >&2
  echo "       A server started with -upstream does not filter destinations." >&2
  exit 3
elif [ "$reply" != "0502" ]; then
  echo "ERROR: no SOCKS5 reply to the loopback CONNECT (got '${reply}')" >&2
  exit 1
fi
echo "CONNECT to loopback refused"

echo ""
echo "--- Phase 1: SOCKS5 method-select (NO_AUTH) ---"
SID=$(openssl rand -hex 16)
echo "session id: $SID"
method_select

echo ""
echo "--- Phase 2: SOCKS5 CONNECT $TARGET_HOST:$TARGET_PORT ---"
n=$(send_and_drain ${WORKDIR}/p2-connect.bin ${WORKDIR}/r2.bin 10 8)
echo "received ${n} bytes: $(xxd -p ${WORKDIR}/r2.bin | head -1)"
# SOCKS5 CONNECT reply: 05 00 00 01 ... (success)
if ! [[ "$(xxd -p ${WORKDIR}/r2.bin | head -c 8)" =~ ^050000 ]]; then
  echo "ERROR: SOCKS5 CONNECT reply doesn't start with 05 00 00 (REP=success)" >&2
  exit 1
fi
echo "CONNECT succeeded"

echo ""
echo "--- Phase 3: HTTP GET /ip ---"
# Poll until the success marker arrives (the response can span multiple polls),
# not a fixed byte count which could exit before "origin" is present.
n=$(send_and_drain ${WORKDIR}/p3-http.bin ${WORKDIR}/r3.bin 1 30 '"origin"')
echo "received ${n} bytes of HTTP response"

echo ""
echo "--- HTTP response body ---"
cat ${WORKDIR}/r3.bin
echo ""
echo "--- success check ---"
if grep -q '"origin"' ${WORKDIR}/r3.bin; then
  origin=$(grep -o '"origin"[^}]*' ${WORKDIR}/r3.bin)
  echo "✅ End-to-end SUCCESS: ${origin}"
  echo "The request traversed: curl → CDN → Caddy → meek-server → httpbin.org"
  echo "and httpbin reported the address above, which should be the origin host's public IP."
else
  echo "❌ HTTP response didn't contain origin field — partial chain failure"
  exit 1
fi

if [ -n "$HEALTHZ_URL" ]; then
  echo ""
  echo "--- meek-server healthz ---"
  curl -sS "$HEALTHZ_URL"
  echo ""
fi
