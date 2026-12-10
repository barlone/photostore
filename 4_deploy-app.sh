#!/bin/bash
#
# Собирает api-server из этой папки и ставит его в /opt/photostore: останавливает службу photostore,
# подменяет бинарник, запускает и ждёт ответа /health. Если новая сборка не поднялась, возвращает
# бинарник, который работал до этого. Запускать под root на сервере:
#
#   sudo ./4_deploy-app.sh           (если sudo не видит go: sudo env "PATH=$PATH" ./4_deploy-app.sh)
#   sudo WAIT=600 ./4_deploy-app.sh  ждать /health дольше 60 с (см. ниже про схему БД)
#
# Первую установку (пользователь, конфиг, unit, скрипты start/stop/status) делает deploy/install.sh;
# этот скрипт только обновляет бинарник уже установленной службы. Сделан по образцу
# 6_deploy-app.sh из dsstalker-api-gate.
#
# Любой неудавшийся шаг останавливает скрипт: иначе несостоявшаяся копия осталась бы незамеченной,
# служба перезапустилась бы на старом бинарнике, а в конце всё равно стояло бы "active".

set -euo pipefail

cd "$(dirname "$(readlink -f "$0")")"

dir=/opt/photostore
bin=api-server
unit=photostore.service
wait_sec=${WAIT:-60}

# Сборку и чтение состояния git выполняет владелец папки, даже когда деплой идёт от root (sudo):
# git отказывается работать с чужим репозиторием ("dubious ownership"), из-за чего go build, который
# вписывает в бинарник состояние VCS, падает; к тому же кэш сборки попал бы в домашнюю папку root.
owner=$(stat -c %U .)
owner_home=""
if [ "$(id -u)" = 0 ] && [ "$owner" != root ]; then
    # uid без записи в passwd читается как "UNKNOWN", и runuser упал бы с непонятной ошибкой
    if ! owner_home=$(getent passwd "$owner" | cut -d: -f6) || [ -z "$owner_home" ]; then
        echo "папка проекта принадлежит uid $(stat -c %u .), которого нет в passwd: сделайте chown на настоящего пользователя" >&2
        exit 1
    fi
fi

# Владельцу передаются PATH и его HOME, но не пути Go от root: GOPATH, GOMODCACHE, GOCACHE из профиля
# root указывают в /root (0700), и сборка владельца упала бы на "permission denied".
as_owner() {
    if [ -n "$owner_home" ]; then
        runuser -u "$owner" -- env -u GOPATH -u GOMODCACHE -u GOCACHE -u GOENV -u XDG_CACHE_HOME \
            "PATH=$PATH" "HOME=$owner_home" "$@"
    else
        "$@"
    fi
}

# secure_path у sudo обычно не содержит папку Go: говорим об этом сразу, а не "go: command not found"
# из скрипта сборки. Проверяется от имени владельца: он и будет собирать.
if ! as_owner sh -c 'command -v go' >/dev/null; then
    echo "go не найден в PATH пользователя $owner ($PATH)." >&2
    echo "Запустите так: sudo env \"PATH=\$PATH\" $0   (или добавьте папку bin Go в secure_path sudo)" >&2
    exit 1
fi

[ "$(id -u)" = 0 ] || { echo "запустите под root: sudo $0" >&2; exit 1; }
if ! systemctl cat "$unit" >/dev/null 2>&1 || [ ! -d "$dir" ]; then
    echo "служба $unit или папка $dir не найдены: первую установку делает sudo ./deploy/install.sh" >&2
    exit 1
fi

# Адрес /health - из того же конфига, который читает служба (ключ -config в её ExecStart):
# функции health и base_url из deploy/common.sh, ими же пользуются start.sh и status.sh.
export PHOTOSTORE_SERVICE="${unit%.service}"
# shellcheck source=deploy/common.sh
. ./deploy/common.sh

# Один деплой за раз: два одновременных делили бы api-server.new и остановку с запуском. Блокировка
# берётся до сборки: иначе второй деплой собрал бы тот же ./api-server поверх первого.
if command -v flock >/dev/null; then
    if ! exec 9>"$dir/.deploy.lock"; then
        echo "не открывается файл блокировки $dir/.deploy.lock" >&2
        exit 1
    fi
    if ! flock -n 9; then
        echo "уже идёт другой деплой (блокировка $dir/.deploy.lock)" >&2
        exit 1
    fi
fi

# Собирается здесь, из того, что лежит в папке: копирование случайно оставшегося ./api-server
# выкатило бы старую сборку.
as_owner bash ./3_build-app.sh

# Новый бинарник кладётся рядом с рабочим до остановки службы: если копия не удалась (нет места),
# скрипт заканчивается здесь, ничего не остановив.
install -m 0755 "./$bin" "$dir/$bin.new"

# Копия через временный файл и rename: при заполненном диске или обрыве остаётся либо старая копия,
# либо новая, но не половина.
keep_copy() {
    cp -f "$1" "$2.tmp"
    mv -f "$2.tmp" "$2"
}

# Две копии заменяемого бинарника:
#   api-server.bak  - последний бинарник, который видели работающим: обновляется, только если служба
#                     сейчас активна и проработала не меньше bak_min_uptime (служба, которую systemd
#                     перезапускает после падений, "активна" между двумя падениями);
#   api-server.prev - то, что заменяет этот деплой, работало оно или нет.
bak_min_uptime=60

# Сколько секунд служба активна без перерыва; 0, если не активна или systemd этого не сообщает.
active_for() {
    systemctl is-active --quiet "$unit" || { echo 0; return; }

    local entered now
    entered=$(systemctl show "$unit" -p ActiveEnterTimestampMonotonic --value 2>/dev/null)
    now=$(cut -d' ' -f1 /proc/uptime 2>/dev/null)
    now=${now%.*}

    if [[ "$entered" =~ ^[0-9]+$ ]] && [[ "$now" =~ ^[0-9]+$ ]] && [ "$entered" -gt 0 ]; then
        echo $(( now - entered / 1000000 ))
    else
        echo 0
    fi
}

bak_fresh=0
if [ -f "$dir/$bin" ]; then
    keep_copy "$dir/$bin" "$dir/$bin.prev"

    up_for=$(active_for)
    if [ "$up_for" -ge "$bak_min_uptime" ]; then
        keep_copy "$dir/$bin" "$dir/$bin.bak"
        bak_fresh=1
    elif systemctl is-active --quiet "$unit"; then
        echo "служба работает всего ${up_for} с (меньше ${bak_min_uptime} с): её бинарник не считается проверенным, $bin.bak остаётся прежним" >&2
    fi
fi

# К чему откатываться и насколько этот выбор надёжен.
rollback_hint() {
    if [ "$bak_fresh" = 1 ]; then
        echo "  бинарник, работавший до этого деплоя:" >&2
        echo "  cp -f $dir/$bin.bak $dir/$bin && systemctl restart $unit" >&2
        return
    fi

    if [ -f "$dir/$bin.prev" ]; then
        echo "  бинарник, который заменил этот деплой (служба не работала, поэтому неизвестно, исправен ли он):" >&2
        echo "  cp -f $dir/$bin.prev $dir/$bin && systemctl restart $unit" >&2
    else
        echo "  до этого деплоя бинарника не было: откатываться не к чему" >&2
    fi

    if [ -f "$dir/$bin.bak" ]; then
        echo "  последний бинарник, который видели работающим, от $(stat -c %y "$dir/$bin.bak" | cut -d. -f1):" >&2
        echo "  cp -f $dir/$bin.bak $dir/$bin && systemctl restart $unit" >&2
    fi
}

# После остановки служба не должна остаться лежать, чем бы скрипт ни закончился. Ловушка EXIT, а не
# ERR: ERR не срабатывает на Ctrl+C, kill и на ошибку внутри условия. Обработчик сначала запускает
# службу и только потом пишет об этом, с отключённым set -e и игнорируемым SIGPIPE: иначе сообщение
# в уже закрытый stderr (оборвалась сессия SSH) завершило бы обработчик до запуска.
#
# unverified: новый бинарник на месте, но ещё не проверен. Если скрипт закончился в этот момент
# (Ctrl+C во время ожидания /health, закрытая сессия), обработчик возвращает работавший бинарник,
# если он есть, и говорит, что сделал.
stopped=0
unverified=0
restart_if_stopped() {
    local rc=$?
    set +e
    trap '' PIPE
    trap '' HUP INT TERM # второе Ctrl+C не должно оборвать восстановление

    if [ "$unverified" = 1 ]; then
        unverified=0
        [ "$rc" != 0 ] || rc=1
        if [ "$bak_fresh" = 1 ]; then
            keep_copy "$dir/$bin" "$dir/$bin.failed"
            keep_copy "$dir/$bin.bak" "$dir/$bin"
            stopped=0
            if systemctl restart "$unit"; then
                echo "деплой прерван до проверки нового бинарника: возвращён работавший (новый - $dir/$bin.failed)" >&2
            else
                echo "деплой прерван до проверки нового бинарника; прежний возвращён, но служба НЕ ЗАПУСТИЛАСЬ: systemctl status $unit" >&2
            fi
        else
            echo "деплой прерван до проверки нового бинарника, он остаётся на месте. Откат:" >&2
            rollback_hint
        fi
    fi

    if [ "$stopped" = 1 ]; then
        if systemctl start "$unit"; then
            echo "деплой закончился при остановленной службе: она запущена снова на бинарнике, который лежит на месте" >&2
        else
            echo "деплой закончился при остановленной службе, и она НЕ ЗАПУСТИЛАСЬ: systemctl status $unit" >&2
        fi
    fi

    exit "$rc"
}
trap restart_if_stopped EXIT
# Сигнал, убивающий bash, обошёл бы ловушку EXIT; превращённый в exit (128 + номер сигнала), он её запускает.
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# Сервер по SIGTERM дожидается текущих запросов (до 30 с), systemd ждёт его до 40 (TimeoutStopSec).
stopped=1
systemctl stop "$unit"

# Переименование внутри одной папки: либо старый бинарник, либо новый, но не половина.
mv -f "$dir/$bin.new" "$dir/$bin"
unverified=1

# Неудавшийся деплой возвращает бинарник, работавший до него, если такой есть (bak_fresh). Без него
# ничего наугад не восстанавливается: подсказка говорит, что есть.
roll_back() {
    unverified=0 # решение принято здесь, обработчику EXIT добавить нечего
    echo "photostore $1." >&2
    echo "--- последние строки журнала службы:" >&2
    recent_log 20 >&2

    if [ "$bak_fresh" != 1 ]; then
        echo "Откат:" >&2
        rollback_hint
        exit 1
    fi

    echo "возвращаю бинарник, работавший до этого деплоя..." >&2
    keep_copy "$dir/$bin" "$dir/$bin.failed" # неудавшийся остаётся, чтобы на него посмотреть
    keep_copy "$dir/$bin.bak" "$dir/$bin"

    if systemctl restart "$unit"; then
        echo "откат выполнен: служба работает на прежнем бинарнике; неудавшийся - $dir/$bin.failed" >&2
    else
        echo "бинарник возвращён, но служба НЕ ЗАПУСТИЛАСЬ и на нём: systemctl status $unit" >&2
    fi
    exit 1
}

if ! systemctl start "$unit"; then
    stopped=0 # второй запуск упал бы так же
    roll_back "не запустился"
fi
stopped=0

# "Работает" значит отвечает, а не "active" через две секунды после запуска: сервер сначала
# подключается к БД и выполняет schema.sql и только потом открывает порт, а при ошибке в конфиге или
# недоступной БД завершается (systemd перезапускает его каждые 5 с). Поэтому /health должен ответить
# {"status":"ok"} за wait_sec секунд. Без curl служба должна просто оставаться активной 10 с.
#
# Схема выполняется без таймаута: если при старте создаётся недостающий индекс на большой таблице,
# порт откроется нескоро - такой деплой запускайте с WAIT побольше, иначе он будет откачен.
url="$(base_url)/health"
answered=0
if command -v curl >/dev/null; then
    echo "жду ответа $url (до $wait_sec с; адрес $(url_source))..."
    deadline=$(( SECONDS + wait_sec ))
    while [ "$SECONDS" -lt "$deadline" ]; do
        sleep 1s
        if [ "$(systemctl is-failed "$unit" 2>/dev/null || true)" = "failed" ]; then
            break
        fi
        if health | grep -q '"status":"ok"'; then
            answered=1
            break
        fi
    done
else
    echo "curl не установлен, /health проверить нечем: жду, что служба останется активной 10 с" >&2
    sleep 10s
    if [ "$(active_for)" -ge 9 ]; then
        answered=1
    fi
fi

systemctl status --no-pager "$unit" || true

if [ "$answered" != 1 ]; then
    if systemctl is-active --quiet "$unit"; then
        roll_back "активен, но $url не ответил {\"status\":\"ok\"} за $wait_sec с"
    fi
    roll_back "не удержался в работе"
fi
unverified=0

# Сборка делается из рабочей папки, а не из HEAD: при незакоммиченных правках один только коммит
# назвал бы бинарник, которого нет ни в одном коммите.
dirty=""
if ! as_owner git diff --quiet HEAD -- 2>/dev/null; then
    dirty=" + незакоммиченные правки"
fi
echo "выкачено: $(as_owner git rev-parse --short HEAD 2>/dev/null || echo неизвестно)$dirty"
