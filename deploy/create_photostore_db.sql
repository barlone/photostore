-- Создание базы данных photostore с нуля. Настройки роли, базы и схемы public - те же, что у базы
-- scanstore (скрипт сделан из deploy/create_scanstore_db.sql); "devel" в комментариях ниже - база разработки.
--
-- Запуск (под суперпользователем кластера, например postgres; база для подключения - postgres):
--
--     psql -h <сервер> -U postgres -d postgres -f create_photostore_db.sql
--
-- Что делает: создаёт роль photostore (пароль спросит psql, в скрипте его нет), базу photostore,
-- настраивает права, создаёт таблицу photos, последовательность и индексы, в конце печатает результат
-- для сверки. Данные не переносятся: на проде база пустая, номера group начнутся с 1.
--
-- Требования:
--   * PostgreSQL 15 или новее (LOCALE_PROVIDER в CREATE DATABASE);
--   * в ОС сервера есть локаль ru_RU.UTF-8 (проверка: locale -a | grep -i ru_RU;
--     если нет, её нужно сгенерировать: locale-gen ru_RU.UTF-8; иначе CREATE DATABASE завершится ошибкой);
--   * psql 10 или новее (команды \if), запуск интерактивный (\password спрашивает пароль без эха).
--
-- Скрипт безопасен при повторном запуске: существующую роль он не трогает, а если база photostore
-- уже есть, останавливается, ничего не меняя.

\set ON_ERROR_STOP on
SET client_encoding = 'UTF8';

\echo
\echo '=== 1. Проверка версии сервера'
SELECT current_setting('server_version_num')::int >= 150000 AS version_ok \gset
\if :version_ok
    \echo 'Версия подходит.'
\else
    \echo 'ОШИБКА: нужен PostgreSQL 15 или новее.'
    -- ошибка, а не \quit: с ON_ERROR_STOP psql завершится с ненулевым кодом, и вызывающий скрипт её заметит
    DO $$ BEGIN RAISE EXCEPTION 'нужен PostgreSQL 15 или новее'; END $$;
\endif

\echo
\echo '=== 2. Проверка, что базы photostore ещё нет'
SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'photostore') AS db_exists \gset
\if :db_exists
    \echo 'ОШИБКА: база photostore уже существует. Скрипт создаёт базу с нуля и ничего не меняет.'
    DO $$ BEGIN RAISE EXCEPTION 'база photostore уже существует'; END $$;
\endif
\echo 'Базы нет, продолжаем.'

\echo
\echo '=== 3. Роль photostore'
-- Как на devel: вход разрешён, без прав суперпользователя, CREATEDB, CREATEROLE и репликации.
SELECT NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'photostore') AS role_is_new \gset
\if :role_is_new
    CREATE ROLE photostore LOGIN;
    \echo 'Роль photostore создана. Задайте ей пароль (его же укажите в [database] password файла config.ini):'
    \password photostore
\else
    \echo 'Роль photostore уже существует: создание и смена пароля пропущены.'
\endif

\echo
\echo '=== 4. База данных photostore'
-- template0 нужен, чтобы задать локаль, отличную от шаблона template1.
CREATE DATABASE photostore
    OWNER photostore
    TEMPLATE template0
    ENCODING 'UTF8'
    LOCALE_PROVIDER libc
    LC_COLLATE 'ru_RU.UTF-8'
    LC_CTYPE 'ru_RU.UTF-8'
    TABLESPACE pg_default
    CONNECTION LIMIT -1;

-- Как на devel: подключаться к базе может только её владелец (суперпользователи обходят права).
REVOKE ALL ON DATABASE photostore FROM PUBLIC;

-- Настройка роли именно для этой базы (на devel она такая же): прерывать зависшие транзакции.
ALTER ROLE photostore IN DATABASE photostore SET idle_in_transaction_session_timeout = '60s';

\connect photostore
SET client_encoding = 'UTF8';

\echo
\echo '=== 5. Схема public и таблица photos'
BEGIN;

-- Схема public: владелец photostore, остальные не пользуются (на devel права {photostore=UC/photostore}).
ALTER SCHEMA public OWNER TO photostore;
REVOKE ALL ON SCHEMA public FROM PUBLIC;

-- Дальше всё создаётся от имени photostore, чтобы владельцем объектов был он, как на devel.
SET LOCAL ROLE photostore;

-- BEGIN OBJECTS (блок между маркерами должен совпадать по смыслу с internal/metastore/schema.sql)

-- Счётчик групп фото ("group"): выдаёт сервер при загрузке первого фото группы.
-- Имя то же, что PostgreSQL даёт последовательности колонки "group" bigserial.
CREATE SEQUENCE public.photos_group_seq
    AS bigint
    START WITH 1
    INCREMENT BY 1
    MINVALUE 1
    NO MAXVALUE
    CACHE 1
    NO CYCLE;

-- Те же колонки, ограничения и индексы, что создаёт internal/metastore/schema.sql.
-- "group" - зарезервированное слово SQL, поэтому имя колонки всегда в кавычках.
CREATE TABLE public.photos (
    id         uuid        NOT NULL,
    file       varchar     NOT NULL,
    facesearch jsonb,
    sha256     text        NOT NULL,
    size_bytes bigint      NOT NULL,
    width      integer     NOT NULL,
    height     integer     NOT NULL,
    created_at timestamptz NOT NULL,
    "group"    bigint      NOT NULL DEFAULT nextval('public.photos_group_seq'),
    CONSTRAINT photos_pk     PRIMARY KEY (id),
    CONSTRAINT photos_unique UNIQUE (file)
);

-- Последовательность принадлежит колонке: удалится вместе с ней.
ALTER SEQUENCE public.photos_group_seq OWNED BY public.photos."group";

CREATE INDEX photos_group_idx    ON public.photos USING btree ("group");
-- Поиск дублей по sha256 (не UNIQUE: см. schema.sql)
CREATE INDEX photos_sha256_idx   ON public.photos USING btree (sha256);
-- GIN-индекса по facesearch (photos_metainfo_idx) нет намеренно: см. schema.sql

-- END OBJECTS

RESET ROLE;
COMMIT;

\echo
\echo '=== 6. Результат (сверьте с devel)'
\echo '--- роль'
\du photostore
\echo '--- база: владелец, кодировка, локаль, права'
\l+ photostore
\echo '--- настройки роли для базы'
\drds photostore photostore
\echo '--- схема public'
\dn+ public
\echo '--- таблица photos'
\d+ public.photos
\echo '--- индексы и последовательность'
\di+ public.*
\ds+ public.*

\echo
\echo 'Готово. Дальше: в config.ini на проде укажите [database] host/port/dbname=photostore/user=photostore/password.'
