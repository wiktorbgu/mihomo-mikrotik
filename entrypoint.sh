#!/bin/sh
# Минимальная задержка в секундах до запуска mihomo, можно передать через ENV
STARTUP_MIN_TIME="${STARTUP_MIN_TIME:-1}"
read -r START_TIME _ < /proc/uptime

# Подключение общих функций
. /entrypoint.d/000-common.envsh
. /entrypoint.d/020-awg-parser.envsh
. /entrypoint.d/030-nft-tproxy.envsh

#
AWG_DIR="$WORKDIR/awg"
TEMPLATE_DIR="$WORKDIR/template"
USER_SH_DIR="$WORKDIR/user_sh"
USER_PROXIES_DIR="$WORKDIR/user_proxies"
mkdir -p "$AWG_DIR" "$TEMPLATE_DIR" "$USER_SH_DIR" "$USER_PROXIES_DIR"
DEFAULT_CONFIG_FILE="/etc/mihomo_preset/template/default_config.yaml"
TEMPLATE_FILE="$TEMPLATE_DIR/$CONFIG"
BACKUP_PATH="$TEMPLATE_DIR/default_config_old.yaml"

# Если не указано имя кастомного конфига, используем и актуализируем default
if [ "$CONFIG" = "default_config.yaml" ]; then
  if [ -f "$TEMPLATE_FILE" ]; then
    if ! diff -q "$DEFAULT_CONFIG_FILE" "$TEMPLATE_FILE" >/dev/null; then
      mv "$TEMPLATE_FILE" "$BACKUP_PATH"
      cp "$DEFAULT_CONFIG_FILE" "$TEMPLATE_FILE"
    fi
  else
    cp "$DEFAULT_CONFIG_FILE" "$TEMPLATE_FILE"
  fi
  CONFIG_FILE=$TEMPLATE_FILE
else
  if [ -f "$TEMPLATE_FILE" ]; then
    # есть заданный шаблон — используем его
    CONFIG_FILE="$TEMPLATE_FILE"
  elif [ -f "$WORKDIR/$CONFIG" ]; then
    # шаблона нет, но есть кастомный конфиг
    CONFIG_FILE="$WORKDIR/$CONFIG"
    ENVSUBST=0
  else
    # нет ни шаблона, ни кастомного конфига
    log "ERROR: Config not found! Checked: $TEMPLATE_FILE and $WORKDIR/$CONFIG. Check container mounts/volume paths."
    exit 1
  fi
fi

lsmod | grep -q '^nf_tables' && NFT_CORE=1 || NFT_CORE=0

# Настройка бэкэнда netfilter на alpine os
sh /entrypoint.d/001-netfilter-backend-alpine.sh || exit 1
# Настройка системных правил маршрутизации
sh /entrypoint.d/002-system-ip-rules.sh || exit 1

# настроить маскарад
if [ "${IPTABLES:-0}" -eq 0 ] && [ $NFT_CORE -eq 1 ]; then
  nft add table ip nat
  nft add chain ip nat postrouting { type nat hook postrouting priority srcnat \; }
  nft add rule ip nat postrouting meta oiftype ether ip daddr != { 127.0.0.0/8, 169.254.0.0/16, 224.0.0.0/4, 255.255.255.255} masquerade
fi

# network
FIRST_IFACE=$(ip -o link show | awk -F': ' '/link\/ether/ {print $2; exit}' | cut -d@ -f1)
OTHER_IFACES=$(ip -o link show | awk -F': ' '/link\/ether/ {print $2}' | cut -d@ -f1)
GATEWAY=$(ip route | awk -v iface="$FIRST_IFACE" '$1=="default" && $0~iface {print $3; exit}')
LOCAL_IPS=$(
  ip -4 -o addr show scope global \
  | awk '
      NR==FNR && /link\/ether/ {
          sub(/@.*/, "", $2)
          iface[$2]=1
          next
      }
      $2 in iface {
          split($4,a,"/")
          print a[1]
      }
    ' <(ip -o link show) - \
  | paste -sd, -
)

# Миграция шаблонов со старыми ссылками на провайдеры с защитой от дубликатов
if [ "${ENVSUBST:-1}" -eq 1 ]; then
    sh /entrypoint.d/010-migrate-config.sh "$CONFIG_FILE" || exit 1
fi

# смена веб панели при замене ссылки на её загрузку
UI_URL_CHECK="$WORKDIR/.ui_url"
LAST_UI_URL=$(cat "$UI_URL_CHECK" 2>/dev/null)
if [[ "$EXTERNAL_UI_URL" != "$LAST_UI_URL" ]]; then
  [ -z "$EXTERNAL_UI_PATH" ] || rm -rf "$WORKDIR/$EXTERNAL_UI_PATH"
  echo "$EXTERNAL_UI_URL" > "$UI_URL_CHECK"
fi

# генерируем hwid для серверов и подписок с ограничениями по устройствам
HWID_STORE="$WORKDIR/.hwid"
if [ ! -f "$HWID_STORE" ]; then
  cat /proc/sys/kernel/random/uuid | tr -d '-' > "$HWID_STORE"
fi
HWID="${HWID:-$(cat "$HWID_STORE")}"

DNS_NAMESERVER=$(format_yaml_list "${DNS_NAMESERVER:-}" 4)
DNS_DEFAULT_NAMESERVER=$(format_yaml_list "${DNS_DEFAULT_NAMESERVER:-}" 4)
DNS_PROXY_SERVER_NAMESERVER=$(format_yaml_list "${DNS_PROXY_SERVER_NAMESERVER:-}" 4)
DNS_FAKE_IP_FILTER=$(format_yaml_list "${DNS_FAKE_IP_FILTER:-}" 4)

export DNS_NAMESERVER
export DNS_DEFAULT_NAMESERVER
export DNS_PROXY_SERVER_NAMESERVER
export DNS_FAKE_IP_FILTER

PROVIDERS_BLOCK=""
PROVIDERS_LIST=""

### SRV
# Mihomo разбирает обычные proxy URI из file-provider.
# Содержимое собираем в памяти и записываем srv.yaml только при изменении.
srv_file="$WORKDIR/srv.yaml"
SRV_CONTENT=""
while IFS='=' read -r name value; do
    case "$name" in
        SRV[0-9]*)
            # HTTP(S) подписки и deeplink-форматы hpwnr направляем в HTTPVehicle Mihomo
            # Mihomo сам вызовет hpwnr для happ/v2raytun/incy, а обычные proxy URI
            # оставляем в локальном file-provider без передачи внешней программе.
            srv_scheme=$(printf '%s' "$value" | sed 's/:.*//' | tr '[:upper:]' '[:lower:]')
            case "$srv_scheme" in
                http|https|happ|v2raytun|incy)
                    add_provider "$name" "http" "$value"
                    ;;
                *)
                    # Собираем содержимое провайдера в памяти, не записывая файл для каждой URI.
                    SRV_CONTENT="${SRV_CONTENT}${SRV_CONTENT:+
}#== $name ==
$value"
                    ;;
            esac
            ;;
    esac
done <<EOF
$(env)
EOF
# Записываем файл провайдера только если его содержимое изменилось.
if [ -n "$SRV_CONTENT" ]; then
    if [ -f "$srv_file" ] && printf '%s\n' "$SRV_CONTENT" | cmp -s "$srv_file" -; then
        touch "$srv_file"
    else
        printf '%s\n' "$SRV_CONTENT" > "$srv_file"
    fi
    add_provider "SRV" "file" "$srv_file"
elif [ -f "$srv_file" ] && grep -qE '^#== SRV[0-9]+' "$srv_file"; then
    # Удаляем ранее созданный этим скриптом файл, если URI-провайдеров больше нет.
    rm -f "$srv_file"
fi

### AWG
# AWG-прокси добавляем напрямую в inline-provider, без создания awg.yaml.
rm -f "$WORKDIR/awg.yaml"
AWG_PROXIES=""
for conf in "$AWG_DIR"/*.conf; do
    [ -f "$conf" ] || continue
    log "Adding WG/AWG config: $conf"
    AWG_PROXIES="${AWG_PROXIES}${AWG_PROXIES:+
}$(parse_awg_config "$conf" | sed 's/^  //')"
done
if [ -n "$AWG_PROXIES" ]; then
    add_provider "AWG" "inline" "$AWG_PROXIES"
fi

### SUB
while IFS='=' read -r name value; do
    case "$name" in
        SUB[0-9]*)
            add_provider "$name" "http" "$value"
            ;;
    esac
done <<EOF
$(env)
EOF

### USER PROXIES
# Обычные файлы остаются file-provider. В root proxies переносим только
# файлы с dialer-proxy и файлы, содержащие прокси из их зависимостей.
USER_PROXY_PROMOTED=""
PROXIES_BLOCK=""

# Сначала находим файлы, в которых задан dialer-proxy.
for USER_PROXY_FILE in "$USER_PROXIES_DIR"/*.yaml "$USER_PROXIES_DIR"/*.yml; do
    [ -f "$USER_PROXY_FILE" ] || continue
    log "Adding user proxy config: $USER_PROXY_FILE"
    USER_PROXY_SCAN=$(scan_user_proxy_file "$USER_PROXY_FILE") || {
        log "ERROR: Cannot read user proxy file: $USER_PROXY_FILE"
        exit 1
    }
    if printf '%s\n' "$USER_PROXY_SCAN" | grep -q '^D[[:space:]]'; then
        USER_PROXY_PROMOTED="${USER_PROXY_PROMOTED}${USER_PROXY_FILE}
"
    fi
done

# Добавляем только файлы, в которых найдены цели dialer-proxy.
# Повторяем проход, чтобы учесть цепочки зависимостей любой длины.
while :; do
    USER_PROXY_CHANGED=0
    while IFS= read -r USER_PROXY_FILE; do
        [ -f "$USER_PROXY_FILE" ] || continue
        USER_PROXY_SCAN=$(scan_user_proxy_file "$USER_PROXY_FILE") || {
            log "ERROR: Cannot read user proxy file: $USER_PROXY_FILE"
            exit 1
        }
        while IFS= read -r USER_PROXY_TARGET; do
            [ -n "$USER_PROXY_TARGET" ] || continue
            for USER_PROXY_CANDIDATE in "$USER_PROXIES_DIR"/*.yaml "$USER_PROXIES_DIR"/*.yml; do
                [ -f "$USER_PROXY_CANDIDATE" ] || continue
                user_proxy_is_promoted "$USER_PROXY_CANDIDATE" && continue
                USER_PROXY_CANDIDATE_SCAN=$(scan_user_proxy_file "$USER_PROXY_CANDIDATE") || {
                    log "ERROR: Cannot read user proxy file: $USER_PROXY_CANDIDATE"
                    exit 1
                }
                if printf '%s\n' "$USER_PROXY_CANDIDATE_SCAN" | grep -Fqx -- "$(printf 'N\t%s' "$USER_PROXY_TARGET")"; then
                    USER_PROXY_PROMOTED="${USER_PROXY_PROMOTED}${USER_PROXY_CANDIDATE}
"
                    USER_PROXY_CHANGED=1
                    log "Adding referenced user proxy config to root proxies: $USER_PROXY_CANDIDATE (dialer-proxy target: $USER_PROXY_TARGET)"
                fi
            done
        done <<EOF
$(printf '%s\n' "$USER_PROXY_SCAN" | awk -F '\t' '$1 == "D" { sub(/^D\t/, ""); print }')
EOF
    done <<EOF
$USER_PROXY_PROMOTED
EOF
    [ "$USER_PROXY_CHANGED" -eq 1 ] || break
done

# В объединяемых файлах допускается только верхнеуровневая секция proxies:.
if [ -n "$USER_PROXY_PROMOTED" ]; then
    PROXIES_BLOCK=""
    while IFS= read -r USER_PROXY_FILE; do
        [ -f "$USER_PROXY_FILE" ] || continue
        USER_PROXY_ENTRIES=$(extract_user_proxy_entries "$USER_PROXY_FILE") || {
            log "ERROR: $USER_PROXY_FILE must contain only a top-level 'proxies:' section when dialer-proxy is used"
            exit 1
        }
        if [ -z "$(printf '%s' "$USER_PROXY_ENTRIES" | tr -d '[:space:]')" ]; then
            log "ERROR: No proxy entries found in $USER_PROXY_FILE"
            exit 1
        fi
        PROXIES_BLOCK="${PROXIES_BLOCK}${PROXIES_BLOCK:+
}${USER_PROXY_ENTRIES}"
        log "Merged user proxy config into root-level proxies (dialer-proxy dependency): $USER_PROXY_FILE"
    done <<EOF
$USER_PROXY_PROMOTED
EOF
fi

# Все файлы, не попавшие в root proxies, подключаем отдельными file-providers.
for USER_PROXY_FILE in "$USER_PROXIES_DIR"/*.yaml "$USER_PROXIES_DIR"/*.yml; do
    [ -f "$USER_PROXY_FILE" ] || continue
    user_proxy_is_promoted "$USER_PROXY_FILE" && continue

    USER_PROXY_BASE=$(basename "$USER_PROXY_FILE")
    USER_PROXY_BASE=${USER_PROXY_BASE%.*}
    USER_PROXY_BASE=$(printf '%s' "$USER_PROXY_BASE" | sed 's/[^a-zA-Z0-9_-]/_/g')
    [ -n "$USER_PROXY_BASE" ] || USER_PROXY_BASE=file

    USER_PROXY_NAME="USER_PROXY_${USER_PROXY_BASE}"
    USER_PROXY_SUFFIX=2
    while printf '%s' "$PROVIDERS_LIST" | grep -Fqx -- "      - $USER_PROXY_NAME"; do
        USER_PROXY_NAME="USER_PROXY_${USER_PROXY_BASE}_${USER_PROXY_SUFFIX}"
        USER_PROXY_SUFFIX=$((USER_PROXY_SUFFIX + 1))
    done

    add_provider "$USER_PROXY_NAME" "file" "$USER_PROXY_FILE"
done


### VETH
if [ -n "$OTHER_IFACES" ]; then
  # Для дополнительных VETH используем модель multi-WAN Mihomo:
  # отдельная таблица маршрутизации + fwmark, который выставляет сам direct proxy.
  # Это корректно работает для UDP при interface-name.
  TABLE_BASE=201
  i=0
  VETH_PROXIES=""
  IFACE_COUNT=$(echo "$OTHER_IFACES" | wc -w)

  # добавляем все остальные veth как прокси
  if [ "$IFACE_COUNT" -gt 1 ]; then
    for IFACE in $OTHER_IFACES; do
      [ "$IFACE" = "$FIRST_IFACE" ] && continue

      SRC_CIDR=$(ip route show dev "$IFACE" scope link | awk 'NR==1 {print $1}')
      SRC_IP=$(ip -o -4 addr show dev "$IFACE" | awk 'NR==1 {
          split($4,a,"/")
          print a[1]
      }')

      [ -z "$SRC_CIDR" ] && continue
      [ -z "$SRC_IP" ] && continue

      TABLE=$((TABLE_BASE + i))
      MARK=$TABLE
      RULE_PREF=$((150 + i))
      MARK_HEX=$(printf '0x%x' "$MARK")

      VETH_PROXIES="${VETH_PROXIES}${VETH_PROXIES:+
}- name: $IFACE
  type: direct
  ip-version: $IP_VERSION
  interface-name: $IFACE
  routing-mark: $MARK"

      # Policy routing по mark: именно эту схему использует Mihomo для multi-VETH.
      if ! ip rule show | grep -q "fwmark $MARK_HEX lookup $TABLE"; then
        ip rule add fwmark "$MARK" table "$TABLE" pref "$RULE_PREF"
      fi

      # В таблице обязательно должен быть connected route, иначе gateway может некорректно резолвиться/обрабатываться для отдельного policy table.
      ip route replace "$SRC_CIDR" dev "$IFACE" src "$SRC_IP" table "$TABLE"

      # задать шлюзом интерфейса VETH соседний контейнер в той же подсети, если задана переменная
      # нормализуем имя интерфейса и IP для поиска переменной
      SAFE_IFACE=$(echo "$IFACE" | tr '-' '_')
      SAFE_IP=$(echo "$SRC_IP" | tr '.' '_')
      VAR_GATEWAY_IP="GATEWAY_${SAFE_IP}"
      VAR_GATEWAY_IFACE="GATEWAY_${SAFE_IFACE}"
      # сначала проверяем gateway по IP
      if printenv "$VAR_GATEWAY_IP" >/dev/null; then GATEWAY_VETH=$(printenv "$VAR_GATEWAY_IP"); \
        # потом по интерфейсу
        elif printenv "$VAR_GATEWAY_IFACE" >/dev/null; then GATEWAY_VETH=$(printenv "$VAR_GATEWAY_IFACE"); \
        # fallback
        else GATEWAY_VETH="$GATEWAY"; \
      fi
      ip route replace default via "$GATEWAY_VETH" dev "$IFACE" table "$TABLE"

      i=$((i+1))
    done
    if [ -n "$VETH_PROXIES" ]; then
      add_provider "VETH" "inline" "$VETH_PROXIES"
    fi
  fi
fi

# если это шаблон, выполняем преднастройки
if [ "${ENVSUBST:-1}" -eq 1 ]; then
  # AUTO CONFIG tun-in
if grep -Eq '^[[:space:]]*\$TUN_IN_AUTOCONFIG' "$CONFIG_FILE"; then
  if [ "${TUN:-0}" -eq 1 ] || [ $NFT_CORE -eq 0 ]; then
  TUN_IN_AUTOCONFIG=$(cat <<EOF
  - name: tun-in
    type: tun
    stack: $TUN_STACK
    auto-detect-interface: $TUN_AUTO_DETECT_INTERFACE
    auto-route: $TUN_AUTO_ROUTE
    auto-redirect: $TUN_AUTO_REDIRECT
    inet4-address:
    - $TUN_INET4_ADDRESS
    inet6-address:
    - $TUN_INET6_ADDRESS
    dns-hijack:
    - any:53
    - tcp://any:53
    udp-timeout: 300
    disable-icmp-forwarding: $TUN_DISABLE_ICMP_FORWARDING
EOF
)  
else
  nft_rules
  TUN_IN_AUTOCONFIG=$(cat <<EOF
  - name: tun-in
    type: tproxy
    port: $TPROXY_PORT
    udp: true
EOF
)
fi
export TUN_IN_AUTOCONFIG
fi
# конец проверки шаблона
fi

# пользовательские sh-скрипты подключаются (source) и выполняются в текущем shell-процессе с общим окружением
for script in "$USER_SH_DIR"/*.sh; do
  [ -f "$script" ] || continue
  log "Running user scripts: $script"
  . "$script"
done

# экспортируем переменные заданные текущим скриптом для использования в шаблонах конфигурации mihomo
export PROXIES_BLOCK
export PROVIDERS_BLOCK
export PROVIDERS_LIST
export HWID

# Перезаписываем конфиг только при изменении его содержимого
# Если содержимое не изменилось, обновляем только дату изменения файла
if [ "${ENVSUBST:-1}" -eq 1 ]; then
  CONFIG_OUTPUT="$WORKDIR/$CONFIG"
  if [ -f "$CONFIG_OUTPUT" ] && envsubst < "$TEMPLATE_FILE" | cmp -s "$CONFIG_OUTPUT" -; then
    touch "$CONFIG_OUTPUT"
  else
    envsubst < "$TEMPLATE_FILE" > "$CONFIG_OUTPUT"
  fi
fi

CMD_MIHOMO="${@:-"-d $WORKDIR -f $WORKDIR/$CONFIG"}"
# print version mihomo to log
log "$(mihomo -v)"

# Если entrypoint выполнялся меньше заданного времени, дожидаемся его окончания
WAIT_TIME=$(awk -v start="$START_TIME" -v min="$STARTUP_MIN_TIME" '{
    remaining = min - ($1 - start)
    if (remaining > 0)
        printf "%.2f", int(remaining * 100 + 0.999) / 100
}' /proc/uptime)

if [ -n "$WAIT_TIME" ]; then
    log "Waiting ${WAIT_TIME}s before starting Mihomo"
    sleep "$WAIT_TIME"
fi

exec mihomo $CMD_MIHOMO || exit 1
