#!/usr/bin/env bash
# Behavioral verification for AUTOMATIC ROUTING selection (issue #11, user
# clarification: the controller switches ROUTING to the most suitable
# subscription using the standard availability checks; manual panel changes
# stay sticky while their pool is alive).
#
#   setup: SUB1 = slower pool (250ms health URL), SUB2 = fast pool (immediate
#          health URL), both alive via `direct` proxies; ROUTING defaults to
#          SUB1 (lowest index), so automatic switches are observable.
#
#   1. AUTO direction 1: controller applies ROUTING SUB2 (fastest) and the
#      SUB2 policy becomes active for new connections (example.test REJECTed);
#   2. AUTO direction 2: the fast pool loses its nodes (health server down)
#      -> automatic switch to the remaining live SUB1 with its policy
#      (example.test allowed through the subscription chain again);
#   3. AUTO returns to SUB2 once the fast pool recovers;
#   4. STICKY MANUAL: a manual ROUTING change to SUB1 (slower, alive) is
#      honored: no automatic switch back over it for multiple cycles;
#   5. TAKEOVER: only after the manual pool dies (health server down) does
#      the controller resume automatic selection (back to SUB2);
#   6. ruleless subscriptions never become options; the watcher still only
#      reads provider caches (downloads counted).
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

rand_port() { echo $((20000 + RANDOM % 20000)); }
PORT_HTTP=$(rand_port)
PORT_FAST=$(rand_port)
PORT_SLOW=$(rand_port)
PORT_MIXED=$(rand_port)
PORT_API=$(rand_port)

# refuse to run with leftover listeners from earlier runs (zombie hygiene)
require_ports_free() {
  for port in "$@"; do
    if ss -ltn 2>/dev/null | grep -q ":$port "; then
      echo "FAIL: port $port already in use (stale process from an earlier run?)"
      exit 1
    fi
  done
}
require_ports_free "$PORT_HTTP" "$PORT_FAST" "$PORT_SLOW" "$PORT_MIXED" "$PORT_API"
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
export PROVIDER_INTERVAL=10
# continuous availability data for the pools (per-provider URLs decide latency)
export HEALTH_CHECK_ENABLE=true HEALTH_CHECK_INTERVAL=1 HEALTH_CHECK_TIMEOUT=5000 \
       HEALTH_CHECK_LAZY=false HEALTH_CHECK_EXPECTED_STATUS=204
export HEALTH_CHECK_URL_SUB1="http://127.0.0.1:$PORT_SLOW/generate_204"
export HEALTH_CHECK_URL_SUB2="http://127.0.0.1:$PORT_FAST/generate_204"
export HEALTH_CHECK_URL="http://127.0.0.1:9/generate_204" # SUB3: dead

PROVIDERS_BLOCK="  SUB1:
    type: http
    url: \"$URL1\"
    interval: $PROVIDER_INTERVAL
    health-check:
      enable: true
      url: $HEALTH_CHECK_URL_SUB1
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
      url: $HEALTH_CHECK_URL_SUB2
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

# SUB1: slower pool, allows example.test through its chain
cat > "$WWW/sub1/sub1.yaml" <<'EOF'
proxies:
  - name: SUB1-One
    type: direct
  - name: SUB1-Two
    type: direct
proxy-groups:
  - name: PROXY
    type: select
    proxies: [DIRECT]
rules:
  - DOMAIN,example.test,PROXY
  - MATCH,PROXY
EOF
# SUB2: fast pool, blocks example.test
cat > "$WWW/sub2/sub2.yaml" <<'EOF'
proxies:
  - name: SUB2-One
    type: direct
rules:
  - DOMAIN,example.test,REJECT
  - MATCH,DIRECT
EOF
# SUB3: no rules at all
cat > "$WWW/norules/sub3.yaml" <<'EOF'
proxies:
  - name: SUB3-One
    type: direct
EOF

# subscription file server (with request logging)
cat > "$WORK/httpd.py" <<'EOF'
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

# availability-check endpoints: fast = immediate 204, slow = 250ms then 204
cat > "$WORK/healthd.py" <<'EOF'
import http.server, socketserver, sys, time

port, delay = int(sys.argv[1]), float(sys.argv[2])

class Handler(http.server.BaseHTTPRequestHandler):
    def _reply(self):
        if delay:
            time.sleep(delay)
        self.send_response(204)
        self.end_headers()

    def do_HEAD(self):
        self._reply()

    def do_GET(self):
        self._reply()

    def log_message(self, *a):
        pass

socketserver.TCPServer.allow_reuse_address = True
socketserver.ThreadingTCPServer.allow_reuse_address = True
with socketserver.ThreadingTCPServer(("127.0.0.1", port), Handler) as httpd:
    httpd.serve_forever()
EOF

start_py() { # (varname, script, args...) — starts in background, records PID
  local __var=$1
  shift
  python3 "$@" >/dev/null 2>&1 &
  PIDS="$PIDS $!"
  printf -v "$__var" '%s' "$!"
}
start_py HTTPD_PID "$WORK/httpd.py" "$PORT_HTTP" "$WWW" "$WORK/hits.log"
start_py FAST_PID "$WORK/healthd.py" "$PORT_FAST" 0
start_py SLOW_PID "$WORK/healthd.py" "$PORT_SLOW" 0.25

wait_probe() { # (url, seconds) — wait until the endpoint answers
  local n=0
  until curl -s --max-time 2 -o /dev/null "$1"; do
    n=$((n + 1))
    [[ "$n" -lt "$((2 * $2))" ]] || { echo "FAIL: $1 never answered"; exit 1; }
    sleep 0.5
  done
}
wait_probe "http://127.0.0.1:$PORT_HTTP/sub1/sub1.yaml" 5
FAST_STATUS="$(curl -s --max-time 2 -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT_FAST/probe")"
SLOW_STATUS="$(curl -s --max-time 4 -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT_SLOW/probe")"
[[ "$FAST_STATUS" == "204" && "$SLOW_STATUS" == "204" ]] || {
  echo "FAIL: availability endpoints answered $FAST_STATUS/$SLOW_STATUS (wanted 204/204)"; exit 1; }

count_get() { grep -c "GET /$1" "$WORK/hits.log" 2>/dev/null || true; }

# --- boot exactly like the entrypoint ----------------------------------------
"$HELPER" build -template "$TEMPLATE" -workdir "$ETCDIR" -config-name "$CONFIG" \
  -out "$WORK/.subpolicy" -test-bin "$MIHOMO_BIN" >/dev/null 2>"$WORK/build.log"
env SUBPOLICY_BLOCK="$(cat "$WORK/.subpolicy/block")" \
    SUBPOLICY_GROUPS="$(cat "$WORK/.subpolicy/groups")" \
    envsubst < "$TEMPLATE" > "$ETCDIR/$CONFIG"
"$HELPER" watch -template "$TEMPLATE" -workdir "$ETCDIR" -config-name "$CONFIG" \
  -interval 1s -test-bin "$MIHOMO_BIN" >"$WORK/watch.log" 2>&1 &
WATCH_PID=$!
PIDS="$PIDS $WATCH_PID"
"$MIHOMO_BIN" -d "$ETCDIR" -f "$ETCDIR/$CONFIG" >"$WORK/mihomo.log" 2>&1 &
MIHOMO_PID=$!
PIDS="$PIDS $MIHOMO_PID"

api() { curl -s --max-time 5 -H "Authorization: Bearer testsecret" "http://127.0.0.1:$PORT_API/$1"; }
wait_api() {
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
wait_until() { # (shell-test-string, seconds, label) — string evaluated with $NOW set
  local n=0
  until eval "$1"; do
    n=$((n + 1))
    [[ "$n" -lt "$2" ]] || { echo "FAIL: $3 (last: $(eval "$1" >/dev/null 2>&1; echo "$NOW"))"; exit 1; }
    sleep 0.5
  done
}
routing_now() { # echo 0 on failure so eval-based waits keep polling
  api "proxies/ROUTING" 2>/dev/null | python3 -c 'import sys,json
try: print(json.load(sys.stdin)["now"])
except Exception: print("(unavailable)")'
}
selection_mode() { python3 -c 'import json,sys
try:
    d = json.load(open(sys.argv[1]))
    print(d.get("mode",""), d.get("applied",""))
except Exception:
    print("(missing)")' "$ETCDIR/.subpolicy/selection" 2>/dev/null || echo "(missing)"; }

wait_api
wait_for "config reloaded: policies: SUB1,SUB2" 20

connect() { CONNECT_PORT="$(curl -s -o /dev/null --max-time 3 -x "http://127.0.0.1:$PORT_MIXED" -w '%{local_port}' "http://example.test:80/" 2>/dev/null || true)"; }
match_line() { grep "127.0.0.1:$1 --> example.test" "$WORK/mihomo.log" 2>/dev/null | tail -1; }
connect_and_wait() {
  connect
  local n=0
  until [[ -n "$(match_line "$CONNECT_PORT")" ]]; do
    n=$((n + 1)); [[ "$n" -lt 12 ]] || { echo "FAIL: no match logged for $CONNECT_PORT"; exit 1; }
    sleep 0.5
  done
  sleep 0.3
}

echo "boot default: $(routing_now) (selection file: $(selection_mode))"

# 1. AUTO direction 1: controller moves ROUTING to the fastest living pool
wait_until 'NOW=$(routing_now); [[ "$NOW" == "ROUTING SUB2" ]]' 30 \
  "automatic switch to the fast pool SUB2"
wait_for "selector: applied ROUTING SUB2 (auto: best latency" 5
[[ "$(selection_mode)" == "auto ROUTING SUB2" ]] || {
  echo "FAIL: selection file = $(selection_mode)"; exit 1; }
echo "ok: automatic selection applied the fastest pool (SUB2)"
echo "fetches at activation: SUB1=$(count_get sub1/sub1.yaml) SUB2=$(count_get sub2/sub2.yaml) (watcher reads caches only)"

# its policy is active for new connections (SUB2 blocks example.test)
connect_and_wait
LAST="$(match_line "$CONNECT_PORT")"; echo "$LAST"
echo "$LAST" | grep -q 'REJECT' || { echo "FAIL: SUB2 policy not active after auto switch: $LAST"; exit 1; }

# 2. AUTO direction 2: fast pool loses its nodes -> fall back to SUB1
kill "$FAST_PID" 2>/dev/null || true
wait_until 'NOW=$(routing_now); [[ "$NOW" == "ROUTING SUB1" ]]' 30 \
  "automatic fallback to the remaining live pool SUB1"
wait_for "selector: applied ROUTING SUB1 (auto:" 5
connect_and_wait
LAST="$(match_line "$CONNECT_PORT")"; echo "$LAST"
echo "$LAST" | grep -q 'SUB1' && ! echo "$LAST" | grep -q 'REJECT' || {
  echo "FAIL: SUB1 policy not active after fallback: $LAST"; exit 1; }
echo "ok: automatic fallback carried the SUB1 policy with it"

# 3. fast pool recovers -> controller returns to the best pool
start_py FAST_PID "$WORK/healthd.py" "$PORT_FAST" 0
wait_until 'NOW=$(routing_now); [[ "$NOW" == "ROUTING SUB2" ]]' 30 \
  "automatic return to the recovered fast pool"
echo "ok: automatic selection returned to SUB2 after recovery"

# 4. STICKY manual: user selects SUB1 (slower but alive) via the API
curl -s -o /dev/null -X PUT -H "Authorization: Bearer testsecret" \
  -H 'Content-Type: application/json' -d '{"name":"ROUTING SUB1"}' \
  "http://127.0.0.1:$PORT_API/proxies/ROUTING"
wait_until 'NOW=$(routing_now); [[ "$NOW" == "ROUTING SUB1" ]]' 10 "manual selection visible"
wait_for "selector: adopted external selection ROUTING SUB1 as manual" 10
[[ "$(selection_mode)" == "manual ROUTING SUB1" ]] || {
  echo "FAIL: manual adoption not recorded ($(selection_mode))"; exit 1; }
# hold for several watcher cycles: the controller must not switch back
APPLIES_BEFORE="$(grep -c 'selector: applied' "$WORK/watch.log")"
for i in $(seq 1 8); do
  sleep 1
  NOW="$(routing_now)"
  [[ "$NOW" == "ROUTING SUB1" ]] || { echo "FAIL: manual choice overwritten after $i cycles: $NOW"; exit 1; }
done
APPLIES_AFTER="$(grep -c 'selector: applied' "$WORK/watch.log")"
[[ "$APPLIES_AFTER" == "$APPLIES_BEFORE" ]] || {
  echo "FAIL: controller applied something over the manual choice ($APPLIES_BEFORE -> $APPLIES_AFTER)"; exit 1; }
echo "ok: sticky manual choice honored across 8 cycles despite a faster pool"

# 5. TAKEOVER only after pool death: slow server down -> automatic resumes
kill "$SLOW_PID" 2>/dev/null || true
wait_until 'NOW=$(routing_now); [[ "$NOW" == "ROUTING SUB2" ]]' 30 \
  "automatic takeover after the manual pool died"
wait_for "manual pool SUB1 has no live nodes; automatic selection takes over" 5
[[ "$(selection_mode)" == "auto ROUTING SUB2" ]] || {
  echo "FAIL: takeover state = $(selection_mode)"; exit 1; }
connect_and_wait
LAST="$(match_line "$CONNECT_PORT")"; echo "$LAST"
echo "$LAST" | grep -q 'REJECT' || { echo "FAIL: SUB2 policy not active after takeover: $LAST"; exit 1; }
echo "ok: takeover happened only after the manual pool lost its nodes"

# 6. ruleless subscription never becomes an option; no dangling participation
grep -q '"ROUTING SUB3"' <(api proxies/ROUTING) && {
  echo "FAIL: SUB3 has no rules and must not be an option"; exit 1; }

echo "PASS test/e2e-auto-selection.sh"
