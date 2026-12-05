#!/usr/bin/env bash
# Установка и обновление службы photostore на сервере. Запускать под root из проекта после ./3_build-app.sh:
#
#   sudo ./deploy/install.sh [--no-start] [путь_к_бинарнику]
#
# Unit-файл /etc/systemd/system/photostore.service должен уже лежать на месте. Все пути (бинарник, конфиг,
# пользователь, папка данных) скрипт читает из него: ExecStart=, User=, Group=, StateDirectory=.
#
# Что делает (повторный запуск безопасен, им же обновляют службу после новой сборки):
#   1. создаёт системного пользователя и группу из User= (если их нет);
#   2. кладёт бинарник (по умолчанию <проект>/<имя из ExecStart>, т.е. api-server) и скрипты
#      start.sh, stop.sh, status.sh, common.sh рядом с ним;
#   3. если конфига нет - создаёт его из config.example.ini: хранилище в /var/lib/<StateDirectory>/store и
#      новый api_token; пароль БД нужно вписать самому. Готовый конфиг не меняет, только права
#      (root:<группа>, 0640);
#   4. daemon-reload, проверка unit-файла (systemd-analyze verify), enable (автозапуск);
#   5. запускает службу (или перезапускает, если она уже работает) и ждёт ответа /health.
#      Не запускает, если указан --no-start или в конфиге не заполнены пароль БД и api_token.
#
# Переменные окружения: UNIT_FILE (другой unit-файл), SKIP_VERIFY=1 (не вызывать systemd-analyze verify).
set -euo pipefail

DEPLOY_DIR="$(dirname "$(readlink -f "$0")")"
REPO_DIR="$(dirname "$DEPLOY_DIR")"
UNIT_FILE="${UNIT_FILE:-/etc/systemd/system/photostore.service}"

step() { echo; echo "==> $*"; }
warn() { echo "ВНИМАНИЕ: $*" >&2; }
die() { echo "ОШИБКА: $*" >&2; exit 1; }

START=1
SRC=""
for arg in "$@"; do
    case "$arg" in
        --no-start) START=0 ;;
        -h | --help) sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 0 ;;
        -*) die "неизвестный ключ $arg (см. --help)" ;;
        *) SRC="$arg" ;;
    esac
done

[ "$(id -u)" -eq 0 ] || die "запустите под root: sudo $0"
command -v systemctl >/dev/null || die "systemctl не найден: скрипт для серверов с systemd"
[ -f "$UNIT_FILE" ] || die "нет unit-файла $UNIT_FILE: скопируйте туда deploy/photostore.service"

# --- параметры из unit-файла
unit_value() { # ключ -> значение первой строки "ключ=..." (без комментариев)
    awk -v key="$1" '
        /^[ \t]*[#;]/ { next }
        index($0, "=") && substr($0, 1, index($0, "=") - 1) == key { print substr($0, index($0, "=") + 1); exit }
    ' "$UNIT_FILE"
}

exec_line="$(unit_value ExecStart)"
exec_line="${exec_line#[-@:+!]}" # префиксы systemd перед путём
read -r -a exec_args <<<"$exec_line"
BIN_DEST="${exec_args[0]:-}"
CONFIG_DEST=""
for i in "${!exec_args[@]}"; do
    if [ "${exec_args[$i]}" = "-config" ]; then
        CONFIG_DEST="${exec_args[$((i + 1))]:-}"
    fi
done
SVC_USER="$(unit_value User)"
SVC_GROUP="$(unit_value Group)"
SVC_GROUP="${SVC_GROUP:-$SVC_USER}"
read -r STATE_NAME _ <<<"$(unit_value StateDirectory)"

case "$BIN_DEST" in /*) ;; *) die "в $UNIT_FILE не найден абсолютный путь в ExecStart=" ;; esac
case "$CONFIG_DEST" in /*) ;; *) die "в ExecStart= нет ключа '-config /путь/к/config.ini'" ;; esac
[ -n "$SVC_USER" ] || die "в $UNIT_FILE нет User="
[ -n "$STATE_NAME" ] || die "в $UNIT_FILE нет StateDirectory= (там должна лежать папка данных)"

BIN_DIR="$(dirname "$BIN_DEST")"
CONFIG_DIR="$(dirname "$CONFIG_DEST")"
STORE_DIR="/var/lib/$STATE_NAME/store"
SERVICE="$(basename "$UNIT_FILE" .service)"
SRC="${SRC:-$REPO_DIR/$(basename "$BIN_DEST")}"

# Бинарник проверяем до любых изменений в системе. Заодно он даёт api_token для нового конфига.
[ -f "$SRC" ] || die "нет бинарника $SRC: сначала выполните ./3_build-app.sh (или укажите путь аргументом)"
TOKEN="$("$SRC" -gen-token)" || die "$SRC не запускается: собран не под эту систему?"

echo "Unit:      $UNIT_FILE"
echo "Бинарник:  $SRC -> $BIN_DEST"
echo "Конфиг:    $CONFIG_DEST"
echo "Служба:    $SERVICE, пользователь $SVC_USER:$SVC_GROUP, данные /var/lib/$STATE_NAME"

# общие функции (ini_value, wait_health, recent_log) работают с тем же конфигом и службой
export PHOTOSTORE_CONFIG="$CONFIG_DEST" PHOTOSTORE_SERVICE="$SERVICE"
# shellcheck source=common.sh
. "$DEPLOY_DIR/common.sh"

# --- 1. пользователь
step "Пользователь $SVC_USER"
if getent group "$SVC_GROUP" >/dev/null; then
    echo "группа $SVC_GROUP уже есть"
else
    groupadd --system "$SVC_GROUP"
    echo "группа $SVC_GROUP создана"
fi
if id -u "$SVC_USER" >/dev/null 2>&1; then
    echo "пользователь $SVC_USER уже есть"
else
    useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin --gid "$SVC_GROUP" "$SVC_USER"
    echo "пользователь $SVC_USER создан"
fi

# --- 2. бинарник и скрипты
step "Бинарник и скрипты в $BIN_DIR"
install -d -m 0755 "$BIN_DIR"
# сначала рядом, потом rename: работающий бинарник перезаписать нельзя ("Text file busy"), а rename можно
install -m 0755 "$SRC" "$BIN_DEST.new"
mv -f "$BIN_DEST.new" "$BIN_DEST"
for f in start.sh stop.sh status.sh common.sh; do
    install -m 0755 "$DEPLOY_DIR/$f" "$BIN_DIR/$f"
done
echo "установлено: $BIN_DEST, start.sh, stop.sh, status.sh, common.sh"

# --- 3. конфиг
step "Конфиг $CONFIG_DEST"
install -d -o root -g "$SVC_GROUP" -m 0750 "$CONFIG_DIR"
CONFIG_NEW=0
if [ -e "$CONFIG_DEST" ]; then
    echo "конфиг уже есть, содержимое не меняю"
else
    [ -f "$REPO_DIR/config.example.ini" ] || die "нет $REPO_DIR/config.example.ini для создания конфига"
    (
        umask 077
        sed -e "s|^api_token =.*|api_token = $TOKEN|" \
            -e "s|^dir = store\$|dir = $STORE_DIR|" \
            "$REPO_DIR/config.example.ini" >"$CONFIG_DEST"
    )
    grep -q "^api_token = $TOKEN\$" "$CONFIG_DEST" || die "не удалось вписать api_token в $CONFIG_DEST"
    grep -q "^dir = $STORE_DIR\$" "$CONFIG_DEST" || die "не удалось вписать [store] dir в $CONFIG_DEST"
    CONFIG_NEW=1
    echo "создан из config.example.ini: api_token сгенерирован, [store] dir = $STORE_DIR"
fi
chown "root:$SVC_GROUP" "$CONFIG_DEST"
chmod 0640 "$CONFIG_DEST"

READY=1
store_dir="$(ini_value store dir || true)"
case "$store_dir" in
    "/var/lib/$STATE_NAME" | "/var/lib/$STATE_NAME"/*) ;;
    *) warn "[store] dir = '${store_dir:-<не задан>}': служба может писать только в /var/lib/$STATE_NAME (ProtectSystem=strict)" ;;
esac
if [ -z "$(ini_value server api_token || true)" ]; then
    warn "в конфиге не задан [server] api_token (сгенерировать: $BIN_DEST -gen-token)"
    READY=0
fi
if [ -z "$(ini_value database dsn || true)" ] && [ -z "$(ini_value database password || true)" ]; then
    warn "в конфиге не заполнен [database] password (или dsn)"
    READY=0
fi

# --- 4. systemd
step "systemd"
systemctl daemon-reload
if [ "${SKIP_VERIFY:-0}" != 1 ] && command -v systemd-analyze >/dev/null; then
    systemd-analyze verify "$UNIT_FILE" || die "unit-файл не прошёл systemd-analyze verify (вывод выше); если это ложное срабатывание: SKIP_VERIFY=1"
    echo "unit-файл проверен: systemd-analyze verify без замечаний"
fi
systemctl enable "$SERVICE" 2>&1 | sed 's/^/  /'

# --- 5. запуск
step "Запуск"
if [ "$START" -ne 1 ]; then
    echo "указан --no-start: службу не запускаю (запуск: $BIN_DIR/start.sh)"
elif [ "$READY" -ne 1 ]; then
    echo "конфиг не готов (см. ВНИМАНИЕ выше): службу не запускаю."
    echo "Заполните $CONFIG_DEST и выполните $BIN_DIR/start.sh"
else
    if systemctl is-active --quiet "$SERVICE"; then
        echo "служба работает: перезапускаю с новым бинарником"
        systemctl restart "$SERVICE"
    else
        systemctl start "$SERVICE"
    fi
    if wait_health 30; then
        echo "готово: $(base_url)/health -> $(health)"
    else
        echo "ОШИБКА: служба не ответила на /health. Состояние: $(systemctl is-active "$SERVICE" 2>/dev/null || true)" >&2
        echo "--- последние строки журнала:" >&2
        recent_log 20 >&2
        exit 1
    fi
fi

echo
echo "Установка завершена."
echo "  состояние:  $BIN_DIR/status.sh"
echo "  запуск:     $BIN_DIR/start.sh"
echo "  остановка:  $BIN_DIR/stop.sh"
echo "  журнал:     journalctl -u $SERVICE -f"
if [ "$CONFIG_NEW" -eq 1 ]; then
    echo
    echo "Конфиг создан заново: впишите пароль БД в $CONFIG_DEST ([database] password), проверьте host, затем: $BIN_DIR/start.sh"
fi
