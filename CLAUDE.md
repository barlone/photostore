# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

Общение с пользователем и комментарии в коде — на русском. Среда: Windows, Go 1.27. Git в этой папке нет.

## Назначение

REST API хранилища фотографий, без привязки к каким-либо документам. Сделан из scanstore (`D:\GoProjs\scanstore-api-gate`, хранилище сканов документов водителей; контекст — в его `CLAUDE.md`) и повторяет его устройство. Картинки JPEG хранятся в папке из `[store] dir`, метаданные — в PostgreSQL (таблица `photos`: путь `file`, клиентский JSON целиком в `metainfo jsonb`, номер группы `"group"`, плюс служебные sha256/размеры/created_at), настройки — в `config.ini` (шаблон — `config.example.ini`). Формат ответов (`{"detail": ...}` для ошибок, `created_at` вида `...+00:00`) тот же, что у scanstore. Описание API — в `README.md`.

Отличия от scanstore, о которых нужно помнить при переносе правок между проектами:

- таблица `photos` вместо `scans`, маршруты `/photos` вместо `/scans`, ключ `photos` вместо `scans` в ответе группы;
- `docgroup` везде называется `group` (поле multipart, JSON, журнал bulkload); в SQL это `"group"` — зарезервированное слово, **всегда в двойных кавычках**;
- колонок `doctype`, `docnum`, `person_name`, `person_bday` нет, файла `internal/api/docmeta.go` (`splitMeta`) нет: `meta` не разбирается;
- `meta` необязателен (в scanstore обязателен и требует `type`);
- в элементах `GET /groups/{group}` есть `created_at` (в scanstore его там нет);
- раскладка файлов `ГГГГ/ММ/XX/YY/<uuid>.jpg` (в scanstore — `ГГГГ/ММ/<uuid>.jpg`);
- `cmd/bulkload` загружает и jpg без json (в scanstore — только пары), `-dir` обязателен.

## Команды

```
go test ./...                                     # без БД; тест Postgres - только с $env:PHOTOSTORE_TEST_DSN
go build -o photostore.exe . ; .\photostore.exe -config config.ini
.\photostore.exe -gen-token                       # случайный api_token
.\photostore.exe -config config.ini -dedupe [-apply]  # отчёт о дублях sha256 / удаление лишних копий (без HTTP, dedupe.go)
go run ./cmd/bulkload -dir <папка> -dry-run       # массовая загрузка фото через API (см. README); журнал bulkload.jsonl
```

Создание БД на проде — `deploy/create_photostore_db.sql` (psql, см. README): при изменении схемы (`internal/metastore/schema.sql`) его блок между маркерами `-- BEGIN OBJECTS` и `-- END OBJECTS` нужно обновлять вручную, иначе прод разойдётся с devel. Развёртывание на Linux — `deploy/` (unit-файл systemd, `install.sh` — установка и обновление, скрипты `start.sh`, `stop.sh`, `status.sh`, см. README). `install.sh` берёт пути бинарника, конфига, пользователя и папки данных из unit-файла, поэтому при их смене править нужно только unit-файл. Скрипты `deploy/` скопированы из scanstore с заменой имён и здесь не запускались (systemd на этой машине нет).

PostgreSQL на этой машине нет; devel-база — сервер из `config.ini`. 2026-12-04 `go test ./internal/metastore -v` с `PHOTOSTORE_TEST_DSN` на ней прошёл, и загрузки с обрывами связи (в том числе на COMMIT) проверены через TCP-прокси перед ней. Для ручной проверки сервера используйте отдельный ini-файл с другими `port` и `[store] dir`; чтобы прокси видел SQL, нужен `sslmode = disable`.

Порт по умолчанию `8000` — тот же, что у scanstore: на одной машине им нужны разные `[server] port`.

## Устройство

- `main.go` — конфиг, открытие хранилищ, `http.Server` с таймаутами и корректной остановкой. `dedupe.go` — режим `-dedupe [-apply]`.
- `internal/config` — разбор ini (`gopkg.in/ini.v1`, комментарии только на отдельной строке: `;`/`#` бывают в паролях). Относительный `store.dir` считается от папки ini-файла. DSN собирается из полей `[database]` (или берётся `dsn` целиком).
- `internal/filestore` — единственное место, где вычисляются пути: `<store>/ГГГГ/ММ/XX/YY/<uuid>.jpg` (год/месяц по времени из uuid7, `XX/YY` — байты 14 и 15 uuid, случайные; байты 6–7 у google/uuid — счётчик, для раскладки не годятся). Деление на 65536 папок в месяц держит папки меньше ~10 тыс. файлов при сотнях миллионов фото; не укрупнять. Старые файлы `ГГГГ/ММ/<uuid>.jpg` читаются по `photos.file` без переноса. `Rel(id)` даёт путь для `photos.file` (с `/`), `Abs(rel)` проверяет значение из БД и превращает его в полный путь. Запись атомарная через `<store>/tmp`.
- `internal/metastore` — интерфейс `Store` (Insert/FindSHA256/Duplicates/DeleteDuplicate/Get/ListGroup/Ping), реализация `Postgres` (pgx/v5, схема `schema.sql` встроена через embed и выполняется при старте) и `Memory` для тестов. Ошибки класса `22` из БД превращаются в `ErrInvalidMeta` (ответ 422), ошибки связи и таймауты — в `ErrUnavailable` (ответ 503 + `Retry-After`, `wrapErr`/`unavailable` в `postgres.go`). У каждого запроса таймаут `[database] query_timeout_sec` (кроме `Duplicates`), подключение — 10 с, keepalive ~1 мин.
- `internal/api` — обработчики на стандартном `net/http.ServeMux` (маршруты вида `GET /photos/{id}`). Multipart читается потоком с лимитами, без временных файлов.

Инварианты, которые легко нарушить:

- **Порядок записи:** сначала картинка (`filestore.Put`), потом строка в БД. Фото существует, только когда есть строка. Если вставка упала, картинка удаляется — но только если строка точно не сохранена. Обрыв связи во время COMMIT (`Insert` ведёт транзакцию вручную, `commitRejected` отличает точный отказ от неизвестного исхода; `pgconn.SafeToRetry` для этого не годится: при оборванном ответе на COMMIT pgx отдаёт `conn closed` с `SafeToRetry() == true`, хотя COMMIT выполнен) даёт `ErrCommitUnknown`: картинка остаётся, `addPhoto` проверяет строку через `Get` (нашлась — 201, нет — 503, `commitUnknown` в `upload.go`). Строка есть, а файла нет — это 500 (потеря данных), а не 404.
- **Дублей sha256 нет:** `POST /photos` с уже известным sha256 → 409 `{detail, id, group, sha256}` + `Location` на самое раннее (min id) фото, ничего не сохраняется. Порядок в `addPhoto`: проверка запроса (422/413) → sha256 → быстрая проверка `FindSHA256` до `files.Put` → `Insert`, который в транзакции берёт `pg_advisory_xact_lock(hashtextextended(sha256, 0))`, проверяет дубль (`*DuplicateError`, `ErrDuplicate`) раньше группы и только потом вставляет; если дубль поймал `Insert`, записанная картинка удаляется. UNIQUE по sha256 нет, есть обычный `photos_sha256_idx`. Тексты и поля ответа 409 и `GET /duplicates` — контракт с клиентами (`cmd/bulkload`), не менять. `GET /duplicates` и `-dedupe` нужны только для строк, вставленных в обход API: через API дубли не появляются.
- **Удаление (только `-dedupe -apply`):** сначала строка (`DeleteDuplicate`: удаляет, лишь если есть более раннее фото с тем же sha256, отдаёт `photos.file`), потом файл (`filestore.RemoveRel`). Обратный порядок недопустим: строка без файла — потеря данных. Внешние базы с id фото исправляются до этого (по `GET /duplicates`).
- **`meta` необязателен и не разбирается:** `parseMeta` (`internal/api/upload.go`) проверяет, что это JSON-объект без `\u0000`, и перекодирует его (числа как `json.Number`): в `metainfo` уходит нормализованный JSON, а не сырые байты клиента. Пустое или отсутствующее поле — `MetaInfo == nil`, в БД `NULL`, в ответах `"metainfo": null`.
- **`group` (группа фото):** номер выдаёт только сервер (`photos_group_seq`). `POST /photos` без поля `group` создаёт новую группу, с полем — добавляет в существующую (иначе 422, `metastore.ErrGroupNotFound`). Клиент берёт номер из ответа на первое фото; `cmd/bulkload` делает это сам (папка = один поток = одна группа, группа пишется в журнал; временные отказы — сеть, 502/503/504 — повторяет в течение `-retry-for`, потом останавливает всю загрузку). На 409 `cmd/bulkload` пишет в журнал id/группу существующего фото с `"dup": true` и группу папки из них не берёт. Все фото группы отдаёт `GET /groups/{group}` (`Store.ListGroup`, запрос по индексу `photos_group_idx`, порядок по `id`).
- **Схема:** `schema.sql` выполняется при старте и идемпотентен. Таблицу `photos`, созданную вручную (с `"group" bigserial`, ограничениями `photos_pk`, `photos_unique`, индексами `photos_group_idx`, `photos_metainfo_idx`), он не меняет и только добавляет `photos_sha256_idx`. Имя последовательности `photos_group_seq` совпадает с тем, что даёт `bigserial`, и используется в `Insert` (`COALESCE($9, nextval('photos_group_seq'))`).
- **Проверка JPEG:** сначала `DecodeConfig` и лимит пикселей, затем полное `jpeg.Decode` под семафором `decodeSlots`. Файл хранится в исходном виде.
- Токен сравнивается по sha256 через `subtle.ConstantTimeCompare`, сервер не стартует с токеном короче 16 символов.
