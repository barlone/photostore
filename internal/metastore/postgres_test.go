package metastore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Интеграционный тест: нужна пустая (или тестовая) база, например
//
//	$env:PHOTOSTORE_TEST_DSN = "postgres://photostore:secret@localhost:5432/photostore_test?sslmode=disable"
//	go test ./internal/metastore
func TestPostgres(t *testing.T) {
	dsn := os.Getenv("PHOTOSTORE_TEST_DSN")
	if dsn == "" {
		t.Skip("PHOTOSTORE_TEST_DSN не задан")
	}
	ctx := context.Background()
	db, err := OpenPostgres(ctx, dsn, 2, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	// t.Cleanup идут в обратном порядке: Close (зарегистрирован первым) выполнится после удаления строки.
	// С defer пул закрывался бы раньше, и тестовая строка оставалась в базе.
	t.Cleanup(db.Close)
	// повторная миграция ничего не ломает
	db2, err := OpenPostgres(ctx, dsn, 1, true, 0)
	if err != nil {
		t.Fatal("повторная миграция:", err)
	}
	db2.Close()

	id, _ := uuid.NewV7()
	rec := &Record{
		ID: id, File: "2026/10/" + id.String() + ".jpg",
		FaceSearch: json.RawMessage(`{"n":12345678901234567890,"ФИО":"Егоров"}`),
		SHA256:     randomSHA(), SizeBytes: 10, Width: 3, Height: 4,
		CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	ids := []uuid.UUID{id} // всё, что тест вставил, удаляется в конце
	t.Cleanup(func() {
		if _, err := db.pool.Exec(ctx, "DELETE FROM photos WHERE id = ANY($1)", ids); err != nil {
			t.Errorf("не удалось удалить тестовые строки %v: %v", ids, err)
		}
	})
	if err := db.Insert(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if rec.Group < 1 {
		t.Fatalf("первая вставка без группы должна выдать новую, получено %d", rec.Group)
	}

	got, err := db.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Group != rec.Group {
		t.Fatalf("group из БД %d, при вставке %d", got.Group, rec.Group)
	}

	// группы: добавление в существующую, новая группа, несуществующая группа
	same, _ := uuid.NewV7()
	r2 := *rec
	r2.ID, r2.File, r2.SHA256 = same, "2026/10/"+same.String()+".jpg", randomSHA()
	ids = append(ids, same)
	if err := db.Insert(ctx, &r2); err != nil || r2.Group != rec.Group {
		t.Fatalf("вставка в существующую группу %d: группа %d, ошибка %v", rec.Group, r2.Group, err)
	}
	other, _ := uuid.NewV7()
	r3 := *rec
	r3.ID, r3.File, r3.Group, r3.SHA256 = other, "2026/10/"+other.String()+".jpg", 0, randomSHA()
	ids = append(ids, other)
	if err := db.Insert(ctx, &r3); err != nil || r3.Group == rec.Group || r3.Group < 1 {
		t.Fatalf("новая группа: %d (первая %d), ошибка %v", r3.Group, rec.Group, err)
	}
	// ListGroup: вся группа в порядке id, другие группы не примешиваются, у несуществующей список пуст
	list, err := db.ListGroup(ctx, rec.Group, true)
	if err != nil || len(list) != 2 || list[0].ID != id || list[1].ID != same ||
		list[0].Group != rec.Group || list[0].File != rec.File || string(list[1].FaceSearch) == "" {
		t.Fatalf("ListGroup(%d): %v, %+v", rec.Group, err, list)
	}
	if list, err = db.ListGroup(ctx, r3.Group, true); err != nil || len(list) != 1 || list[0].ID != other {
		t.Fatalf("ListGroup(%d): %v, %+v", r3.Group, err, list)
	}
	if list, err = db.ListGroup(ctx, r3.Group+1000, true); err != nil || len(list) != 0 {
		t.Fatalf("ListGroup несуществующей группы: %v, %+v", err, list)
	}

	ghost, _ := uuid.NewV7()
	r4 := *rec
	r4.ID, r4.File, r4.Group, r4.SHA256 = ghost, "2026/10/"+ghost.String()+".jpg", r3.Group+1000, randomSHA()
	if err := db.Insert(ctx, &r4); !errors.Is(err, ErrGroupNotFound) {
		t.Fatalf("несуществующая группа: ожидалась ErrGroupNotFound, получено %v", err)
	}
	if _, err := db.Get(ctx, ghost); !errors.Is(err, ErrNotFound) {
		t.Fatalf("после отказа строка не должна появиться: %v", err)
	}
	if !got.CreatedAt.Equal(rec.CreatedAt) || got.SHA256 != rec.SHA256 || got.SizeBytes != 10 || got.Width != 3 || got.Height != 4 {
		t.Fatalf("запись искажена: %+v", got)
	}
	if got.File != rec.File {
		t.Fatalf("file искажён: %+v", got)
	}
	var meta struct {
		N   json.Number `json:"n"`
		FIO string      `json:"ФИО"`
	}
	if err := json.Unmarshal(got.FaceSearch, &meta); err != nil || meta.N != "12345678901234567890" || meta.FIO != "Егоров" {
		t.Fatalf("facesearch искажена: %s (%v)", got.FaceSearch, err)
	}

	// тот же файл ещё раз - дубль (раньше, чем сработал бы первичный ключ)
	if err := db.Insert(ctx, rec); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("повторная вставка того же sha256: ожидалась ErrDuplicate, получено %v", err)
	}
	sameID := *rec
	sameID.SHA256 = randomSHA()
	if err := db.Insert(ctx, &sameID); err == nil || errors.Is(err, ErrInvalidMeta) || errors.Is(err, ErrDuplicate) {
		t.Fatalf("повторный id должен давать ошибку БД, а не ErrInvalidMeta или ErrDuplicate: %v", err)
	}

	id2, _ := uuid.NewV7()
	bad := *rec
	bad.ID = id2
	bad.File = "2026/10/" + id2.String() + ".jpg" // иначе сработает unique(file), а не проверка jsonb
	bad.SHA256 = randomSHA()                      // иначе сработает проверка дубля
	bad.FaceSearch = json.RawMessage(`{"a":"x\u0000y"}`)
	if err := db.Insert(ctx, &bad); !errors.Is(err, ErrInvalidMeta) {
		t.Fatalf("\\u0000 в jsonb: ожидалась ErrInvalidMeta, получено %v", err)
	}

	if _, err := db.Get(ctx, uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ожидалась ErrNotFound, получено %v", err)
	}

	// фото без meta: в колонке NULL, при чтении FaceSearch == nil (и в Get, и в ListGroup)
	noMeta := newRec(randomSHA(), 0)
	noMeta.FaceSearch = nil
	ids = append(ids, noMeta.ID)
	if err := db.Insert(ctx, noMeta); err != nil {
		t.Fatal("вставка без meta:", err)
	}
	var isNull bool
	if err := db.pool.QueryRow(ctx, "SELECT facesearch IS NULL FROM photos WHERE id = $1", noMeta.ID).Scan(&isNull); err != nil || !isNull {
		t.Fatalf("facesearch без meta должен быть NULL: %v, %v", isNull, err)
	}
	if g, err := db.Get(ctx, noMeta.ID); err != nil || g.FaceSearch != nil {
		t.Fatalf("Get без meta: %v, %+v", err, g)
	}
	if l, err := db.ListGroup(ctx, noMeta.Group, true); err != nil || len(l) != 1 || l[0].FaceSearch != nil {
		t.Fatalf("ListGroup без meta: %v, %+v", err, l)
	}

	// дубли: отказ в Insert, Duplicates, DeleteDuplicate; дубли вставляются напрямую, минуя Insert
	checkDedup(t, db, func(r *Record) {
		if _, err := db.pool.Exec(ctx, `
			INSERT INTO photos (id, file, facesearch, sha256, size_bytes, width, height, created_at, "group")
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			r.ID, r.File, string(r.FaceSearch), r.SHA256, r.SizeBytes, r.Width, r.Height, r.CreatedAt, r.Group); err != nil {
			t.Fatal("вставка дубля:", err)
		}
	}, func(id uuid.UUID) { ids = append(ids, id) })

	// одновременная загрузка одного файла: сохраняется ровно одна копия, остальные - ErrDuplicate
	sha := randomSHA()
	const n = 8
	recs := make([]*Record, n)
	for i := range recs {
		recs[i] = newRec(sha, 0)
		ids = append(ids, recs[i].ID)
	}
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for _, r := range recs {
		wg.Go(func() { errs <- db.Insert(ctx, r) })
	}
	wg.Wait()
	close(errs)
	stored, dups := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			stored++
		case errors.Is(err, ErrDuplicate):
			dups++
		default:
			t.Errorf("одновременная вставка: %v", err)
		}
	}
	if stored != 1 || dups != n-1 {
		t.Fatalf("одновременная вставка одного sha256: сохранено %d, дублей %d", stored, dups)
	}
}
