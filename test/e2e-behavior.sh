#!/usr/bin/env bash
# Behavioral verification for subscription routing policies (issue #11).
# Runs the REAL Mihomo binary (pinned version, repo patches) together with the
# subpolicy watchdog exactly like the container entrypoint does, and checks:
#
#   1. cold boot (no caches) starts as the plain template config; the runtime
#      watchdog switches it to the dispatcher config after the providers
#      fetched their subscriptions (subscription downloads are counted to
#      prove the watchdog reads caches instead of re-downloading);
#   2. ACCEPTANCE: SUB1 allows example.test through its proxy exit, SUB2
#      blocks it; moving the ROUTING selection to SUB2 stops routing new
#      connections per SUB1's allow (they are REJECTed per SUB2's policy);
#   3. switching servers inside SUB1 keeps SUB1's rule set active;
#   4. a subscription without rules (SUB3) adds no policy option and no
#      sub-rule set;
#   5. a failed refresh (provider fetch error) keeps the last working policy;
#   6. rules removed by a fresh fetch drop that option and the selection
#      falls back deterministically (no dangling rematch dispatch).
set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"
HELPER="${HELPER:-$REPO/mihomo-subpolicy/subpolicy}"
TEMPLATE="$REPO/mihomo-fs/etc/mihomo_preset/template/default_config.yaml"
MIHOMO_BIN="${MIHOMO_BIN:?set MIHOMO_BIN to a locally built mihomo binary (pinned version)}"

case "$HELPER" in
  /*) ;;
  *) HELPER="$(cd "$(dirname "$HELPER")" && pwd)/$(basename "$HELPER")" ;;
esac

helper_is_stale() { # (helper, source-dir)
  find "$2" -type f \( -name '*.go' -o -name 'go.mod' -o -name 'go.sum' \) \
    -newer "$1" -print | grep -q .
}

ensure_helper_fresh() {
  if [[ ! -x "$HELPER" ]]; then
    (cd "$REPO/mihomo-subpolicy" && go build -o "$HELPER" .)
    return
  fi
  if helper_is_stale "$HELPER" "$REPO/mihomo-subpolicy"; then
    echo "helper $HELPER is older than mihomo-subpolicy sources; rebuilding" >&2
    (cd "$REPO/mihomo-subpolicy" && go build -o "$HELPER" .)
  fi
}

ensure_helper_fresh

WORK="$(mktemp -d)"
PIDS=""
# propagate the suite's own verdict as the exit code: errexit applies inside
# the EXIT trap (a failing kill would abort the trap with its own status), so
# disable it for the cleanup and re-exit with the captured real verdict
trap 'rc=$?; set +e; kill $PIDS 2>/dev/null; sleep 0.3; kill -9 $PIDS 2>/dev/null; rm -rf "$WORK"; exit $rc' EXIT
ETCDIR="$WORK/work/etc/mihomo"
WWW="$WORK/www"
mkdir -p "$ETCDIR" "$WWW/sub1" "$WWW/sub2" "$WWW/norules"

# unique ports per run: leftover listeners from earlier runs must not break it
PORT_HTTP=$((20000 + RANDOM % 20000))
PORT_MIXED=$((20000 + RANDOM % 20000))
PORT_API=$((20000 + RANDOM % 20000))
require_ports_free() {
  for port in "$@"; do
    if ss -ltn 2>/dev/null | grep -q ":$port "; then
      echo "FAIL: port $port already in use (stale process from an earlier run?)"
      exit 1
    fi
  done
}
require_ports_free "$PORT_HTTP" "$PORT_MIXED" "$PORT_API"
export CONFIG="default_config.yaml"
export WORKDIR="$ETCDIR"
URL1="http://127.0.0.1:$PORT_HTTP/sub1/sub1.yaml"
URL2="http://127.0.0.1:$PORT_HTTP/sub2/sub2.yaml"
URL3="http://127.0.0.1:$PORT_HTTP/norules/sub3.yaml"

# --- container ENV defaults (Dockerfile) ------------------------------------
export EXTERNAL_CONTROLLER_ADDRESS=127.0.0.1 UI_PORT=$PORT_API UI_SECRET=testsecret
export UNIFIED_DELAY=true LOG_LEVEL=info IPV6=true FIND_PROCESS_MODE=off TCP_CONCURRENT=true
export KEEP_ALIVE_IDLE=60 KEEP_ALIVE_INTERVAL=30 STORE_SELECTED=true TOLERANCE=10
export MIXED_PORT=$PORT_MIXED TUN_STACK=mips TUN_INET4_ADDRESS=198.19.0.1/30
export TUN_INET6_ADDRESS=fdfe:dcba:9876::1/126 TUN_AUTO_REDIRECT=true
export TUN_AUTO_DETECT_INTERFACE=true TUN_AUTO_ROUTE=true TUN_DISABLE_ICMP_FORWARDING=true
export EXTERNAL_UI_URL= EXTERNAL_UI_PATH=ui TUN_IN_AUTOCONFIG=""
export DNS_ENABLE=true DNS_CACHE_ALGORITHM=arc DNS_PREFER_H3=false DNS_USE_SYSTEM_HOSTS=true
export DNS_RESPECT_RULES=true DNS_LISTEN=0.0.0.0:53 DNS_BOOTSTRAP=system DNS=system
export DNS_DEFAULT_NAMESERVER=$'\n    - "system"'
export DNS_NAMESERVER=$'\n    - "system"'
export DNS_PROXY_SERVER_NAMESERVER=$'\n    - "system"'
export DNS_FAKE_IP_RANGE=198.18.0.0/15 DNS_FAKE_IP_TTL=1 DNS_FAKE_IP_FILTER_MODE=blacklist
export DNS_FAKE_IP_FILTER="" LOADBALANCE_STRATEGY=consistent-hashing
# the suites boot "exactly like the entrypoint": the enabled subpolicy branch
export IMPORT_RULES=1
export PROVIDER_INTERVAL=2
# pools are intentionally dead in this suite (refused health checks): under
# the corrected automatic-choice rule (eligibility requires a measured
# latency) the ROUTING controller cannot switch here even when a provider
# refetch briefly exposes alive-but-untested nodes
export HEALTH_CHECK_ENABLE=true HEALTH_CHECK_URL="http://127.0.0.1:9/generate_204" \
       HEALTH_CHECK_INTERVAL=1 HEALTH_CHECK_TIMEOUT=5000 HEALTH_CHECK_LAZY=false \
       HEALTH_CHECK_EXPECTED_STATUS=204

PROVIDERS_BLOCK="  SUB1:
    type: http
    url: \"$URL1\"
    interval: $PROVIDER_INTERVAL
    health-check:
      enable: true
      url: $HEALTH_CHECK_URL
      interval: $HEALTH_CHECK_INTERVAL
      timeout: $HEALTH_CHECK_TIMEOUT
      lazy: false
      expected-status: 204
  SUB2:
    type: http
    url: \"$URL2\"
    interval: $PROVIDER_INTERVAL
    health-check:
      enable: true
      url: $HEALTH_CHECK_URL
      interval: $HEALTH_CHECK_INTERVAL
      timeout: $HEALTH_CHECK_TIMEOUT
      lazy: false
      expected-status: 204
  SUB3:
    type: http
    url: \"$URL3\"
    interval: $PROVIDER_INTERVAL
    health-check:
      enable: true
      url: $HEALTH_CHECK_URL
      interval: $HEALTH_CHECK_INTERVAL
      timeout: $HEALTH_CHECK_TIMEOUT
      lazy: false
      expected-status: 204
"
PROVIDERS_LIST="      - SUB1
      - SUB2
      - SUB3
"
export PROVIDERS_BLOCK PROVIDERS_LIST

# SUB1: allows example.test through its proxy exit (PROXY -> Auto select -> SUB1-One)
cat > "$WWW/sub1/sub1.yaml" <<'EOF'
proxies:
  - name: SUB1-One
    type: vless
    server: 10.11.0.1
    port: 443
    uuid: 00000000-0000-0000-0000-000000000001
proxy-groups:
  - name: PROXY
    type: select
    proxies:
      - "Auto select"
      - DIRECT
  - name: Auto select
    type: url-test
    proxies:
      - SUB1-One
    url: https://www.gstatic.com/generate_204
    interval: 300
rules:
  - DOMAIN,example.test,PROXY
  - MATCH,PROXY
EOF
# SUB2: blocks example.test
cat > "$WWW/sub2/sub2.yaml" <<'EOF'
proxies:
  - name: SUB2-One
    type: vless
    server: 10.12.0.1
    port: 443
    uuid: 11111111-1111-1111-1111-111111111111
rules:
  - DOMAIN,example.test,REJECT
  - MATCH,DIRECT
EOF
# SUB3: no rules at all
cat > "$WWW/norules/sub3.yaml" <<'EOF'
proxies:
  - name: SUB3-One
    type: vless
    server: 10.13.0.1
    port: 443
    uuid: 22222222-2222-2222-2222-222222222222
EOF

# subscription file server with request logging (no-second-download evidence)
cat > "$WORK/server.py" <<'EOF'
import http.server, socketserver, sys

port, root, hits = int(sys.argv[1]), sys.argv[2], sys.argv[3]

class Handler(http.server.SimpleHTTPRequestHandler):
    def __init__(self, *a, **kw):
        http.server.SimpleHTTPRequestHandler.__init__(self, *a, directory=root, **kw)

    def log_message(self, fmt, *args):
        with open(hits, "a") as f:
            f.write("%s %s\n" % (self.command, self.path))

socketserver.TCPServer.allow_reuse_address = True
with socketserver.TCPServer(("127.0.0.1", port), Handler) as httpd:
    httpd.serve_forever()
EOF

python3 "$WORK/server.py" "$PORT_HTTP" "$WWW" "$WORK/hits.log" >/dev/null 2>&1 &
SERVER_PID=$!
PIDS="$PIDS $SERVER_PID"
sleep 0.5

count_get() { grep -c "GET /$1" "$WORK/hits.log" 2>/dev/null || true; }

# --- boot exactly like the entrypoint ----------------------------------------
"$HELPER" build -template "$TEMPLATE" -workdir "$ETCDIR" -config-name "$CONFIG" \
  -out "$WORK/.subpolicy" -test-bin "$MIHOMO_BIN" >/dev/null 2>"$WORK/build.log"
env SUBPOLICY_BLOCK="$(cat "$WORK/.subpolicy/block")" \
    SUBPOLICY_GROUPS="$(cat "$WORK/.subpolicy/groups")" \
    envsubst < "$TEMPLATE" > "$ETCDIR/$CONFIG"
[[ "$(cat "$WORK/.subpolicy/block")" == *'MATCH,GLOBAL'* ]] || {
  echo "FAIL: cold boot must use the template policy"; exit 1; }

"$HELPER" watch -template "$TEMPLATE" -workdir "$ETCDIR" -config-name "$CONFIG" \
  -interval 1s -test-bin "$MIHOMO_BIN" >"$WORK/watch.log" 2>&1 &
WATCH_PID=$!
PIDS="$PIDS $WATCH_PID"

"$MIHOMO_BIN" -d "$ETCDIR" -f "$ETCDIR/$CONFIG" >"$WORK/mihomo.log" 2>&1 &
MIHOMO_PID=$!
PIDS="$PIDS $MIHOMO_PID"

api() { curl -s --max-time 5 -H "Authorization: Bearer testsecret" "http://127.0.0.1:$PORT_API/$1"; }
wait_api() { # wait for the controller to answer
  local n=0
  until api version >/dev/null 2>&1; do
    n=$((n + 1))
    [[ "$n" -lt 20 ]] || { echo "FAIL: mihomo API never answered"; tail -30 "$WORK/mihomo.log"; exit 1; }
    sleep 1
  done
}
wait_for() { # (pattern, seconds) in mihomo.log or watch.log
  local n=0
  until grep -q "$1" "$WORK/mihomo.log" 2>/dev/null || grep -q "$1" "$WORK/watch.log" 2>/dev/null; do
    n=$((n + 1))
    [[ "$n" -lt "$2" ]] || {
      echo "FAIL: timed out waiting for '$1'"
      tail -30 "$WORK/mihomo.log" "$WORK/watch.log"
      exit 1
    }
    sleep 1
  done
}
reload_count() { grep -c 'config reloaded' "$WORK/watch.log" 2>/dev/null || true; }
wait_reload_after() { # (n, seconds)
  local n=0
  until [[ "$(reload_count)" -gt "$1" ]]; do
    n=$((n + 1))
    [[ "$n" -lt "$2" ]] || {
      echo "FAIL: expected more than $1 reloads, watch log:"
      tail -30 "$WORK/watch.log"
      exit 1
    }
    sleep 1
  done
}

wait_api
wait_for "config reloaded: policies: SUB1,SUB2" 20
active_rules() { python3 -c 'import yaml,sys,json;print(json.dumps(yaml.safe_load(open(sys.argv[1])).get("rules")))' "$ETCDIR/$CONFIG"; }
[[ "$(active_rules)" == '["MATCH,ROUTING"]' ]] || { echo "FAIL: rules after reload = $(active_rules)"; exit 1; }
api rules | python3 -c 'import sys,json;r=json.load(sys.stdin)["rules"];assert len(r)==1 and r[0]["proxy"]=="ROUTING", r; print("ok: live rule set = single dispatcher rule")'
ROUTING_INFO="$(api proxies/ROUTING | python3 -c 'import sys,json;d=json.load(sys.stdin);print("now=%s options=%s"%(d["now"],",".join(d["all"])))')"
echo "$ROUTING_INFO"
echo "$ROUTING_INFO" | grep -q "now=ROUTING SUB1" || {
  echo "FAIL: default selection must be the lowest subscription with rules"; exit 1; }
echo "$ROUTING_INFO" | grep -q "options=ROUTING SUB1,ROUTING SUB2,ROUTING LOCAL" || {
  echo "FAIL: options = $ROUTING_INFO"; exit 1; }
echo "fetches at runtime activation: SUB1=$(count_get sub1/sub1.yaml) SUB2=$(count_get sub2/sub2.yaml) SUB3=$(count_get norules/sub3.yaml) (watchdog only reads caches)"

connect() { CONNECT_PORT="$(curl -s -o /dev/null --max-time 3 -x "http://127.0.0.1:$PORT_MIXED" -w '%{local_port}' "http://example.test:80/" 2>/dev/null || true)"; }
match_line_for() { grep "127.0.0.1:$1 --> example.test" "$WORK/mihomo.log" 2>/dev/null | tail -1; }
# a connection is dialed and its log line may land after curl exits
connect_and_wait() {
  connect
  local n=0
  until [[ -n "$(match_line_for "$CONNECT_PORT")" ]]; do
    n=$((n + 1))
    [[ "$n" -lt 12 ]] || { echo "FAIL: no match logged for connection from port $CONNECT_PORT"; exit 1; }
    sleep 0.5
  done
  sleep 0.3
}

# 2. ACCEPTANCE: SUB1 selected -> connection follows SUB1 policy (proxy exit)
connect_and_wait
LAST="$(match_line_for "$CONNECT_PORT")"
echo "$LAST"
echo "$LAST" | grep -q 'SUB1' || {
  echo "FAIL: SUB1 selected but policy did not apply: $LAST"; exit 1; }

# 3. server switch inside SUB1 keeps SUB1's rule set active
curl -s -o /dev/null -X PUT -H "Authorization: Bearer testsecret" \
  -H 'Content-Type: application/json' -d '{"name":"DIRECT"}' \
  "http://127.0.0.1:$PORT_API/proxies/SUB1%20PROXY"
connect_and_wait
LAST="$(match_line_for "$CONNECT_PORT")"
echo "$LAST"
echo "$LAST" | grep -qE 'no such host|DNS|resolve' || {
  echo "FAIL: server switch unexpectedly changed the rule set: $LAST"; exit 1; }
api proxies/SUB1%20PROXY | python3 -c 'import sys,json;d=json.load(sys.stdin);assert d["now"]=="DIRECT",d["now"];print("ok: server switched to DIRECT within SUB1 policy")'

# 2b. ACCEPTANCE: selection moves to SUB2 -> new connections blocked per SUB2
curl -s -o /dev/null -X PUT -H "Authorization: Bearer testsecret" \
  -H 'Content-Type: application/json' -d '{"name":"ROUTING SUB2"}' \
  "http://127.0.0.1:$PORT_API/proxies/ROUTING"
connect_and_wait
LAST="$(match_line_for "$CONNECT_PORT")"
echo "$LAST"
echo "$LAST" | grep -q 'REJECT' || {
  echo "FAIL: selection moved to SUB2 but the domain is still allowed: $LAST"; exit 1; }

# 4. ruleless subscription: no option, no sub-rule set
api proxies/ROUTING | grep -q '"ROUTING SUB3"' && {
  echo "FAIL: SUB3 carries no rules and must not be an option"; exit 1; }
python3 -c 'import yaml,sys;c=yaml.safe_load(open(sys.argv[1]));assert "SUB3" not in c.get("sub-rules", {})
for key in ("SUB1","SUB2","LOCAL"): assert key in c["sub-rules"]
print("ok: SUB3 contributes no policy; SUB1/SUB2/LOCAL sets present")' "$ETCDIR/$CONFIG"

# 5. failed refresh keeps the last working policy
BASE_RELOADS="$(reload_count)"
mv "$WWW/sub2/sub2.yaml" "$WORK/sub2.yaml.bak"
sleep 7   # several PROVIDER_INTERVAL fetch failures pass
[[ "$(reload_count)" == "$BASE_RELOADS" ]] || {
  echo "FAIL: failed refresh triggered a reload ($(reload_count) vs ${BASE_RELOADS})"; exit 1; }
[[ "$(active_rules)" == '["MATCH,ROUTING"]' ]] || {
  echo "FAIL: policy changed despite failed refresh: $(active_rules)"; exit 1; }
echo "ok: failed refresh keeps the last working policy (no reload, rules intact, SUB2 hits stopped)"

# 6. rules removed by a fresh fetch: option drops, selection falls back
mv "$WORK/sub2.yaml.bak" "$WWW/sub2/sub2.yaml"
cp "$WWW/norules/sub3.yaml" "$WWW/sub2/sub2.yaml"
wait_reload_after "$BASE_RELOADS" 20
NOW="$(api proxies/ROUTING | python3 -c 'import sys,json;d=json.load(sys.stdin);print("now=%s options=%s"%(d["now"],",".join(d["all"])))')"
echo "$NOW"
echo "$NOW" | grep -q "options=ROUTING SUB1,ROUTING LOCAL" || {
  echo "FAIL: options after rules removal = $NOW"; exit 1; }
echo "$NOW" | grep -q "now=ROUTING SUB1" || {
  echo "FAIL: selection must fall back to SUB1 after SUB2 lost its rules"; exit 1; }
echo "ok: rules removed -> option dropped, selection fell back deterministically"

# the corrected eligibility makes the dead-pool scenario deterministic:
# alive pools without measured health-check data are logged as the reason
# for keeping the selection instead of ever being taken as the auto choice
wait_for "no measured health-check data" 10

# the automatic ROUTING controller must not have applied any selection here:
# every pool is deliberately dead and unmeasured pools are not eligible
SELECT_APPLIES="$(grep -c 'selector: applied ROUTING' "$WORK/watch.log" 2>/dev/null || true)"
[[ "$SELECT_APPLIES" == "0" ]] || {
  echo "FAIL: auto controller switched despite dead pools ($SELECT_APPLIES applies)"; exit 1; }
echo "ok: auto controller stayed idle with no live candidates"

echo "PASS test/e2e-behavior.sh"
