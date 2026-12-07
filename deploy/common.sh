#!/usr/bin/env bash
# Общие функции для start.sh, stop.sh и status.sh (подключается через source, сам не запускается).
#
# Переменные окружения:
#   PHOTOSTORE_SERVICE  имя службы systemd              (по умолчанию photostore)
#   PHOTOSTORE_CONFIG   путь к config.ini                (по умолчанию - из ключа -config в ExecStart службы,
#                                                         а если его там нет, /etc/photostore/config.ini)
#   PHOTOSTORE_URL      адрес API для проверки /health  (по умолчанию из [server] host и port в config.ini)

SERVICE="${PHOTOSTORE_SERVICE:-photostore}"

# Путь из ключа -config в ExecStart= службы: скрипты должны читать тот же конфиг, что и сервер.
# systemctl show печатает ExecStart как "{ path=... ; argv[]=/opt/photostore/api-server -config /etc/... ; ... }".
config_from_unit() {
    local line argv i
    local -a args
    line="$(systemctl show -p ExecStart --value "$SERVICE" 2>/dev/null)" || return 1
    case "$line" in *"argv[]="*) ;; *) return 1 ;; esac
    argv="${line#*"argv[]="}"
    argv="${argv%% ;*}"
    read -r -a args <<<"$argv"
    for i in "${!args[@]}"; do
        case "${args[$i]}" in
            -config | --config)
                if [ -n "${args[$((i + 1))]:-}" ]; then
                    echo "${args[$((i + 1))]}"
                    return 0
                fi
                ;;
            -config=* | --config=*)
                echo "${args[$i]#*=}"
                return 0
                ;;
        esac
    done
    return 1
}

CONFIG="${PHOTOSTORE_CONFIG:-$(config_from_unit || echo /etc/photostore/config.ini)}"

# Запуск и останов службы требуют root; под обычным пользователем команда идёт через sudo.
ctl() {
    if [ "$(id -u)" -eq 0 ]; then
        systemctl "$@"
    else
        sudo systemctl "$@"
    fi
}

# Значение ключа из секции ini-файла - так же, как его читает сервер (gopkg.in/ini.v1): BOM в начале файла
# (Блокнот Windows), CRLF, разделитель "=" или ":", значение в кавычках, регистр имён не важен.
# Комментарии - только отдельной строкой. Работает в mawk (Debian/Ubuntu), gawk и busybox awk.
ini_value() { # секция ключ
    [ -r "$CONFIG" ] || return 1
    awk -v want_section="$1" -v want_key="$2" '
        NR == 1 { sub(/^\357\273\277/, "") }
        { sub(/\r$/, "") }
        /^[ \t]*[;#]/ { next }
        /^[ \t]*\[/ {
            section = tolower($0); gsub(/[ \t]/, "", section)
            sub(/^\[/, "", section); sub(/\].*$/, "", section)
            next
        }
        section == want_section {
            d = index($0, "="); c = index($0, ":")
            if (c && (!d || c < d)) d = c
            if (!d) next
            key = tolower(substr($0, 1, d - 1)); gsub(/[ \t]/, "", key)
            if (key != want_key) next
            value = substr($0, d + 1); sub(/^[ \t]+/, "", value); sub(/[ \t]+$/, "", value)
            if (length(value) >= 2 && (value ~ /^".*"$/ || value ~ /^\047.*\047$/))
                value = substr(value, 2, length(value) - 2)
            found = value
        }
        END { if (found != "") print found; else exit 1 }
    ' "$CONFIG"
}

# Адрес API без завершающего слэша.
base_url() {
    if [ -n "${PHOTOSTORE_URL:-}" ]; then
        echo "${PHOTOSTORE_URL%/}"
        return
    fi
    local host port
    host="$(ini_value server host || true)"
    port="$(ini_value server port || true)"
    case "$host" in
        "" | 0.0.0.0 | "::") host="127.0.0.1" ;;
    esac
    case "$host" in
        *:*) host="[$host]" ;; # IPv6
    esac
    echo "http://${host}:${port:-8000}"
}

# Откуда взят адрес base_url - для вывода в start.sh и status.sh, чтобы ошибка в конфиге была видна сразу.
url_source() {
    if [ -n "${PHOTOSTORE_URL:-}" ]; then
        echo "из PHOTOSTORE_URL"
        return
    fi
    if [ ! -r "$CONFIG" ]; then
        echo "ВНИМАНИЕ: $CONFIG не читается, адрес по умолчанию; задайте PHOTOSTORE_CONFIG или PHOTOSTORE_URL"
        return
    fi
    local host port note
    host="$(ini_value server host || true)"
    port="$(ini_value server port || true)"
    note="из $CONFIG"
    [ -n "$port" ] || note="$note, port не задан - 8000"
    case "$host" in
        "") note="$note, host не задан - 127.0.0.1" ;;
        0.0.0.0 | "::") note="$note, host = $host (все интерфейсы) - проверка через 127.0.0.1" ;;
    esac
    echo "$note"
}

# Ответ /health (одной строкой) или ненулевой код, если API не отвечает.
health() {
    curl -fsS --max-time 3 "$(base_url)/health" 2>/dev/null
}

# Ждёт, пока API ответит на /health: wait_health <секунд>. Прекращает ждать, если служба упала.
wait_health() {
    local deadline=$((SECONDS + $1))
    while [ "$SECONDS" -lt "$deadline" ]; do
        if health >/dev/null; then
            return 0
        fi
        if [ "$(systemctl is-failed "$SERVICE" 2>/dev/null || true)" = "failed" ]; then
            return 1
        fi
        sleep 1
    done
    return 1
}

# Последние строки журнала службы: recent_log [число строк].
recent_log() {
    journalctl -u "$SERVICE" -n "${1:-15}" --no-pager 2>&1 || true
}
