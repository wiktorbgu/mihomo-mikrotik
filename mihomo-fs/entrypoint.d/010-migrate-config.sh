#!/bin/sh
# Миграция устаревших ссылок на провайдеры внутри proxy-groups.
# Поддерживаемые варианты:
#   use: *providers-list
#   use: *providers_list
#   use: $PROVIDERS_LIST
#   use:\n    $PROVIDERS_LIST
# Существующие ключи include-all сохраняются; дубликаты удаляются в пределах каждой группы.

# Единая миграция конфигурации:
# 1. Замена устаревших ссылок на список провайдеров внутри proxy-groups.
# 2. Добавление корневой секции proxies, если её ещё нет.

# Подключаем общий логгер.
COMMON_LOGGER="/entrypoint.d/000-common.envsh"
if [ ! -r "$COMMON_LOGGER" ]; then
    printf '%s\n' "ERROR: Common logger not found: $COMMON_LOGGER" >&2
    exit 1
fi
. "$COMMON_LOGGER" || exit 1

CONFIG_FILE=${1:-}

if [ -z "$CONFIG_FILE" ] || [ ! -f "$CONFIG_FILE" ] || [ ! -r "$CONFIG_FILE" ]; then
    log "ERROR: Config file not found or unreadable: ${CONFIG_FILE:-<empty>}"
    exit 2
fi

# Программа миграции устаревших ссылок на провайдеры.
AWK_PROGRAM='
function emit(line) {
    if (mode != "check") print line
}

function is_legacy_single(line) {
    return line ~ /^[[:space:]]*use:[[:space:]]*(\$PROVIDERS_LIST|\*providers[-_]list)([[:space:]]+#.*)?[[:space:]]*$/
}

function is_legacy_pair(i) {
    return b[i] ~ /^[[:space:]]*use:[[:space:]]*(#.*)?[[:space:]]*$/ &&
           i < n &&
           b[i+1] ~ /^[[:space:]]*\$PROVIDERS_LIST([[:space:]]+#.*)?[[:space:]]*$/
}

function flush(    i, line, include_count, has_legacy, emitted_include, legacy, pair) {
    include_count = 0
    has_legacy = 0
    emitted_include = 0

    for (i = 1; i <= n; i++) {
        if (b[i] ~ /^[[:space:]]*include-all:[[:space:]]*/) include_count++
        if (is_legacy_single(b[i]) || is_legacy_pair(i)) has_legacy = 1
    }

    if (has_legacy || include_count > 1) changed = 1

    if (mode == "check") {
        delete b
        n = 0
        return
    }

    for (i = 1; i <= n; i++) {
        line = b[i]

        if (line ~ /^[[:space:]]*include-all:[[:space:]]*/) {
            if (!emitted_include) {
                if (has_legacy) sub(/include-all:.*/, "include-all: true", line)
                emit(line)
                emitted_include = 1
            }
            continue
        }

        legacy = is_legacy_single(line)
        pair = is_legacy_pair(i)

        if (legacy || pair) {
            if (include_count == 0 && !emitted_include) {
                sub(/use:.*/, "include-all: true", line)
                emit(line)
                emitted_include = 1
            }
            if (pair) i++
            continue
        }

        emit(line)
    }

    delete b
    n = 0
}

/^proxy-groups:[[:space:]]*(#.*)?$/ {
    in_groups = 1
    emit($0)
    next
}

in_groups && /^[^[:space:]#][^:]*:/ {
    if (n) flush()
    in_groups = 0
    emit($0)
    next
}

in_groups && /^  - name:/ {
    if (n) flush()
    b[++n] = $0
    next
}

in_groups && n {
    b[++n] = $0
    next
}

{ emit($0) }

END {
    if (n) flush()
    if (mode == "check") exit(changed ? 0 : 1)
}
'

# Проверяем обе миграции до создания временного файла.
awk -v mode=check "$AWK_PROGRAM" "$CONFIG_FILE" >/dev/null
PROVIDER_STATUS=$?

case "$PROVIDER_STATUS" in
    0|1) ;;
    *)
        log "ERROR: Cannot inspect provider references: $CONFIG_FILE"
        exit 1
        ;;
esac

grep -Eq '^proxies[[:space:]]*:' "$CONFIG_FILE"
PROXIES_STATUS=$?

case "$PROXIES_STATUS" in
    0|1) ;;
    *)
        log "ERROR: Cannot check proxies section: $CONFIG_FILE"
        exit 1
        ;;
esac

# Если обе миграции уже выполнены, исходный файл не трогаем.
if [ "$PROVIDER_STATUS" -eq 1 ] && [ "$PROXIES_STATUS" -eq 0 ]; then
    exit 0
fi

# Проверяем возможность записи только если требуется миграция.
CONFIG_DIR=$(dirname "$CONFIG_FILE")
WRITE_TEST="$CONFIG_DIR/.write-test.$$"

if ! (umask 077 && : > "$WRITE_TEST") 2>/dev/null; then
    log "WARNING: No write permission in config directory: $CONFIG_DIR. Migration skipped."
    exit 0
fi

rm -f "$WRITE_TEST"

# Создаём временные файлы рядом с конфигом и удаляем их при ошибке.
TMP_FILE="${CONFIG_FILE}.tmp.$$"
WORK_FILE="${CONFIG_FILE}.work.$$"
trap 'rm -f "$TMP_FILE" "$WORK_FILE"' 0
trap 'exit 1' HUP INT TERM

if ! cp -p "$CONFIG_FILE" "$TMP_FILE"; then
    log "ERROR: Cannot create temporary config: $TMP_FILE"
    exit 1
fi

# Выполняем миграцию ссылок на провайдеры, если она необходима.
if [ "$PROVIDER_STATUS" -eq 0 ]; then
    if ! awk -v mode=write "$AWK_PROGRAM" "$TMP_FILE" > "$WORK_FILE"; then
        log "ERROR: Provider migration failed: $CONFIG_FILE"
        exit 1
    fi
    if ! mv -f "$WORK_FILE" "$TMP_FILE"; then
        log "ERROR: Cannot prepare provider migration: $CONFIG_FILE"
        exit 1
    fi
    log "INFO: Provider references migrated"
fi

# Добавляем секцию proxies, только если её не было в исходном конфиге.
if [ "$PROXIES_STATUS" -eq 1 ]; then
    if ! awk '
        function add_proxies() {
            print "proxies:"
            print "$PROXIES_BLOCK"
            print ""
            inserted = 1
        }

        !inserted && (/^proxy-providers[[:space:]]*:/ || /^proxy-groups[[:space:]]*:/) {
            add_proxies()
        }

        { print }

        END {
            if (!inserted)
                add_proxies()
        }
    ' "$TMP_FILE" > "$WORK_FILE"; then
        log "ERROR: Failed to add proxies section: $CONFIG_FILE"
        exit 1
    fi

    if ! mv -f "$WORK_FILE" "$TMP_FILE"; then
        log "ERROR: Cannot prepare proxies migration: $CONFIG_FILE"
        exit 1
    fi
    log "INFO: Added root-level proxies section"
fi

# Заменяем исходный конфиг только после успешного выполнения всех миграций.
if ! mv -f "$TMP_FILE" "$CONFIG_FILE"; then
    log "ERROR: Cannot replace config file: $CONFIG_FILE"
    exit 1
fi

log "INFO: Config migrations completed: $CONFIG_FILE"
exit 0
