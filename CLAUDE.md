# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

Общение с пользователем и комментарии в коде — на русском. Среда: Windows, Go 1.27. Git в этой папке нет.

## Назначение

REST API хранилища фотографий, без привязки к каким-либо документам. Сделан из scanstore (`D:\GoProjs\scanstore-api-gate`, хранилище сканов документов водителей; контекст — в его `CLAUDE.md`) и повторяет его устройство. Картинки JPEG хранятся в папке из `[store] dir`, метаданные — в PostgreSQL (таблица `photos`: путь `file`, JSON поиска по лицу (файл `.face`, поле `facesearch`) целиком в `facesearch jsonb`, номер группы `"group"`, плюс служебные sha256/размеры/created_at), настройки — в `config.ini` (шаблон — `config.example.ini`). Формат ответов (`{"detail": ...}` для ошибок, `created_at` вида `...+00:00`) тот же, что у scanstore. Описание API — в `README.md`.

Отличия от scanstore, о которых нужно помнить при переносе правок между проектами:

- таблица `photos` вместо `scans`, маршруты `/photos` вместо `/scans`, ключ `photos` вместо `scans` в ответе группы;
- `docgroup` везде называется `group` (поле multipart, JSON); в SQL это `"group"` — зарезервированное слово, **всегда в двойных кавычках**;
- колонок `doctype`, `docnum`, `person_name`, `person_bday` нет, файла `internal/api/docmeta.go` (`splitMeta`) нет;
- вместо `meta`/`metainfo` — поле `facesearch` и колонка `facesearch` (в ответах ключ `facesearch`, `?facesearch=yes` в `GET /groups`, лимит `max_facesearch_kb`, старый `max_meta_kb` тоже читается); оно необязательно и не разбирается (в scanstore `meta` обязателен и требует `type`). Поле `meta` в `POST /photos` даёт 422. GIN-индекс `photos_metainfo_idx` на `facesearch` схема с 2026-12-10 не создаёт и не удаляет (ключ на каждое число вектора SFace: ~10 КБ на фото); на проде он остаётся, пока пользователь не удалит его сам (`DROP INDEX CONCURRENTLY`);
- в элементах `GET /groups/{group}` есть `created_at` (в scanstore его там нет);
- раскладка файлов `ГГГГ/ММ/XX/YY/<uuid>.jpg` (в scanstore — `ГГГГ/ММ/<uuid>.jpg`);
- массовая загрузка — `cmd/photosdictload` по словарю sqlite, а не `cmd/bulkload` по папке (bulkload удалён 2026-12-07, есть в истории git).

## Команды

```
go test ./...                                     # без БД; тест Postgres - только с $env:PHOTOSTORE_TEST_DSN
go build -o photostore.exe . ; .\photostore.exe -config config.ini
.\photostore.exe -gen-token                       # случайный api_token
.\photostore.exe -config config.ini -dedupe [-apply]  # отчёт о дублях sha256 / удаление лишних копий (без HTTP, dedupe.go)
go run ./cmd/photosdictload -db <photosdict.sqlite> -dry-run  # массовая загрузка по словарю (см. README), id пишутся в photo_ids.photo_id
```

`go test -race` на этой машине не собирается (нет MinGW, только cygwin gcc).

Создание БД на проде — `deploy/create_photostore_db.sql` (psql, см. README): при изменении схемы (`internal/metastore/schema.sql`) его блок между маркерами `-- BEGIN OBJECTS` и `-- END OBJECTS` нужно обновлять вручную, иначе прод разойдётся с devel. Развёртывание на Linux — `deploy/` (unit-файл systemd, `install.sh` — установка и обновление, скрипты `start.sh`, `stop.sh`, `status.sh`, см. README). `install.sh` берёт пути бинарника, конфига, пользователя и папки данных из unit-файла, поэтому при их смене править нужно только unit-файл. Скрипты `deploy/` скопированы из scanstore с заменой имён и здесь не запускались (systemd на этой машине нет).

PostgreSQL на этой машине нет; база — сервер из `config.ini` (пользователь называет её продом: колонку `facesearch` там завели вручную; на 2026-12-07 таблица пуста). Её же читает MCP `photostore` (только чтение). Тест `go test ./internal/metastore -v` пишет строки в `photos` — на ней без согласия не запускать; `-run TestSchemaMigration` безопасен (транзакция с ROLLBACK), 2026-12-07 прошёл. 2026-12-04 `go test ./internal/metastore -v` с `PHOTOSTORE_TEST_DSN` на ней прошёл, и загрузки с обрывами связи (в том числе на COMMIT) проверены через TCP-прокси перед ней. Для ручной проверки сервера используйте отдельный ini-файл с другими `port` и `[store] dir`; чтобы прокси видел SQL, нужен `sslmode = disable`.

Порт по умолчанию `8000` — тот же, что у scanstore: на одной машине им нужны разные `[server] port`.

## Устройство

- `main.go` — конфиг, открытие хранилищ, `http.Server` с таймаутами и корректной остановкой. `dedupe.go` — режим `-dedupe [-apply]`.
- `internal/config` — разбор ini (`gopkg.in/ini.v1`, комментарии только на отдельной строке: `;`/`#` бывают в паролях; перенос строки через `\` отключён; числа и флаги читает `values` — опечатка даёт ошибку старта, а не значение по умолчанию). Относительный `store.dir` считается от папки ini-файла. DSN собирается из полей `[database]` (или берётся `dsn` целиком).
- `internal/filestore` — единственное место, где вычисляются пути: `<store>/ГГГГ/ММ/XX/YY/<uuid>.jpg` (год/месяц по времени из uuid7, `XX/YY` — байты 14 и 15 uuid, случайные; байты 6–7 у google/uuid — счётчик, для раскладки не годятся). Деление на 65536 папок в месяц держит папки меньше ~10 тыс. файлов при сотнях миллионов фото; не укрупнять. Старые файлы `ГГГГ/ММ/<uuid>.jpg` читаются по `photos.file` без переноса. `Rel(id)` даёт путь для `photos.file` (с `/`), `Abs(rel)` проверяет значение из БД и превращает его в полный путь. Запись атомарная через `<store>/tmp`, после rename — fsync папки (и новых папок на пути, `mkdirAll`/`syncDir`; на Windows пусто): без него имя файла может не пережить отключение питания при уже зафиксированной строке. `Open` проверяет запись в `tmp`, корень и существующие папки текущего года/месяца (`checkWritable`, новых папок не создаёт): без этого папка, созданная root при ручном запуске, давала 500 на каждую загрузку (так было на проде 2026-12-07).
- `internal/metastore` — интерфейс `Store` (Insert/FindSHA256/Duplicates/DeleteDuplicate/Get/ListGroup/Ping), реализация `Postgres` (pgx/v5, схема `schema.sql` встроена через embed и выполняется при старте) и `Memory` для тестов. Ошибки класса `22` из БД превращаются в `ErrInvalidMeta` (ответ 422), ошибки связи и таймауты — в `ErrUnavailable` (ответ 503 + `Retry-After`, `wrapErr`/`unavailable` в `postgres.go`). У каждого запроса таймаут `[database] query_timeout_sec` (кроме `Duplicates`), подключение — 10 с, keepalive ~1 мин.
- `internal/api` — обработчики на стандартном `net/http.ServeMux` (маршруты вида `GET /photos/{id}`). Multipart читается потоком с лимитами, без временных файлов. `internalError` пишет ошибку в журнал и тогда, когда клиент уже ушёл (не пишет только ответ). `/health` (без токена) ходит в БД одной общей проверкой на все одновременные запросы (`ping`). `statusWriter` реализует `ReadFrom`, иначе `ServeContent` теряет sendfile.

Инварианты, которые легко нарушить:

- **Порядок записи:** сначала картинка (`filestore.Put`), потом строка в БД. Фото существует, только когда есть строка. Если вставка упала, картинка удаляется — но только если строка точно не сохранена. Обрыв связи во время COMMIT (`Insert` ведёт транзакцию вручную, `commitRejected` отличает точный отказ от неизвестного исхода; `pgconn.SafeToRetry` для этого не годится: при оборванном ответе на COMMIT pgx отдаёт `conn closed` с `SafeToRetry() == true`, хотя COMMIT выполнен) даёт `ErrCommitUnknown`: картинка остаётся, `addPhoto` проверяет строку через `Get` (нашлась — 201, нет — 503, `commitUnknown` в `upload.go`). Строка есть, а файла нет — это 500 (потеря данных), а не 404.
- **Дублей sha256 нет:** `POST /photos` с уже известным sha256 → 409 `{detail, id, group, sha256}` + `Location` на самое раннее (min id) фото, ничего не сохраняется. Порядок в `addPhoto`: проверка запроса (422/413) → sha256 → быстрая проверка `FindSHA256` до `files.Put` → `Insert`, который в транзакции берёт `pg_advisory_xact_lock(hashtextextended(sha256, 0))`, проверяет дубль (`*DuplicateError`, `ErrDuplicate`) раньше группы и только потом вставляет; если дубль поймал `Insert`, записанная картинка удаляется. UNIQUE по sha256 нет, есть обычный `photos_sha256_idx`. Тексты и поля ответа 409 и `GET /duplicates` — контракт с клиентами (`cmd/photosdictload` берёт `id` из 409 и пишет его в словарь), не менять. `GET /duplicates` и `-dedupe` нужны только для строк, вставленных в обход API: через API дубли не появляются.
- **Удаление (только `-dedupe -apply`):** сначала строка (`DeleteDuplicate`: удаляет, лишь если есть более раннее фото с тем же sha256, отдаёт `photos.file`), потом файл (`filestore.RemoveRel`). Обратный порядок недопустим: строка без файла — потеря данных. Внешние базы с id фото исправляются до этого (по `GET /duplicates`).
- **`facesearch` необязателен и не разбирается:** `parseFaceSearch` (`internal/api/upload.go`) проверяет, что это JSON-объект без `\u0000`, и перекодирует его (числа как `json.Number`): в колонку уходит нормализованный JSON, а не сырые байты клиента. Пустое или отсутствующее поле — `FaceSearch == nil`, в БД `NULL`, в ответах `"facesearch": null`.
- **`cmd/photosdictload`:** строки `photo_ids` с `file IS NOT NULL AND photo_id IS NULL` (частичный покрывающий индекс `idx_photo_ids_has_file`, таблица ~142 млн строк — не сканировать) порциями по ключу `id > последнего`; `.face` отправляется только при `facemeta`, а при `facemeta` без файла строка не загружается (после загрузки без него повтор дал бы 409, и facesearch уже не добавить). `photo_id` пишется пачками раз в `-flush-every` одной транзакцией (fsync на строку дорог), потерянные при обрыве восстанавливаются по 409. Драйвер `modernc.org/sqlite` (без cgo), одно соединение, `_txlock=immediate`, `busy_timeout`. Словарь не создавать: перед открытием `os.Stat`.
- **`group` (группа фото):** номер выдаёт только сервер (`photos_group_seq`). `POST /photos` без поля `group` создаёт новую группу, с полем — добавляет в существующую (иначе 422, `metastore.ErrGroupNotFound`). Клиент берёт номер из ответа на первое фото. `cmd/photosdictload` группу не передаёт (каждое фото — своя группа); отказы, не зависящие от файла, — сеть и любой 5xx (`transient`) — повторяет в течение `-retry-for`, потом останавливает всю загрузку; 401/403 (`fatal`) останавливают её сразу. Все фото группы отдаёт `GET /groups/{group}` (`Store.ListGroup`, запрос по индексу `photos_group_idx`, порядок по `id`; колонка `facesearch` читается из БД только при `?facesearch=yes`).
- **Схема:** `schema.sql` выполняется при старте и идемпотентен. Таблицу `photos`, созданную вручную (с `"group" bigserial`, ограничениями `photos_pk`, `photos_unique`, индексами `photos_group_idx`, `photos_metainfo_idx`), он не меняет и только добавляет `photos_sha256_idx`; колонку `metainfo` старой таблицы переименовывает в `facesearch` (блок `DO`). Имя последовательности `photos_group_seq` совпадает с тем, что даёт `bigserial`, и используется в `Insert` (`COALESCE($9, nextval('photos_group_seq'))`).
- **Проверка JPEG:** сначала `DecodeConfig` и лимит пикселей, затем полное `jpeg.Decode` под семафором `decodeSlots` (ядра) и `decodeMem` (память, `max_decode_memory_mb`): оценка 3 байта на пиксель, для progressive — 15 (`progressiveJPEG`, всё непонятное считается progressive). Файл хранится в исходном виде. Тело загрузки целиком в памяти, поэтому `addPhoto` начинается с очереди `uploadSlots` (`max_parallel_uploads`).
- **`GET /duplicates`:** один запрос за раз (`dupSlot`, иначе 503) и не дольше 4 минут (`duplicatesTimeout` < `WriteTimeout` сервера); `-dedupe` без предела.
- **Старт:** `OpenPostgres` ждёт БД 15 с (`connectCheckTimeout`), а `schema.sql` выполняет без таймаута: `CREATE INDEX` на большой таблице не должен превращать старт в бесконечные перезапуски.
- Токен сравнивается по sha256 через `subtle.ConstantTimeCompare`, сервер не стартует с токеном короче 16 символов.
