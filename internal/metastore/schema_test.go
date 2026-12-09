package metastore

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// TestSchemaMigration проверяет schema.sql на настоящем PostgreSQL внутри одной транзакции, которая
// откатывается (DDL в PostgreSQL транзакционен): в базе ничего не остаётся, поэтому тест можно запускать
// и на базе с данными:
//
//	go test ./internal/metastore -run TestSchemaMigration -v
//
// - во временной схеме: таблица старого вида (колонка metainfo) получает колонку facesearch с теми же
// данными, её индекс photos_metainfo_idx (схема его больше не создаёт, но и не удаляет) переезжает на неё;
// повторное выполнение ничего не меняет;
// - в схеме по умолчанию (настоящая таблица photos): schema.sql выполняется без ошибок.
func TestSchemaMigration(t *testing.T) {
	dsn := os.Getenv("PHOTOSTORE_TEST_DSN")
	if dsn == "" {
		t.Skip("PHOTOSTORE_TEST_DSN не задан")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // всё откатывается всегда

	exec := func(sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	// настоящая таблица: schema.sql идемпотентен
	exec(schemaSQL)

	exec(`CREATE SCHEMA photostore_schema_test; SET LOCAL search_path TO photostore_schema_test`)
	exec(`CREATE TABLE photos (
		id uuid NOT NULL, file varchar NOT NULL, metainfo jsonb, sha256 text NOT NULL, size_bytes bigint NOT NULL,
		width integer NOT NULL, height integer NOT NULL, created_at timestamptz NOT NULL, "group" bigserial NOT NULL,
		CONSTRAINT photos_pk PRIMARY KEY (id), CONSTRAINT photos_unique UNIQUE (file));
		CREATE INDEX photos_metainfo_idx ON photos USING gin (metainfo jsonb_path_ops);
		INSERT INTO photos (id, file, metainfo, sha256, size_bytes, width, height, created_at)
		VALUES (gen_random_uuid(), 'a.jpg', '{"faces": []}', 'x', 1, 1, 1, now())`)
	exec(schemaSQL)
	exec(schemaSQL)

	rows, err := tx.Query(ctx, `SELECT column_name FROM information_schema.columns
		WHERE table_schema = 'photostore_schema_test' AND table_name = 'photos' AND column_name IN ('metainfo', 'facesearch')`)
	if err != nil {
		t.Fatal(err)
	}
	cols, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(cols) != 1 || cols[0] != "facesearch" {
		t.Fatalf("колонки: %v", cols)
	}
	var face, idx string
	if err := tx.QueryRow(ctx, `SELECT facesearch::text FROM photos`).Scan(&face); err != nil || face != `{"faces": []}` {
		t.Fatalf("данные: %q, %v", face, err)
	}
	if err := tx.QueryRow(ctx, `SELECT indexdef FROM pg_indexes
		WHERE schemaname = 'photostore_schema_test' AND indexname = 'photos_metainfo_idx'`).Scan(&idx); err != nil {
		t.Fatal(err)
	}
	if want := "USING gin (facesearch jsonb_path_ops)"; !strings.Contains(idx, want) {
		t.Fatalf("индекс: %s", idx)
	}
}
