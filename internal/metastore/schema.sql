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
    facesearch jsonb,                  -- JSON поиска по лицу (поле facesearch, файл .face); NULL, если не передавали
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

-- Колонка facesearch раньше называлась metainfo (поле meta): в старой таблице она переименовывается.
-- Индекс photos_metainfo_idx при этом остаётся на ней же и сохраняет имя (так он называется и на проде).
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
               WHERE table_schema = current_schema() AND table_name = 'photos' AND column_name = 'metainfo')
       AND NOT EXISTS (SELECT 1 FROM information_schema.columns
               WHERE table_schema = current_schema() AND table_name = 'photos' AND column_name = 'facesearch') THEN
        ALTER TABLE photos RENAME COLUMN metainfo TO facesearch;
    END IF;
END $$;

-- Последовательность принадлежит колонке: удалится вместе с ней.
ALTER SEQUENCE photos_group_seq OWNED BY photos."group";

CREATE INDEX IF NOT EXISTS photos_group_idx ON photos ("group");

-- Поиск дублей: при загрузке файл с уже известным sha256 отклоняется (409). Не UNIQUE: гарантию даёт
-- проверка под advisory-блокировкой в Insert, а строки, вставленные в обход API, не должны ломать схему
-- (их находят GET /duplicates и photostore -dedupe).
CREATE INDEX IF NOT EXISTS photos_sha256_idx ON photos (sha256);

-- GIN-индекса по facesearch (photos_metainfo_idx, jsonb_path_ops) схема больше не создаёт: он заводит ключ
-- на каждое значение JSON, включая все 128 чисел вектора SFace каждого лица (~10 КБ индекса на фото,
-- в 60 раз больше индекса по sha256), замедляет вставки, а для поиска по векторам не годится.
-- В существующей базе индекс остаётся, пока его не удалят вручную:
--     DROP INDEX CONCURRENTLY IF EXISTS photos_metainfo_idx;
