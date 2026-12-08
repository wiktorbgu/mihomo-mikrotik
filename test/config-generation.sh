#!/usr/bin/env bash
# Local config-generation verification for subscription routing policies
# (issue #11). Runs the real template + helper pipeline and asserts:
#   1. no subscription rules  -> generated config is byte-equivalent to the
#      master template expansion (Shape A parity, the issue invariant);
#   2. two subscriptions with different policies -> dispatcher config with
#      every imported target resolvable and exact server subsets (python);
#   3. rule-provider namespacing/reuse, per-server filtered groups,
#      3x-ui-shaped multi-group partitioning, deterministic regen;
#   4. mihomo -t accepts the generated configs (when a mihomo binary exists);
#   5. the IMPORT_RULES gate checks run the REAL entrypoint chain code: the
#      gate-off/masked-helper defaults, the loud skip when the user's own
#      config file governs, and a single warning per boot for each reason;
#   6. enabled-gate boot guard (Docker): helper exit 0 with a missing/emptied
#      block file must fall through to the same loud default-block path, the
#      unreachable-fallback (M1) boot still exits 1, final-validation failure
#      restores the previous config and leaves last-good untouched, and a
#      healthy boot persists a deferred retention plan without committing it;
#   7. the final mihomo -t has a bounded timeout and returns the timeout cause.
set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"
HELPER="${HELPER:-$REPO/mihomo-subpolicy/subpolicy}"
TEMPLATE="$REPO/mihomo-fs/etc/mihomo_preset/template/default_config.yaml"
MIHOMO_BIN="${MIHOMO_BIN:-}"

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
trap 'rm -rf "$WORK"' EXIT

# F6 guard logic: a source newer than the helper means staleness.
GUARD_DIR="$WORK/guard-check"
mkdir -p "$GUARD_DIR/src"
touch -t 202001010000 "$GUARD_DIR/helper"
touch -t 202001010001 "$GUARD_DIR/src/x.go"
helper_is_stale "$GUARD_DIR/helper" "$GUARD_DIR/src" \
  || { echo "FAIL: staleness guard missed a newer source"; exit 1; }
touch -t 202001010002 "$GUARD_DIR/helper"
if helper_is_stale "$GUARD_DIR/helper" "$GUARD_DIR/src"; then
  echo "FAIL: staleness guard rejected a fresh helper"; exit 1
fi
echo "ok: helper staleness guard compares source mtimes"

export CONFIG="default_config.yaml"
export WORKDIR="$WORK/work/etc/mihomo"
mkdir -p "$WORKDIR"

URL1="https://panel.example.com/mihomo/subid1"
URL2="https://provider.example.com/subscription2"
URLN="https://plain.example.com/subscription-norules"

apply_config_env() { # template ENV defaults from the Dockerfile
  export EXTERNAL_CONTROLLER_ADDRESS=0.0.0.0 UI_PORT=19090 EXTERNAL_UI_URL=""
  export UI_SECRET="" UNIFIED_DELAY=true LOG_LEVEL=info IPV6=true
  export FIND_PROCESS_MODE=off TCP_CONCURRENT=true KEEP_ALIVE_IDLE=60
  export KEEP_ALIVE_INTERVAL=30 STORE_SELECTED=true
  export HEALTH_CHECK_ENABLE=false HEALTH_CHECK_URL="https://www.gstatic.com/generate_204" \
         HEALTH_CHECK_INTERVAL=60 HEALTH_CHECK_TIMEOUT=5000 HEALTH_CHECK_LAZY=true \
         HEALTH_CHECK_EXPECTED_STATUS=204
  export TOLERANCE=10 MIXED_PORT=1080 TUN_STACK=mips TUN_INET4_ADDRESS=198.19.0.1/30
  export TUN_INET6_ADDRESS=fdfe:dcba:9876::1/126 TUN_AUTO_REDIRECT=true
  export TUN_AUTO_DETECT_INTERFACE=true TUN_AUTO_ROUTE=true TUN_DISABLE_ICMP_FORWARDING=true
  export EXTERNAL_UI_PATH=ui TUN_IN_AUTOCONFIG=""
  export DNS_ENABLE=true DNS_CACHE_ALGORITHM=arc DNS_PREFER_H3=false DNS_USE_SYSTEM_HOSTS=true
  export DNS_RESPECT_RULES=true DNS_LISTEN=0.0.0.0:53 DNS_BOOTSTRAP=system DNS=system
  # list variables arrive pre-expanded by the entrypoint's format_yaml_list
  export DNS_DEFAULT_NAMESERVER=$'\n    - "system"'
  export DNS_NAMESERVER=$'\n    - "system"'
  export DNS_PROXY_SERVER_NAMESERVER=$'\n    - "system"'
  export DNS_FAKE_IP_RANGE=198.18.0.0/15 DNS_FAKE_IP_TTL=1 DNS_FAKE_IP_FILTER_MODE=blacklist
  export DNS_FAKE_IP_FILTER="" LOADBALANCE_STRATEGY=consistent-hashing
}
apply_config_env
PROVIDERS_BLOCK="" PROVIDERS_LIST=""; export PROVIDERS_BLOCK PROVIDERS_LIST

PROVIDERS_OF() { # (url...) -> exported $PROVIDERS_BLOCK / $PROVIDERS_LIST
  local block="" list="" name url i=0
  for url in "$@"; do
    i=$((i + 1))
    case $i in
      1) name="SUB1" ;;
      2) name="SUB2" ;;
      *) name="SUB$i" ;;
    esac
    block+="  ${name}:
    type: http
    url: \"${url}\"
    interval: 3600
"
    list+="      - ${name}
"
  done
  export PROVIDERS_BLOCK="$block"
  export PROVIDERS_LIST="$list"
}

helper_build() { # (outdir)
  local validate=(-no-validate)
  [[ -n "$MIHOMO_BIN" ]] && validate=(-test-bin "$MIHOMO_BIN")
  apply_config_env "$1"
  "$HELPER" build -template "$TEMPLATE" -workdir "$WORKDIR" \
    -config-name "$CONFIG" -out "$1" "${validate[@]}" >/dev/null 2>&1
}

envsubst_with() { # (block groups); input must be piped
  env SUBPOLICY_BLOCK="$1" SUBPOLICY_GROUPS="$2" envsubst
}

expect_eq() { # (label got want)
  if [[ "$2" != "$3" ]]; then
    echo "FAIL $1" >&2
    diff <(echo "$3") <(echo "$2") | head -40 >&2
    exit 1
  fi
  echo "ok: $1"
}

normalize() { sed 's/[[:space:]]*$//' | sed 's/^[[:space:]]*#.*$//' | grep -v '^[[:space:]]*$' || true; }

cache_for() { # (url) -> provider cache path under $WORKDIR
  local url="$1" sum
  sum="$(printf '%s' "$url" | md5sum | cut -d' ' -f1)"
  mkdir -p "$WORKDIR/proxies"
  printf '%s/proxies/%s' "$WORKDIR" "$sum"
}

# ---------------------------------------------------------------------------
# 1. Shape A parity: helper build without rules keeps today's output
# ---------------------------------------------------------------------------
PROVIDERS_OF "$URL1" "$URL2"
helper_build "$WORK/shapeA"
BLOCK_A="$(cat "$WORK/shapeA/block")"
GROUPS_A="$(cat "$WORK/shapeA/groups")"
[[ "$BLOCK_A" == *'rules:'* && "$BLOCK_A" == *'MATCH,GLOBAL'* ]]
[[ -z "$GROUPS_A" ]]

MASTER_TEMPLATE="$(git -C "$REPO" show master:mihomo-fs/etc/mihomo_preset/template/default_config.yaml)"
BASELINE="$(printf '%s' "$MASTER_TEMPLATE" | envsubst_with "" "" | normalize)"
SHAPE_A="$(envsubst_with "$BLOCK_A" "$GROUPS_A" < "$TEMPLATE" | normalize)"
expect_eq "Shape A parity with master template expansion" "$SHAPE_A" "$BASELINE"

# ---------------------------------------------------------------------------
# fixtures
# ---------------------------------------------------------------------------
cat > "$WORK/sub1.yaml" <<'EOF'
proxies:
  - name: SUB1-One
    type: vless
    server: 10.11.0.1
    port: 443
    uuid: 00000000-0000-0000-0000-000000000001
  - name: SUB1-Two
    type: vless
    server: 10.11.0.2
    port: 443
    uuid: 00000000-0000-0000-0000-000000000002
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
      - SUB1-Two
    url: https://www.gstatic.com/generate_204
    interval: 300
rules:
  - DOMAIN,example.test,PROXY
  - MATCH,PROXY
EOF

cat > "$WORK/sub2.yaml" <<'EOF'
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

cat > "$WORK/norules.yaml" <<'EOF'
proxies:
  - name: NORULES-One
    type: vless
    server: 10.13.0.1
    port: 443
    uuid: 22222222-2222-2222-2222-222222222222
EOF

# ---------------------------------------------------------------------------
# 2. Shape B: two subscriptions with different routing policies
# ---------------------------------------------------------------------------
PROVIDERS_OF "$URL1" "$URL2"
cp "$WORK/sub1.yaml" "$(cache_for "$URL1")"
cp "$WORK/sub2.yaml" "$(cache_for "$URL2")"

helper_build "$WORK/shapeB"
BLOCK_B="$(cat "$WORK/shapeB/block")"
GROUPS_B="$(cat "$WORK/shapeB/groups")"
[[ "$BLOCK_B" == *'MATCH,ROUTING'* ]]
[[ "$GROUPS_B" == *'"ROUTING"'* ]]

SHAPE_B_CFG="$WORK/work/etc/mihomo/default_config.yaml"
printf '%s\n' "$(envsubst_with "$BLOCK_B" "$GROUPS_B" < "$TEMPLATE")" > "$SHAPE_B_CFG"

python3 - "$SHAPE_B_CFG" <<'EOF'
import sys, yaml

cfg = yaml.safe_load(open(sys.argv[1]))

# dispatcher shape
assert cfg["rules"] == ["MATCH,ROUTING"], cfg["rules"]
sub_rules = cfg["sub-rules"]
for key in ("SUB1", "SUB2", "LOCAL"):
    assert key in sub_rules, f"missing sub-rule set {key}"
assert sub_rules["LOCAL"] == [
    "AND,((NETWORK,udp),(DST-PORT,443)),QUIC UDP 443",
    "IN-NAME,tun-in,SELECTOR",
    "IN-NAME,mixed-in,SELECTOR",
    "MATCH,GLOBAL",
], sub_rules["LOCAL"]

proxies = {p["name"]: p for p in cfg["proxies"]}
for provider in ("SUB1", "SUB2"):
    rematch = proxies[f"ROUTING {provider}"]
    assert rematch["type"] == "rematch", rematch
    assert rematch["target-sub-rule"] in sub_rules, (rematch, sub_rules)
assert proxies["ROUTING LOCAL"]["target-sub-rule"] == "LOCAL"

groups = {g["name"]: g for g in cfg["proxy-groups"]}
routing = groups["ROUTING"]
assert routing["type"] == "select"
for option in routing["proxies"]:
    assert option in proxies or option in groups, option

# every target of every imported rule must resolve in this config
valid = set(proxies) | set(groups) | {"DIRECT", "REJECT", "REJECT-DROP",
                                      "COMPATIBLE", "PASS", "PASS-RULE", "GLOBAL"}
for key, rules in sub_rules.items():
    for rule in rules:
        parts = [p.strip() for p in rule.split(",")]
        tp = parts[0].upper()
        if tp in ("NOT", "OR", "AND", "SUB-RULE", "DOMAIN-REGEX",
                  "PROCESS-NAME-REGEX", "PROCESS-PATH-REGEX"):
            target = parts[-1]
        elif tp == "MATCH":
            target = parts[1]
        else:
            target = parts[2]
        assert target in valid, f"unresolved target {target} in sub-rule {key}: {rule}"

# imported group + authored-order semantics: server refs are inline
# filtered groups, not a group-level use/filter that reorders proxies
assert "SUB1 PROXY" in groups, sorted(groups)
assert "SUB1 Auto select" in groups, sorted(groups)
inner = groups["SUB1 Auto select"]
assert inner["proxies"] == ["SUB1 SUB1-One", "SUB1 SUB1-Two"], inner
assert "use" not in inner and "filter" not in inner, inner
outer = groups["SUB1 PROXY"]
assert outer["proxies"] == ["SUB1 Auto select", "DIRECT"], outer
for server in ("SUB1-One", "SUB1-Two"):
    sg = groups["SUB1 " + server]
    assert sg["use"] == ["SUB1"], sg
    assert sg["filter"] == "^(?:" + server + ")\\z", sg

# template sections preserved
for name in ("SELECTOR", "AUTO", "FALLBACK", "MANUAL", "LOADBALANCE", "QUIC UDP 443"):
    assert name in groups, sorted(groups)
assert groups["LOADBALANCE"]["type"] == "load-balance"
providers = cfg["proxy-providers"]
assert providers["SUB1"]["url"] == "https://panel.example.com/mihomo/subid1"
assert "SUB1 ads" not in cfg.get("rule-providers", {})
assert cfg["dns"]["enable"] is True and cfg["dns"]["respect-rules"] is True
assert cfg["listeners"]
assert list(sys.argv) == [sys.argv[0], sys.argv[1]]
print("ok: Shape B structural checks")
EOF

# rule-provider import + per-server filtered group appear when the policy uses them
cat > "$WORK/sub1b.yaml" <<'EOF'
proxies:
  - name: SUB1-One
    type: vless
    server: 10.11.0.1
    port: 443
    uuid: 00000000-0000-0000-0000-000000000001
rules:
  - RULE-SET,ads,REJECT
  - DOMAIN,server.test,SUB1-One
  - MATCH,PROXY
proxy-groups:
  - name: PROXY
    type: select
    proxies:
      - SUB1-One
rule-providers:
  ads:
    behavior: domain
    format: yaml
    url: https://example.com/ads-list.yaml
    path: ./rules/a/ads-list.yaml
    interval: 21600
EOF
cp "$WORK/sub1b.yaml" "$(cache_for "$URL1")"
helper_build "$WORK/shapeB2"
envsubst_with "$(cat "$WORK/shapeB2/block")" "$(cat "$WORK/shapeB2/groups")" < "$TEMPLATE" > "$WORK/shapeB2.yaml"
python3 - "$WORK/shapeB2.yaml" <<'EOF'
import sys, yaml
cfg = yaml.safe_load(open(sys.argv[1]))
rps = cfg["rule-providers"]
assert "SUB1 ads" in rps, rps
assert rps["SUB1 ads"]["url"] == "https://example.com/ads-list.yaml"
assert rps["SUB1 ads"]["path"] == "rules/SUB1/ads-list.yaml", rps["SUB1 ads"]
assert rps["SUB1 ads"]["behavior"] == "domain"
groups = {g["name"]: g for g in cfg["proxy-groups"]}
assert "SUB1" not in groups, sorted(groups)                                # no whole-pool group
assert "SUB1 SUB1-One" in groups, sorted(groups)                          # per-server filtered group
server_group = groups["SUB1 SUB1-One"]
assert server_group["use"] == ["SUB1"], server_group
assert server_group["filter"] == "^(?:SUB1-One)\\z", server_group
assert groups["SUB1 PROXY"]["proxies"] == ["SUB1 SUB1-One"], groups["SUB1 PROXY"]
assert "DOMAIN,server.test,SUB1 SUB1-One" in cfg["sub-rules"]["SUB1"], cfg["sub-rules"]["SUB1"]
assert "RULE-SET,SUB1 ads,REJECT" in cfg["sub-rules"]["SUB1"]
print("ok: rule-provider namespace and per-server filtered group")
EOF

# X1: empty-fallback must be a top-level non-group proxy. COMPATIBLE is valid
# and must survive into a config accepted by the real test binary.
cat > "$WORK/sub1-emptyfb.yaml" <<'EOF'
proxies:
  - name: SUB1-One
    type: vless
    server: 10.11.0.1
    port: 443
    uuid: 00000000-0000-0000-0000-000000000001
proxy-groups:
  - name: PROXY
    type: fallback
    proxies:
      - SUB1-One
      - DIRECT
    empty-fallback: COMPATIBLE
rules:
  - MATCH,PROXY
EOF
cp "$WORK/sub1-emptyfb.yaml" "$(cache_for "$URL1")"
helper_build "$WORK/shapeEF"
envsubst_with "$(cat "$WORK/shapeEF/block")" "$(cat "$WORK/shapeEF/groups")" < "$TEMPLATE" > "$WORK/empty-fallback.yaml"
python3 - "$WORK/empty-fallback.yaml" <<'EOF'
import sys, yaml
cfg = yaml.safe_load(open(sys.argv[1]))
groups = {g["name"]: g for g in cfg["proxy-groups"]}
g = groups["SUB1 PROXY"]
assert g["proxies"] == ["SUB1 SUB1-One", "DIRECT"], g
assert g["empty-fallback"] == "COMPATIBLE", g
print("ok: empty-fallback COMPATIBLE retained with authored order")
EOF

# 3x-ui-shaped subscription: several groups partition one server pool and one
# rule targets a single server. Every imported group keeps its exact subset.
cat > "$WORK/sub1-3xui.yaml" <<'EOF'
proxies:
  - name: Finland
    type: vless
    server: 10.21.0.1
    port: 443
    uuid: 00000000-0000-0000-0000-000000000011
  - name: Germany
    type: vless
    server: 10.21.0.2
    port: 443
    uuid: 00000000-0000-0000-0000-000000000012
  - name: Japan
    type: vless
    server: 10.21.0.3
    port: 443
    uuid: 00000000-0000-0000-0000-000000000013
proxy-groups:
  - name: "🚀 节点选择"
    type: select
    proxies:
      - Finland
      - Germany
      - Japan
  - name: "🇪🇺 EU"
    type: url-test
    proxies:
      - Finland
      - Germany
  - name: "🇯🇵 JP"
    type: select
    proxies:
      - Japan
rules:
  - DOMAIN,eu.example,🇪🇺 EU
  - DOMAIN,jp.example,🇯🇵 JP
  - DOMAIN,jp-one.example,Japan
  - MATCH,🚀 节点选择
EOF
PROVIDERS_OF "$URL1"
cp "$WORK/sub1-3xui.yaml" "$(cache_for "$URL1")"
helper_build "$WORK/shape3xui"
envsubst_with "$(cat "$WORK/shape3xui/block")" "$(cat "$WORK/shape3xui/groups")" < "$TEMPLATE" > "$WORK/shape3xui.yaml"
python3 - "$WORK/shape3xui.yaml" <<'EOF'
import sys, yaml

cfg = yaml.safe_load(open(sys.argv[1]))
groups = {g["name"]: g for g in cfg["proxy-groups"]}
expected_proxies = {
    "SUB1 🇪🇺 EU": ["SUB1 Finland", "SUB1 Germany"],
    "SUB1 🇯🇵 JP": ["SUB1 Japan"],
    "SUB1 🚀 节点选择": ["SUB1 Finland", "SUB1 Germany", "SUB1 Japan"],
}
for name, proxies_ in expected_proxies.items():
    assert name in groups, (name, sorted(groups))
    assert groups[name]["proxies"] == proxies_, (name, groups[name])
    assert "use" not in groups[name] and "filter" not in groups[name], groups[name]
for server, filt in {
    "SUB1 Finland": "^(?:Finland)\\z",
    "SUB1 Germany": "^(?:Germany)\\z",
    "SUB1 Japan": "^(?:Japan)\\z",
}.items():
    assert server in groups, (server, sorted(groups))
    assert groups[server]["use"] == ["SUB1"], groups[server]
    assert groups[server]["filter"] == filt, groups[server]
sub = cfg["sub-rules"]["SUB1"]
for rule in (
    "DOMAIN,eu.example,SUB1 🇪🇺 EU",
    "DOMAIN,jp.example,SUB1 🇯🇵 JP",
    "DOMAIN,jp-one.example,SUB1 Japan",
    "MATCH,SUB1 🚀 节点选择",
):
    assert rule in sub, (rule, sub)
assert "SUB1" not in groups, sorted(groups)
print("ok: 3x-ui-shaped multi-group subscription keeps authored proxy order and exact subsets")
EOF

# restore fixture sub1
cp "$WORK/sub1.yaml" "$(cache_for "$URL1")"

# ---------------------------------------------------------------------------
# 3. no-rules subscription stays Shape A; regeneration is deterministic
# ---------------------------------------------------------------------------
PROVIDERS_OF "$URLN"
cp "$WORK/norules.yaml" "$(cache_for "$URLN")"
helper_build "$WORK/shapeC"
[[ "$(cat "$WORK/shapeC/block")" == *'MATCH,GLOBAL'* ]]
[[ -z "$(cat "$WORK/shapeC/groups")" ]]

PROVIDERS_OF "$URL1" "$URL2"
cp "$WORK/sub1.yaml" "$(cache_for "$URL1")"
cp "$WORK/sub2.yaml" "$(cache_for "$URL2")"
helper_build "$WORK/shapeB1"
helper_build "$WORK/shapeB3"
expect_eq "regeneration is deterministic" \
  "$(cat "$WORK/shapeB1/block")
$(cat "$WORK/shapeB1/groups")" \
  "$(cat "$WORK/shapeB3/block")
$(cat "$WORK/shapeB3/groups")"

# ---------------------------------------------------------------------------
# 4. IMPORT_RULES gate: rule import is opt-in. With the gate closed (any value
#    other than 1) the boot must not invoke the helper at all and must keep
#    master parity even when the subscription caches carry rules — the
#    $SUBPOLICY_BLOCK placeholder carries the whole rules: section, so the
#    entrypoint emits the template rules block itself: for the disabled gate,
#    and, loudly, when the gate is enabled but the helper cannot run (no
#    silent rules-free boot). The chain checks evaluate the REAL gate code
#    extracted from entrypoint.sh, not a mirror of it.
# ---------------------------------------------------------------------------
DISABLED_BLOCK="$(sed -n "/<<'SUBPOLICY_DEFAULT_RULES'/,/^SUBPOLICY_DEFAULT_RULES\$/p" "$REPO/entrypoint.sh" | sed '1d;$d')"
[[ -n "$DISABLED_BLOCK" ]] || { echo "FAIL: disabled default rules block not found in entrypoint.sh"; exit 1; }

SUBPOLICY_SECTION="$(sed -n "/^### SUBPOLICY:/,/^export SUBPOLICY_GROUPS\$/p" "$REPO/entrypoint.sh")"
[[ -n "$SUBPOLICY_SECTION" ]] || { echo "FAIL: SUBPOLICY gate section not found in entrypoint.sh"; exit 1; }
[[ ! -x /usr/bin/subpolicy ]] || { echo "FAIL: /usr/bin/subpolicy must not exist on the test host (helper-masked case assumes absence)"; exit 1; }

GATE_LOG="$WORK/gate.log"
run_entrypoint_gate_env() { # (import_rules [template] [envsubst]) -> emitted
                            # $SUBPOLICY_BLOCK; the real chain, its gate log
                            # appended to $GATE_LOG for one-shot assertions
  local import_rules="$1" tpl="${2:-}" envsubst_mode="${3:-}"
  [ -n "$tpl" ] || tpl="$TEMPLATE"
  : > "$GATE_LOG"
  (
    set +e   # the entrypoint runs without errexit; its `cond && cmd` lines rely on that
    export CONFIG="default_config.yaml" WORKDIR="$WORKDIR" IMPORT_RULES="$import_rules" TEMPLATE_FILE="$tpl"
    [ -n "$envsubst_mode" ] && export ENVSUBST="$envsubst_mode"
    log() { printf '%s\n' "$*" >> "$GATE_LOG"; }
    eval "$SUBPOLICY_SECTION"
    printf '%s' "$SUBPOLICY_BLOCK"
  )
}

run_entrypoint_gate() { # (IMPORT_RULES) -> emitted $SUBPOLICY_BLOCK, real chain
  run_entrypoint_gate_env "$1" "" ""
}

GATE_OFF_BLOCK="$(run_entrypoint_gate "")"
expect_eq "real gate chain (unset) emits the template rules block" "$GATE_OFF_BLOCK" "$DISABLED_BLOCK"
gate_count() { local pat="$1" rc; rc=$(grep -c "$pat" "$GATE_LOG" || true); printf '%s' "$rc"; }
# master behavior stays silent: the disabled gate logs no subpolicy lines at
# all (the loud-skip guard of the same chain must not fire on IMPORT_RULES off)
[[ $(gate_count "subpolicy") == "0" ]] || {
  echo "FAIL: gate-off (master behavior) must log no subpolicy lines: $(cat "$GATE_LOG")"; exit 1; }

GATE_HELPER_MASKED_BLOCK="$(run_entrypoint_gate 1)"
expect_eq "real gate chain (IMPORT_RULES=1, helper masked) falls through to the same block" "$GATE_HELPER_MASKED_BLOCK" "$DISABLED_BLOCK"
[[ $(gate_count "missing or not executable") == "1" ]] || {
  echo "FAIL: helper-masked boot must warn exactly once per boot, got $(gate_count 'missing or not executable')"; exit 1; }
[[ $(gate_count "subpolicy") == "1" ]] || {
  echo "FAIL: helper-masked boot must log only the single helper warning: $(cat "$GATE_LOG")"; exit 1; }

# ---------------------------------------------------------------------------
# 4b. loud skip: IMPORT_RULES=1, but import cannot proceed because the
#     user's own configuration file governs. Two distinguishable reasons,
#     each logged exactly once per boot, never on the master path: a user
#     file is used verbatim (ENVSUBST=0, no envsubst at all), or the
#     template carries no $SUBPOLICY_BLOCK marker (its own rules are final).
#     No behavior change: $SUBPOLICY_BLOCK stays empty either way, so the
#     file-defined rules stand untouched.
# ---------------------------------------------------------------------------
NO_MARKER_TEMPLATE="$WORK/no-marker-template.yaml"
cat > "$NO_MARKER_TEMPLATE" <<'EOF'
# a user template without the subpolicy markers: its own rules are final
mixed-port: 1080
proxies:
  - name: USER-ONE
    type: socks5
    server: 127.0.0.1
    port: 1081
rules:
  - DOMAIN,user.test,USER-ONE
  - MATCH,DIRECT
EOF

B_MARKERLESS_BLOCK="$(run_entrypoint_gate_env 1 "$NO_MARKER_TEMPLATE" "")"
[[ -z "$B_MARKERLESS_BLOCK" ]] || {
  echo "FAIL: markerless skip must leave \$SUBPOLICY_BLOCK empty: $B_MARKERLESS_BLOCK"; exit 1; }
[[ $(gate_count "import skipped") == "1" ]] || {
  echo "FAIL: markerless skip must log exactly once per boot: $(cat "$GATE_LOG")"; exit 1; }
[[ $(gate_count "template defines no") == "1" && $(gate_count "config file is user-defined") == "0" ]] || {
  echo "FAIL: markerless skip must use the marker message only: $(cat "$GATE_LOG")"; exit 1; }
[[ $(gate_count "subpolicy") == "1" ]] || {
  echo "FAIL: markerless skip must log nothing but the skip message: $(cat "$GATE_LOG")"; exit 1; }
expect_eq "markerless skip keeps the template's own rules" \
  "$(envsubst_with "" "" < "$NO_MARKER_TEMPLATE" | normalize)" "$(normalize < "$NO_MARKER_TEMPLATE")"

# BLOCK present but GROUPS missing: a dispatcher without the ROUTING group can
# never be valid, so import is skipped with a distinct one-shot log, the block
# stays empty (the file's own rules govern) and the watcher is not started.
BLOCK_ONLY_TEMPLATE="$WORK/block-only-template.yaml"
cat > "$BLOCK_ONLY_TEMPLATE" <<'EOF'
proxy-providers:
$PROVIDERS_BLOCK
proxy-groups:
  - name: USERGROUP
    type: select
    proxies: [DIRECT]
rules:
  - DOMAIN,user.test,USERGROUP
  - MATCH,DIRECT
$SUBPOLICY_BLOCK
EOF
B_BLOCK_ONLY="$(run_entrypoint_gate_env 1 "$BLOCK_ONLY_TEMPLATE" "")"
[[ -z "$B_BLOCK_ONLY" ]] || {
  echo "FAIL: BLOCK-only template must leave \$SUBPOLICY_BLOCK empty: $B_BLOCK_ONLY"; exit 1; }
[[ $(gate_count "misses \\\$SUBPOLICY_GROUPS") == "1" ]] || {
  echo "FAIL: BLOCK-only skip must log exactly once per boot: $(cat "$GATE_LOG")"; exit 1; }
[[ $(gate_count "subpolicy") == "1" ]] || {
  echo "FAIL: BLOCK-only skip must log nothing but the skip message: $(cat "$GATE_LOG")"; exit 1; }
grep -B12 'subpolicy watch -template' "$REPO/entrypoint.sh" | grep -q 'SUBPOLICY_GROUPS' || {
  echo "FAIL: the watcher start condition must require \$SUBPOLICY_GROUPS"; exit 1; }
if grep -B4 'subpolicy watch -template' "$REPO/entrypoint.sh" | grep -q 'PROVIDERS_BLOCK'; then
  echo "FAIL: the watcher must also support templates with hardcoded providers"; exit 1
fi
grep -A1 'subpolicy watch -template' "$REPO/entrypoint.sh" | grep -q -- '-out "\$WORKDIR/.subpolicy"' || {
  echo "FAIL: the watcher invocation must pass -out explicitly"; exit 1; }
grep -B12 'subpolicy build -template' "$REPO/entrypoint.sh" | grep -q 'SUBPOLICY_GROUPS' || {
  echo "FAIL: the helper build branch must require \$SUBPOLICY_GROUPS"; exit 1; }
echo "ok: BLOCK-only template skips import loudly (GROUPS missing, watcher gated)"

B_USERFILE_BLOCK="$(run_entrypoint_gate_env 1 "$TEMPLATE" 0)"
[[ -z "$B_USERFILE_BLOCK" ]] || {
  echo "FAIL: user-file skip must leave \$SUBPOLICY_BLOCK empty: $B_USERFILE_BLOCK"; exit 1; }
[[ $(gate_count "import skipped") == "1" ]] || {
  echo "FAIL: user-file skip must log exactly once per boot: $(cat "$GATE_LOG")"; exit 1; }
[[ $(gate_count "config file is user-defined") == "1" && $(gate_count "template defines no") == "0" ]] || {
  echo "FAIL: user-file skip must use the user-file message only: $(cat "$GATE_LOG")"; exit 1; }
[[ $(gate_count "subpolicy") == "1" ]] || {
  echo "FAIL: user-file skip must log nothing but the skip message: $(cat "$GATE_LOG")"; exit 1; }

PROVIDERS_OF "$URL1" "$URL2"
cp "$WORK/sub1.yaml" "$(cache_for "$URL1")"
cp "$WORK/sub2.yaml" "$(cache_for "$URL2")"
# the helper is deliberately NOT invoked here: with rule-bearing caches a
# helper build would emit the ROUTING dispatcher, which parity forbids
expect_eq "IMPORT_RULES unset keeps master parity with rule-bearing subscriptions" \
  "$(envsubst_with "$DISABLED_BLOCK" "" < "$TEMPLATE" | normalize)" "$BASELINE"

envsubst_with "$DISABLED_BLOCK" "" < "$TEMPLATE" > "$WORK/gate-off.yaml"
envsubst_with "$GATE_HELPER_MASKED_BLOCK" "" < "$TEMPLATE" > "$WORK/gate-masked.yaml"
python3 - "$WORK/gate-off.yaml" "$WORK/gate-masked.yaml" <<'EOF'
import sys, yaml
for path in sys.argv[1:]:
    cfg = yaml.safe_load(open(path))
    assert cfg["rules"] == [
        "AND,((NETWORK,udp),(DST-PORT,443)),QUIC UDP 443",
        "IN-NAME,tun-in,SELECTOR",
        "IN-NAME,mixed-in,SELECTOR",
        "MATCH,GLOBAL",
    ], (path, cfg["rules"])
    assert "sub-rules" not in cfg and "rule-providers" not in cfg, sorted(cfg)
    group_names = {g["name"] for g in cfg["proxy-groups"]}
    assert not [n for n in group_names if n == "ROUTING" or n.startswith("ROUTING ")], (path, sorted(group_names))
    assert not [n for n in group_names if n.startswith("SUB")], (path, sorted(group_names))
    assert set(cfg["proxy-providers"]) == {"SUB1", "SUB2"}, (path, cfg["proxy-providers"])
print("ok: gate-off and helper-masked cold starts (no ROUTING group, no sub-rules, template rules only)")
EOF

# ---------------------------------------------------------------------------
# 4c. F1: portable bounded final `mihomo -t`. A watchdog SIGKILLs the child
#     at the deadline even when it ignores TERM; timeout detection is keyed
#     on the watchdog flag, not on an arbitrary exit code. Run the extracted
#     functions under sh, dash and Alpine ash (when available).
# ---------------------------------------------------------------------------
F1_SCRIPT="$WORK/f1-final-validate.sh"
{
  cat <<'F1HEAD'
#!/bin/sh
set -u
BASEDIR=$1
LOGFILE="$BASEDIR/log"
mkdir -p "$BASEDIR"
fail() { echo "FAIL: $*" >&2; exit 1; }
log() { printf '%s\n' "$*" >> "$LOGFILE"; }
SUBPOLICY_VALIDATE_TIMEOUT=1
F1HEAD
  sed -n '/^subpolicy_mihomo_test()/,/^}/p' "$REPO/entrypoint.sh"
  sed -n '/^subpolicy_final_validate()/,/^}/p' "$REPO/entrypoint.sh"
  cat <<'F1TAIL'

# Case 1: TERM-ignoring child -> SIGKILL at the deadline, cause logged once,
# previous config restored, plan discarded, no surviving child.
case_dir="$BASEDIR/f1-term-ignore"
rm -rf "$case_dir"; mkdir -p "$case_dir/bin" "$case_dir/work/.subpolicy"
cat > "$case_dir/bin/mihomo" <<'MIHOMO'
#!/bin/sh
echo $$ > "$PIDFILE"
trap '' TERM
while :; do sleep 1; done
MIHOMO
chmod +x "$case_dir/bin/mihomo"
export PIDFILE="$case_dir/pid"
export PATH="$case_dir/bin:$PATH"
WORKDIR="$case_dir/work"
CONFIG=default_config.yaml
SUBPOLICY_PREV_CONFIG="$WORKDIR/$CONFIG.subpolicy-prev"
printf 'previous\n' > "$WORKDIR/$CONFIG"
printf 'previous\n' > "$SUBPOLICY_PREV_CONFIG"
printf 'stale-plan\n' > "$WORKDIR/.subpolicy/retention-plan.json"
: > "$LOGFILE"
start=$(date +%s)
( subpolicy_final_validate )
rc=$?
elapsed=$(( $(date +%s) - start ))
[ "$rc" = "0" ] || fail "timeout restore rc=$rc"
[ "$elapsed" -lt 5 ] || fail "timeout was not bounded (${elapsed}s)"
[ "$(cat "$WORKDIR/$CONFIG")" = "previous" ] || fail "previous config not restored"
[ ! -e "$WORKDIR/.subpolicy/retention-plan.json" ] || fail "plan not discarded"
[ ! -e "$SUBPOLICY_PREV_CONFIG" ] || fail "pre-write copy not consumed"
[ "$(grep -c 'timed out after 1s' "$LOGFILE" || true)" = "1" ] || fail "timeout cause not logged once"
[ "$(grep -c 'previous config restored' "$LOGFILE" || true)" = "1" ] || fail "restore not logged"
child=$(cat "$PIDFILE")
if kill -0 "$child" 2>/dev/null; then fail "TERM-ignoring child survived SIGKILL"; fi

# Case 2: a child that merely exits 124 must NOT be reported as a timeout.
case_dir="$BASEDIR/f1-exit-124"
rm -rf "$case_dir"; mkdir -p "$case_dir/bin" "$case_dir/work/.subpolicy"
cat > "$case_dir/bin/mihomo" <<'MIHOMO'
#!/bin/sh
exit 124
MIHOMO
chmod +x "$case_dir/bin/mihomo"
export PATH="$case_dir/bin:$PATH"
WORKDIR="$case_dir/work"
CONFIG=default_config.yaml
SUBPOLICY_PREV_CONFIG="$WORKDIR/$CONFIG.subpolicy-prev"
printf 'previous\n' > "$WORKDIR/$CONFIG"
printf 'previous\n' > "$SUBPOLICY_PREV_CONFIG"
: > "$LOGFILE"
( subpolicy_final_validate )
rc=$?
[ "$rc" = "0" ] || fail "arbitrary-124 restore rc=$rc"
[ "$(grep -c 'timed out after' "$LOGFILE" || true)" = "0" ] || fail "arbitrary 124 misreported as timeout"
[ "$(grep -c 'generated config rejected' "$LOGFILE" || true)" = "1" ] || fail "rejection not logged"

# Case 3: timeout with no previous config exits 1 and does not exec an
# invalid file.
case_dir="$BASEDIR/f1-no-previous"
rm -rf "$case_dir"; mkdir -p "$case_dir/bin" "$case_dir/work/.subpolicy"
cat > "$case_dir/bin/mihomo" <<'MIHOMO'
#!/bin/sh
trap '' TERM
while :; do sleep 1; done
MIHOMO
chmod +x "$case_dir/bin/mihomo"
export PATH="$case_dir/bin:$PATH"
WORKDIR="$case_dir/work"
CONFIG=default_config.yaml
SUBPOLICY_PREV_CONFIG="$WORKDIR/$CONFIG.subpolicy-prev"
: > "$LOGFILE"
( subpolicy_final_validate )
rc=$?
[ "$rc" != "0" ] || fail "timeout without previous config must exit nonzero"
[ "$(grep -c 'no previous config exists' "$LOGFILE" || true)" = "1" ] || fail "no-previous cause not logged"
[ ! -e "$WORKDIR/$CONFIG" ] || fail "invalid config left behind"
echo "f1-ok"
F1TAIL
} > "$F1_SCRIPT"
grep -q "timed out after" "$REPO/entrypoint.sh" \
  || { echo "FAIL: the validation timeout cause is not logged"; exit 1; }
[[ -s "$F1_SCRIPT" ]] || { echo "FAIL: F1 test script missing"; exit 1; }
run_f1() { # (label, interpreter...)
  local label="$1"; shift
  "$@" "$F1_SCRIPT" "$WORK/f1-$label" >"$WORK/f1-$label.out" 2>&1 \
    || { echo "FAIL: F1 portable validation test failed under $label"; cat "$WORK/f1-$label.out" "$WORK/f1-$label/log" 2>/dev/null; exit 1; }
  echo "ok: final mihomo -t watchdog under $label (TERM ignored, flag-keyed timeout, restore/exit)"
}
run_f1 sh sh
if command -v dash >/dev/null 2>&1; then
  run_f1 dash dash
fi
if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
  F1_ASH_IMG="${BOOT_GUARD_IMG:-alpine:3.21}"
  if docker image inspect "$F1_ASH_IMG" >/dev/null 2>&1 || docker pull -q "$F1_ASH_IMG" >/dev/null 2>&1; then
    run_f1 ash docker run --rm -u "$(id -u):$(id -g)" -v "$WORK:$WORK" "$F1_ASH_IMG" sh "$F1_SCRIPT" "$WORK/f1-ash"
  else
    echo "SKIP: cannot obtain $F1_ASH_IMG; ash watchdog test not run"
  fi
else
  echo "SKIP: Docker unavailable; ash watchdog test not run"
fi

# ---------------------------------------------------------------------------
# 5. degraded boot: any `subpolicy build` failure must emit the unchanged
#    default template rules block (parity fallback), never an empty block
# ---------------------------------------------------------------------------
DEGRADED="$WORK/degraded-out"
rm -rf "$DEGRADED"
if "$HELPER" build -template "$WORK/template-missing.yaml" -workdir "$WORKDIR" \
     -config-name "$CONFIG" -out "$DEGRADED" >/dev/null 2>&1; then
  echo "FAIL: build with unreadable template must exit nonzero"; exit 1
fi
[[ -s "$DEGRADED/block" ]] || { echo "FAIL: degraded build must still write the fallback block"; exit 1; }
[[ ! -s "$DEGRADED/groups" ]] || { echo "FAIL: degraded fallback has no policy groups"; exit 1; }
expect_eq "degraded fallback equals the Shape A default block" \
  "$(cat "$DEGRADED/block")" "$(cat "$WORK/shapeA/block")"

# ---------------------------------------------------------------------------
# 5b. enabled-gate boot guard, in-container (Docker). A controlled
#     /usr/bin/subpolicy wrapper runs the REAL helper, then masks its block
#     file (missing / emptied) exactly like the brief's "mask block file
#     after helper run": helper exit 0 with an anomalous block must fall
#     through to the same loud default-block path (rules present, no
#     ROUTING, no exit). The real unreachable-fallback boot (M1) still exits
#     1. Kernel/CAP-gated boot tools are stubbed no-ops; the gate path,
#     entrypoint logic and envsubst stay real. Without a working Docker the
#     section is skipped loudly (CI covers it).
# ---------------------------------------------------------------------------
PROBE_IMG="${BOOT_GUARD_IMG:-alpine:3.21}"
if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
  if ! docker image inspect "$PROBE_IMG" >/dev/null 2>&1 && ! docker pull -q "$PROBE_IMG" >/dev/null 2>&1; then
    echo "SKIP: cannot obtain $PROBE_IMG; enabled-gate boot-guard probes not run"
  else
    # the probe container is musl-based: mount a static (CGO_ENABLED=0, like
    # the release build) copy of the helper instead of the host-built one
    (cd "$REPO/mihomo-subpolicy" && CGO_ENABLED=0 go build -C . -o "$WORK/subpolicy-static" .) \
      || { echo "FAIL: cannot build the static helper for the boot-guard probe"; exit 1; }
    apply_config_env
    PROVIDERS_OF "$URL1" "$URL2"
    # hand the exact boot ENV into the container (Dockerfile defaults + TUN)
    declare -px EXTERNAL_CONTROLLER_ADDRESS UI_PORT EXTERNAL_UI_URL UI_SECRET UNIFIED_DELAY LOG_LEVEL IPV6 \
      FIND_PROCESS_MODE TCP_CONCURRENT KEEP_ALIVE_IDLE KEEP_ALIVE_INTERVAL STORE_SELECTED HEALTH_CHECK_ENABLE \
      HEALTH_CHECK_URL HEALTH_CHECK_INTERVAL HEALTH_CHECK_TIMEOUT HEALTH_CHECK_LAZY HEALTH_CHECK_EXPECTED_STATUS \
      TOLERANCE MIXED_PORT TUN_STACK TUN_INET4_ADDRESS TUN_INET6_ADDRESS TUN_AUTO_REDIRECT TUN_AUTO_DETECT_INTERFACE \
      TUN_AUTO_ROUTE TUN_DISABLE_ICMP_FORWARDING EXTERNAL_UI_PATH TUN_IN_AUTOCONFIG DNS_ENABLE DNS_CACHE_ALGORITHM \
      DNS_PREFER_H3 DNS_USE_SYSTEM_HOSTS DNS_RESPECT_RULES DNS_LISTEN DNS_BOOTSTRAP DNS DNS_DEFAULT_NAMESERVER \
      DNS_NAMESERVER DNS_PROXY_SERVER_NAMESERVER DNS_FAKE_IP_RANGE DNS_FAKE_IP_TTL DNS_FAKE_IP_FILTER \
      DNS_FAKE_IP_FILTER_MODE LOADBALANCE_STRATEGY DNS_FAKE_IP_FILTER_MODE PROVIDERS_BLOCK PROVIDERS_LIST > "$WORK/boot.env"
    printf 'export TUN=1\n' >> "$WORK/boot.env"
    # the real entrypoint rebuilds PROVIDERS_BLOCK from SUB<n> variables, so
    # the probe must provide them (the prebuilt PROVIDERS_BLOCK is overwritten)
    printf 'export SUB1=%q\nexport SUB2=%q\n' "$URL1" "$URL2" >> "$WORK/boot.env"

    cat > "$WORK/boot-guard-probe.sh" <<'PROBE'
# the entrypoint needs bash ([[ ]] and process substitution) and a real
# envsubst; busybox ash can run neither, so re-exec this probe under bash once
command -v bash >/dev/null 2>&1 || {
  apk add --no-cache bash gettext-envsubst >/dev/null 2>&1
  exec bash "$0"
}
# stub kernel/CAP-gated boot tools: the probe verifies the config-generation
# path, not routing setup; everything on that path stays real
for tool in ip lsmod apk nft; do
  printf '%s\n' '#!/bin/sh' 'exit 0' > "/usr/local/bin/$tool"
  chmod +x "/usr/local/bin/$tool"
done
mkdir -p /etc/mihomo_preset
cp -r /repo/mihomo-fs/etc/mihomo_preset/template /etc/mihomo_preset/
cat > /usr/bin/mihomo <<'MIHOMO'
#!/bin/sh
if [ "$1" = "-t" ]; then
  echo t >> /t-calls
  # the helper validates its own candidate under .subpolicy/build-candidate-*;
  # the reviewer repro needs that one accepted while the final envsubst file
  # is rejected, so retention must not advance.
  case "$5" in
    */.subpolicy/build-candidate-*) echo "stub mihomo: helper candidate accepted"; exit 0 ;;
  esac
  if [ -f /reject-test ]; then
    echo "stub mihomo: synthetic final-config rejection" >&2
    exit 1
  fi
  echo "stub mihomo: config accepted"
  exit 0
fi
echo "stub-mihomo version"
exit 0
MIHOMO
chmod +x /usr/bin/mihomo

# masking wrapper at the gate path: run the REAL helper, then mask the block
# file per $SUBPOLICY_MASK_MODE after a successful run; watch cycles must no-op.
# The marker file proves whether ANY subpolicy invocation happened at all.
cat > /usr/bin/subpolicy <<'WRAP'
#!/bin/bash
: > /wrapper-ran
if [ "$1" = "watch" ]; then
  : > /watch-ran
  if [ -f "${WORKDIR}/.subpolicy/retention-plan.json" ]; then : > /plan-at-watch; fi
  if [ "${SUBPOLICY_MASK_MODE:-}" = "f3" ]; then
    # F3 discrimination: no caches means the real watcher cannot create a
    # fresh retention plan; only a leftover boot plan could write last-good
    # after the fake /version answer.
    rm -rf "${WORKDIR:?}/proxies"
    exec /subpolicy-real "$@"
  fi
  exit 0
fi
subpolicy_real_rc=0
case "${SUBPOLICY_MASK_MODE:-}" in
  missing|empty|f3)
    /subpolicy-real "$@" || subpolicy_real_rc=$?
    case "${SUBPOLICY_MASK_MODE}" in
      missing) rm -f "${WORKDIR:?}/.subpolicy/block" ;;
      empty|f3) : > "${WORKDIR:?}/.subpolicy/block" ;;
    esac
    exit "$subpolicy_real_rc"
    ;;
  failnoblock)
    # drop the final `-out DIR` pair and point into the read-only mount so the
    # real helper cannot write any fragment at all (M1: build failed, no
    # fallback file); arg shape is fixed by the entrypoint call
    args=()
    skip=0
    for a in "$@"; do
      if [ "$skip" = 1 ]; then skip=0; continue; fi
      if [ "$a" = "-out" ]; then skip=1; continue; fi
      args+=("$a")
    done
    /subpolicy-real "${args[@]}" -out /repo/subpolicy-blocked
    exit $?
    ;;
  *) exec /subpolicy-real "$@" ;;
esac
WRAP
chmod +x /usr/bin/subpolicy
. /container-env

fail() { echo "FAIL: $*" >&2; exit 1; }
boot_default() { # (mask_mode) resets /work and boots the default config
  export SUBPOLICY_MASK_MODE="$1"
  rm -rf /work && mkdir -p /work/etc/mihomo
  export WORKDIR=/work/etc/mihomo CONFIG=default_config.yaml IMPORT_RULES=1
  bash /repo/entrypoint.sh > /boot.log 2>&1 || return $?
  return 0
}

# helper exit 0 + missing block file -> same loud default-block path
rc=0; boot_default missing || rc=$?
[ "$rc" = "0" ] || fail "missing-block boot guard must not exit (rc=$rc)"
[ "$(grep -c 'wrote no/empty rules block' /boot.log)" = "1" ] \
  || fail "missing block: guard warning must be logged exactly once"
[ "$(grep -c 'refusing a rules-free config' /boot.log)" = "0" ] \
  || fail "missing block: the M1 exit-1 path must not fire for helper success"
CONFIG_OUT=/work/etc/mihomo/default_config.yaml
[ -f "$CONFIG_OUT" ] || fail "missing block: boot must still generate the config"
grep -q 'AND,((NETWORK,udp),(DST-PORT,443)),QUIC UDP 443' "$CONFIG_OUT" \
  || fail "missing block: generated config must keep the template rules"
grep -q 'MATCH,GLOBAL' "$CONFIG_OUT" || fail "missing block: template rules lost"
# no dispatcher or ROUTING group in the ACTIVE configuration (comments excluded)
! grep -v '^[[:space:]]*#' "$CONFIG_OUT" | grep -q 'ROUTING' \
  || fail "missing block: no active ROUTING configuration may appear"
echo "ok: boot guard (helper exit 0, missing block) -> default rules block, loud warning"

# helper exit 0 + emptied block file -> same outcome
rc=0; boot_default empty || rc=$?
[ "$rc" = "0" ] || fail "emptied-block boot guard must not exit (rc=$rc)"
[ "$(grep -c 'wrote no/empty rules block' /boot.log)" = "1" ] \
  || fail "empty block: guard warning must be logged exactly once"
grep -q 'AND,((NETWORK,udp),(DST-PORT,443)),QUIC UDP 443' "$CONFIG_OUT" \
  || fail "empty block: generated config must keep the template rules"
grep -q 'MATCH,GLOBAL' "$CONFIG_OUT" || fail "empty block: template rules lost"
! grep -v '^[[:space:]]*#' "$CONFIG_OUT" | grep -q 'ROUTING' \
  || fail "empty block: no active ROUTING configuration may appear"
echo "ok: boot guard (helper exit 0, empty block) -> same default rules block"

# M1 preserved: build failure with no writable fragment dir still exits 1
rc=0; boot_default failnoblock || rc=$?
[ "$rc" != "0" ] || fail "M1 corner must still exit 1"
grep -q 'refusing a rules-free config' /boot.log \
  || fail "M1 corner must keep its loud refusal message"
[ ! -f "$CONFIG_OUT" ] || fail "M1 corner exits before generating the config"
echo "ok: M1 (build failed, no fallback file) still refuses loudly with exit 1"

# final envsubst validation on the import path: healthy boots validate the
# exact generated file, and a pre-existing config is protected by the
# pre-write copy (restored atomically on failure)
boot_previous() { # (mask-mode, default real)
  export SUBPOLICY_MASK_MODE="${1:-real}"
  rm -f /watch-ran /plan-at-watch
  rm -rf /work && mkdir -p /work/etc/mihomo/proxies /work/etc/mihomo/.subpolicy/lastgood
  printf 'sentinel: previous-boot\n' > /previous-sentinel
  cp /previous-sentinel /work/etc/mihomo/default_config.yaml
  # a real provider cache makes the helper produce a non-empty retention plan
  sub1_url=$(printf '%s\n' "$PROVIDERS_BLOCK" | sed -n '/^  SUB1:/,/^  SUB2:/{s/^    url: "\(.*\)"/\1/p}')
  url_hash=$(printf '%s' "$sub1_url" | sha256sum | cut -c1-12)
  provider_key=$(printf '%s' SUB1 | od -An -tx1 | tr -d ' \n')
  LASTGOOD_FILE="/work/etc/mihomo/.subpolicy/lastgood/$provider_key-$url_hash.yaml"
  printf 'retained-good-A\n' > "$LASTGOOD_FILE"
  cache_path="/work/etc/mihomo/proxies/$(printf '%s' "$sub1_url" | md5sum | cut -d' ' -f1)"
  cat > "$cache_path" <<'CACHE'
proxies:
  - {name: Probe-One, type: vless}
rules:
  - DOMAIN,probe.test,REJECT
  - MATCH,DIRECT
CACHE
  rm -f /t-calls
  export WORKDIR=/work/etc/mihomo CONFIG=default_config.yaml IMPORT_RULES=1
  bash /repo/entrypoint.sh > /boot.log 2>&1 || return $?
  return 0
}

rm -f /reject-test
rc=0; boot_previous || rc=$?
[ "$rc" = "0" ] || fail "healthy import boot must not exit (rc=$rc)"
CONFIG_OUT=/work/etc/mihomo/default_config.yaml
grep -q 'MATCH,ROUTING' "$CONFIG_OUT" \
  || fail "healthy import boot must generate the dispatcher config"
[ "$(wc -l < /t-calls)" = "2" ] \
  || fail "healthy import boot must validate helper-composed and final configs (t-calls=$(wc -l < /t-calls))"
[ ! -e "$CONFIG_OUT.subpolicy-prev" ] \
  || fail "healthy boot must clean its pre-write copy"
# deferred retention: the plan exists, but last-good is still the previous
# boot's content because the core API has not answered in this probe
[ -f /work/etc/mihomo/.subpolicy/retention-plan.json ] \
  || { ls -la /work/etc/mihomo/.subpolicy /work/etc/mihomo/proxies 2>&1; cat /boot.log; fail "healthy boot must persist the deferred retention plan"; }
cmp "$LASTGOOD_FILE" <(printf 'retained-good-A\n') \
  || fail "healthy boot must not advance last-good before controller activation"
echo "ok: final config validation on the healthy import path (plan deferred, last-good untouched)"

touch /reject-test
rc=0; boot_previous || rc=$?
[ "$rc" = "0" ] || fail "validation failure with a previous config must restore, not exit (rc=$rc)"
cmp /previous-sentinel "$CONFIG_OUT" \
  || fail "validation failure must restore the previous config bytes"
cmp "$LASTGOOD_FILE" <(printf 'retained-good-A\n') \
  || fail "final-validation rejection must leave the previous last-good untouched"
[ ! -e /work/etc/mihomo/.subpolicy/retention-plan.json ] \
  || fail "final-validation rejection must discard the deferred retention plan"
grep -q "generated config rejected by 'mihomo -t'" /boot.log \
  || fail "validation failure must be loud"
grep -q 'previous config restored' /boot.log \
  || fail "restoring the previous config must be loud"
[ ! -e "$CONFIG_OUT.subpolicy-prev" ] \
  || fail "restore must consume the pre-write copy"
echo "ok: validation failure restores config and leaves last-good untouched (plan discarded)"

rm -rf /work && mkdir -p /work/etc/mihomo
rm -f /t-calls
export WORKDIR=/work/etc/mihomo CONFIG=default_config.yaml IMPORT_RULES=1 SUBPOLICY_MASK_MODE=real
rc=0; bash /repo/entrypoint.sh > /boot.log 2>&1 || rc=$?
[ "$rc" != "0" ] || fail "validation failure without a previous config must exit 1"
grep -q 'no previous config exists to restore' /boot.log \
  || fail "missing-previous exit path must be loud"
[ ! -f /work/etc/mihomo/default_config.yaml ] \
  || fail "an invalid generated config must not be left behind for exec"
echo "ok: validation failure without any previous config exits 1 instead of exec'ing it"
rm -f /reject-test

# F3: helper exit 0 with an emptied block -> entrypoint substitutes the
# default block and must remove the plan before the watcher starts. A fake
# /version answer plus a real watcher and no caches makes any leftover plan
# the only possible writer of last-good.
start_fake_api() {
  command -v nc >/dev/null 2>&1 || fail "busybox nc missing for the fake API"
  (
    while :; do
      printf 'HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}' |
        nc -l -p "${UI_PORT:-9090}" >/dev/null 2>&1 || sleep 0.1
    done
  ) &
  API_PID=$!
}
start_fake_api
sleep 0.3
rc=0; boot_previous f3 || rc=$?
sleep 4
kill "$API_PID" 2>/dev/null
wait "$API_PID" 2>/dev/null
[ "$rc" = "0" ] || fail "F3 boot must not exit (rc=$rc)"
[ -f /watch-ran ] || fail "F3: watcher did not start"
[ ! -e /plan-at-watch ] || { ls -la /work/etc/mihomo/.subpolicy; grep -n 'retention plan' /boot.log; fail "F3: retention plan still present when the watcher started"; }
[ ! -e /work/etc/mihomo/.subpolicy/retention-plan.json ] \
  || fail "F3: default-block substitution must remove the retention plan"
cmp "$LASTGOOD_FILE" <(printf 'retained-good-A\n') \
  || fail "F3: no last-good may be committed for a default-block config"
grep -q 'discarded the deferred retention plan because no policy block was activated' /boot.log \
  || fail "F3: plan discard must be logged"
echo "ok: default-block substitution discards the plan; watcher/API cannot commit it"

# F2: a template with hardcoded HTTP providers and an empty PROVIDERS_BLOCK
# must still start the watcher (the build branch already supports it).
rm -rf /work && mkdir -p /work/etc/mihomo/template
cat > /work/etc/mihomo/template/hardcoded.yaml <<'HARDCODED'
proxy-providers:
  HC:
    type: http
    url: "https://hardcoded.example.com/sub"
    interval: 3600
proxy-groups:
  - name: SELECTOR
    type: select
    proxies: [DIRECT]
$SUBPOLICY_GROUPS

$SUBPOLICY_BLOCK
HARDCODED
unset SUB1 SUB2
export WORKDIR=/work/etc/mihomo CONFIG=hardcoded.yaml IMPORT_RULES=1 SUBPOLICY_MASK_MODE=real
export PROVIDERS_BLOCK="" PROVIDERS_LIST=""
rm -f /watch-ran /plan-at-watch
rc=0; bash /repo/entrypoint.sh > /boot.log 2>&1 || rc=$?
[ "$rc" = "0" ] || fail "F2 hardcoded-provider boot exited $rc"
[ -f /watch-ran ] || { cat /boot.log; fail "F2: watcher did not start for a hardcoded-provider template"; }
echo "ok: hardcoded-provider template starts the watcher with empty PROVIDERS_BLOCK"

# IMPORT_RULES=1 with a user-defined config file: the user's own rules stand
# byte-identical, the skip is loud and distinct, no subpolicy runs at all
rm -rf /work && mkdir -p /work/etc/mihomo
cat > /work/etc/mihomo/my-config.yaml <<'USERCFG'
mixed-port: 1080
proxies:
  - name: USER-ONE
    type: socks5
    server: 127.0.0.1
    port: 1081
rules:
  - DOMAIN,user.test,USER-ONE
  - MATCH,DIRECT
USERCFG
cp /work/etc/mihomo/my-config.yaml /work/etc/mihomo/my-config.orig
rm -f /wrapper-ran
export WORKDIR=/work/etc/mihomo CONFIG=my-config.yaml IMPORT_RULES=1 SUBPOLICY_MASK_MODE=real
bash /repo/entrypoint.sh > /boot.log 2>&1
[ "$?" = "0" ] || fail "user-file boot must not exit nonzero"
[ "$(grep -c 'config file is user-defined' /boot.log)" = "1" ] \
  || fail "user-file boot must log its skip reason exactly once"
[ "$(grep -c 'template defines no' /boot.log)" = "0" ] \
  || fail "user-file boot must use the user-file message only"
[ "$(grep -c 'import skipped' /boot.log)" = "1" ] \
  || fail "user-file boot must log exactly one subpolicy line"
[ ! -e /wrapper-ran ] || fail "user-file boot must not run subpolicy (build or watch)"
cmp /work/etc/mihomo/my-config.yaml /work/etc/mihomo/my-config.orig \
  || fail "user-file boot must not modify the user config"
grep -q 'DOMAIN,user.test,USER-ONE' /work/etc/mihomo/my-config.yaml \
  || fail "user-file boot must keep the user rules in place"
echo "ok: user config file governs (loud distinct skip, file untouched, no subpolicy runs)"
PROBE
    docker run --rm \
      -v "$REPO:/repo:ro" \
      -v "$WORK/subpolicy-static:/subpolicy-real:ro" \
      -v "$WORK/boot.env:/container-env:ro" \
      -v "$WORK/boot-guard-probe.sh:/probe.sh:ro" \
      "$PROBE_IMG" sh /probe.sh \
      || { echo "FAIL: in-container boot-guard probe failed"; exit 1; }
  fi
else
  echo "SKIP: Docker unavailable; enabled-gate boot-guard probes not run"
fi

# ---------------------------------------------------------------------------
# 6. validation with the real Mihomo binary when available
# ---------------------------------------------------------------------------
if [[ -n "$MIHOMO_BIN" ]] && command -v "$MIHOMO_BIN" >/dev/null 2>&1; then
  "$MIHOMO_BIN" -t -d "$WORKDIR" -f "$SHAPE_B_CFG" >/dev/null
  echo "ok: mihomo -t accepted the Shape B config"
  "$MIHOMO_BIN" -t -d "$WORKDIR" -f "$WORK/empty-fallback.yaml" >/dev/null
  echo "ok: mihomo -t accepted the empty-fallback COMPATIBLE config"
fi

echo "PASS test/config-generation.sh"
