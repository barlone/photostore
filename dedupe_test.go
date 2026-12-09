package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"photostore-api-gate/internal/filestore"
	"photostore-api-gate/internal/metastore"
)

func TestDedupe(t *testing.T) {
	ctx := context.Background()
	files, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db := metastore.NewMemory()
	// put кладёт фото как есть (как старые версии сервера, не проверявшие sha256); withFile - и картинку
	put := func(sha string, group int64, withFile bool) uuid.UUID {
		id, _ := uuid.NewV7()
		db.Put(metastore.Record{ID: id, File: filestore.Rel(id), SHA256: sha, Group: group})
		if withFile {
			if err := files.Put(id, []byte(sha)); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	shaA, shaB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	keepA := put(shaA, 3, true)
	keepB := put(shaB, 3, true)
	single := put(strings.Repeat("c", 64), 4, true)
	dropA := put(shaA, 9, true)
	dropB1 := put(shaB, 9, true)
	dropB2 := put(shaB, 9, false) // файла уже нет: строка всё равно удаляется

	exists := func(id uuid.UUID) bool {
		_, err := os.Stat(files.Path(id))
		return err == nil
	}

	// отчёт ничего не меняет
	var out bytes.Buffer
	if err := dedupe(ctx, db, files, false, &out); err != nil {
		t.Fatal(err)
	}
	report := out.String()
	for _, want := range []string{"повторяющихся sha256: 2, лишних копий: 3", keepA.String(), dropB2.String(), "photostore -dedupe -apply"} {
		if !strings.Contains(report, want) {
			t.Fatalf("в отчёте нет %q:\n%s", want, report)
		}
	}
	if d, _ := db.Duplicates(ctx); len(d) != 2 || !exists(dropA) {
		t.Fatal("отчёт без -apply что-то изменил")
	}

	// -apply удаляет строки и файлы лишних копий, оставляемые и одиночные не трогает
	out.Reset()
	if err := dedupe(ctx, db, files, true, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "удалено копий 3 из 3, ошибок 0, без файла 1") {
		t.Fatalf("итог:\n%s", out.String())
	}
	for _, id := range []uuid.UUID{dropA, dropB1, dropB2} {
		if _, err := db.Get(ctx, id); err == nil || exists(id) {
			t.Fatalf("копия %s не удалена", id)
		}
	}
	for _, id := range []uuid.UUID{keepA, keepB, single} {
		if _, err := db.Get(ctx, id); err != nil || !exists(id) {
			t.Fatalf("фото %s пропал: %v", id, err)
		}
	}

	// повторный запуск: дублей нет
	out.Reset()
	if err := dedupe(ctx, db, files, true, &out); err != nil || !strings.Contains(out.String(), "лишних копий: 0") {
		t.Fatalf("повторный запуск: %v\n%s", err, out.String())
	}
}

// failingDelete - удаление строки не удаётся: файл при этом должен остаться (строка без файла - потеря данных).
type failingDelete struct{ *metastore.Memory }

func (failingDelete) DeleteDuplicate(context.Context, uuid.UUID) (string, error) {
	return "", os.ErrPermission
}

func TestDedupeErrors(t *testing.T) {
	ctx := context.Background()
	files, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mem := metastore.NewMemory()
	sha := strings.Repeat("d", 64)
	var ids []uuid.UUID
	for range 2 {
		id, _ := uuid.NewV7()
		mem.Put(metastore.Record{ID: id, File: filestore.Rel(id), SHA256: sha, Group: 1})
		if err := files.Put(id, []byte("x")); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	var out bytes.Buffer
	if err := dedupe(ctx, failingDelete{mem}, files, true, &out); err == nil {
		t.Fatalf("ожидалась ошибка:\n%s", out.String())
	}
	if _, err := os.Stat(files.Path(ids[1])); err != nil {
		t.Fatal("строка не удалена, а файл удалён")
	}
}

// notFoundDelete - строки дублей уже удалены прошлым (прерванным) запуском.
type notFoundDelete struct{ *metastore.Memory }

func (notFoundDelete) DeleteDuplicate(context.Context, uuid.UUID) (string, error) {
	return "", metastore.ErrNotFound
}

// Строка уже удалена, а файл остался: он убирается по пути из photos.file, даже если это старая
// раскладка ГГГГ/ММ/<uuid>.jpg, где путь по id не вычислить.
func TestDedupeRemovesOrphanByStoredPath(t *testing.T) {
	root := t.TempDir()
	files, err := filestore.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	mem := metastore.NewMemory()
	keep, _ := uuid.NewV7()
	drop, _ := uuid.NewV7()
	oldRel := "2020/01/" + drop.String() + ".jpg"
	mem.Put(metastore.Record{ID: keep, File: filestore.Rel(keep), SHA256: "aa", Group: 1})
	mem.Put(metastore.Record{ID: drop, File: oldRel, SHA256: "aa", Group: 2})
	oldAbs, err := files.Abs(oldRel)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(oldAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldAbs, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dedupe(context.Background(), notFoundDelete{mem}, files, true, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if _, err := os.Stat(oldAbs); !os.IsNotExist(err) {
		t.Fatalf("файл старой раскладки остался: %v\n%s", err, out.String())
	}
}
