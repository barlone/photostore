-- Схема хранилища метаданных; выполняется при старте сервера ([database] migrate = true).
-- Только идемпотентные команды: повторный запуск ничего не меняет, а таблицу photos, созданную вручную
-- (с колонкой "group" bigserial), схема не трогает - только добавляет недостающие индексы.
--
-- Колонка называется "group" - это зарезервированное слово SQL, поэтому во всех запросах оно в кавычках.

-- Счётчик групп. Имя то же, что PostgreSQL даёт последовательности колонки "group" bigserial.
CREATE SEQUENCE IF NOT EXISTS photos_group_seq;

CREATE TABLE IF NOT EXISTS photos (
    id         uuid        NOT NULL,   -- uuid7, выдаёт сервер
    file       varchar     NOT NULL,   -- путь к картинке относительно [store].dir, разделитель "/"
    metainfo   jsonb,                  -- JSON клиента (поле meta); NULL, если meta не передавали
    sha256     text        NOT NULL,   -- hex, 64 символа
    size_bytes bigint      NOT NULL,
    width      integer     NOT NULL,
    height     integer     NOT NULL,
    created_at timestamptz NOT NULL,
    -- Группа фото. Номер выдаёт сервер (фото без group получает новую группу),
    -- остальные фото добавляются в неё по этому номеру.
    "group"    bigint      NOT NULL DEFAULT nextval('photos_group_seq'),
    CONSTRAINT photos_pk     PRIMARY KEY (id),
    CONSTRAINT photos_unique UNIQUE (file)
);

-- Последовательность принадлежит колонке: удалится вместе с ней.
ALTER SEQUENCE photos_group_seq OWNED BY photos."group";

CREATE INDEX IF NOT EXISTS photos_group_idx ON photos ("group");

-- Поиск дублей: при загрузке файл с уже известным sha256 отклоняется (409). Не UNIQUE: гарантию даёт
-- проверка под advisory-блокировкой в Insert, а строки, вставленные в обход API, не должны ломать схему
-- (их находят GET /duplicates и photostore -dedupe).
CREATE INDEX IF NOT EXISTS photos_sha256_idx ON photos (sha256);

-- Поиск по содержимому metainfo (metainfo @> '{"album": "..."}').
CREATE INDEX IF NOT EXISTS photos_metainfo_idx ON photos USING gin (metainfo jsonb_path_ops);
