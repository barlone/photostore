package filestore

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestLayoutByUUID7Time(t *testing.T) {
	s := &Store{root: "root"}
	id := uuid.MustParse("018b2f8e-2a40-7000-8000-00000000a1b2") // 0x018b2f8e2a40 мс = 2023-10-14 18:58:48 UTC
	if got, want := s.Path(id), filepath.Join("root", "2023", "10", "a1", "b2", id.String()+".jpg"); got != want {
		t.Fatalf("Path = %s, ожидался %s", got, want)
	}
	now, _ := uuid.NewV7()
	ns := now.String()
	if got, want := filepath.Dir(s.Path(now)), filepath.Join("root", time.Now().UTC().Format("2006"), time.Now().UTC().Format("01"), ns[32:34], ns[34:36]); got != want {
		t.Fatalf("каталог %s, ожидался %s", got, want)
	}
	v4 := uuid.MustParse("ab0e8400-e29b-41d4-a716-446655440000")
	if got, want := s.Path(v4), filepath.Join("root", "other", "ab", "0e", v4.String()+".jpg"); got != want {
		t.Fatalf("Path(v4) = %s", got)
	}
}

func TestRelAbs(t *testing.T) {
	s := &Store{root: "root"}
	id := uuid.MustParse("018b2f8e-2a40-7000-8000-00000000a1b2")
	rel := Rel(id)
	if rel != "2023/10/a1/b2/"+id.String()+".jpg" {
		t.Fatalf("Rel = %q", rel)
	}
	abs, err := s.Abs(rel)
	if err != nil || abs != s.Path(id) {
		t.Fatalf("Abs = %q, %v; ожидался %q", abs, err, s.Path(id))
	}
	// файлы, записанные до деления месяца на подпапки, лежат в ГГГГ/ММ/<uuid>.jpg и читаются по пути из БД
	if abs, err := s.Abs("2023/10/" + id.String() + ".jpg"); err != nil || abs != filepath.Join("root", "2023", "10", id.String()+".jpg") {
		t.Fatalf("Abs(старый путь) = %q, %v", abs, err)
	}
	for _, bad := range []string{"", ".", "../x.jpg", "/etc/passwd", "2023/../../x.jpg", `C:\x.jpg`, "a//b.jpg"} {
		if _, err := s.Abs(bad); err == nil {
			t.Errorf("Abs(%q) должен отвергаться", bad)
		}
	}
}

func TestPutRemove(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, "tmp", "old.part")
	_ = os.MkdirAll(filepath.Dir(stale), 0o755)
	_ = os.WriteFile(stale, nil, 0o644)
	old := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(stale, old, old)

	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("зависший .part не удалён при старте")
	}

	id, _ := uuid.NewV7()
	data := []byte("jpeg-bytes")
	if err := s.Put(id, data); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(s.Path(id)); !bytes.Equal(got, data) {
		t.Fatal("содержимое не совпадает")
	}
	if left, _ := os.ReadDir(filepath.Join(root, "tmp")); len(left) != 0 {
		t.Fatalf("в tmp остались файлы: %v", left)
	}
	if err := s.Remove(id); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(id); err != nil {
		t.Fatal("повторное удаление должно быть без ошибки")
	}
}

func TestRemoveRel(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id, _ := uuid.NewV7()
	if err := s.Put(id, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveRel(Rel(id)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.Path(id)); !os.IsNotExist(err) {
		t.Fatal("файл не удалён")
	}
	if err := s.RemoveRel(Rel(id)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("повторное удаление: ожидалась fs.ErrNotExist, получено %v", err)
	}
	if err := s.RemoveRel("../x.jpg"); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("путь за пределами хранилища должен отвергаться: %v", err)
	}
}

// Папка хранилища, в которую процесс не может писать (создана root при ручном запуске), - ошибка при старте
// с подсказкой, а не 500 на каждую загрузку.
func TestOpenNotWritable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("права папок через chmod на Windows не работают")
	}
	if os.Geteuid() == 0 {
		t.Skip("root пишет в любую папку")
	}
	root := t.TempDir()
	if _, err := Open(root); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(root, "tmp")
	if err := os.Chmod(tmp, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(tmp, 0o755) })
	_, err := Open(root)
	if !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), "chown -R") {
		t.Fatalf("ожидалась ошибка прав с подсказкой, получено %v", err)
	}
	_ = os.Chmod(tmp, 0o755)

	// папка текущего месяца без прав на запись - тоже ошибка при старте
	month := filepath.Join(root, time.Now().UTC().Format("2006"), time.Now().UTC().Format("01"))
	if err := os.MkdirAll(month, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(month, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(month, 0o755) })
	if _, err := Open(root); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("папка месяца без прав: ожидалась ошибка прав, получено %v", err)
	}
}

// Проверка записи при старте не оставляет ни файлов, ни новых папок.
func TestOpenLeavesNothing(t *testing.T) {
	root := t.TempDir()
	for range 3 {
		if _, err := Open(root); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 1 || entries[0].Name() != "tmp" {
		t.Fatalf("после Open в хранилище: %v", entries)
	}
	if left, _ := os.ReadDir(filepath.Join(root, "tmp")); len(left) != 0 {
		t.Fatalf("в tmp остались файлы: %v", left)
	}
}
