package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"photostore-api-gate/internal/api"
	"photostore-api-gate/internal/filestore"
	"photostore-api-gate/internal/metastore"
)

const testToken = "test-token-0123456789"

// testHandler - настоящие обработчики и файловое хранилище на диске; метаданные в памяти.
func testHandler(t *testing.T) (http.Handler, *metastore.Memory, string) {
	t.Helper()
	storeDir := t.TempDir()
	files, err := filestore.Open(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	meta := metastore.NewMemory()
	h := api.New(api.Options{
		APIToken: testToken, MaxUploadBytes: 20 << 20, MaxFaceSearchBytes: 256 << 10, MaxImagePixels: 80_000_000,
	}, files, meta, slog.New(slog.NewTextHandler(io.Discard, nil))).Handler()
	return h, meta, storeDir
}

func testServer(t *testing.T) (url string, meta *metastore.Memory, storeDir string) {
	t.Helper()
	h, meta, storeDir := testHandler(t)
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts.URL, meta, storeDir
}

func countFiles(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".jpg") {
			n++
		}
		return nil
	})
	return n
}

// testJPEG - картинка 20x20, своя для каждого n: одинаковые файлы сервер не сохраняет повторно (409).
func testJPEG(t *testing.T, n int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 20, 20))
	for bit := range 20 {
		c := color.RGBA{0, 0, 0, 255}
		if n&(1<<bit) != 0 {
			c = color.RGBA{255, 255, 255, 255}
		}
		img.Set(bit, 0, c)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// newDict создаёт словарь той же схемы, что photosdict.sqlite.
func newDict(t *testing.T) (path string, db *sql.DB) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "photosdict.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, q := range []string{
		`CREATE TABLE "photo_ids" (id INT NOT NULL PRIMARY KEY, file VARCHAR DEFAULT NULL, photo_id VARCHAR DEFAULT NULL, facemeta bool) WITHOUT ROWID`,
		`CREATE INDEX idx_photo_ids_has_file ON photo_ids(id, file, photo_id, facemeta) WHERE file IS NOT NULL`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return path, db
}

func addRow(t *testing.T, db *sql.DB, id int64, file, photoID any, facemeta any) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO photo_ids (id, file, photo_id, facemeta) VALUES (?, ?, ?, ?)`, id, file, photoID, facemeta); err != nil {
		t.Fatal(err)
	}
}

// photoIDs - id строки словаря -> photo_id ("" - NULL).
func photoIDs(t *testing.T, db *sql.DB) map[int64]string {
	t.Helper()
	rs, err := db.Query(`SELECT id, IFNULL(photo_id, '') FROM photo_ids`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	out := map[int64]string{}
	for rs.Next() {
		var (
			id  int64
			pid string
		)
		if err := rs.Scan(&id, &pid); err != nil {
			t.Fatal(err)
		}
		out[id] = pid
	}
	return out
}

func faceJSON(n int) string {
	return fmt.Sprintf(`{"version":1,"width":20,"height":20,"faces":[{"box":[1,2,3,4],"score":0.9,"embedding":[0.%d,-0.5]}]}`, n)
}

func TestLoad(t *testing.T) {
	src := t.TempDir()
	url, meta, store := testServer(t)
	dictPath, db := newDict(t)
	jpg := func(name string, n int) string {
		p := filepath.Join(src, name+".jpg")
		writeFile(t, p, testJPEG(t, n))
		return p
	}
	face := func(name, content string) { writeFile(t, filepath.Join(src, name+".face"), []byte(content)) }

	addRow(t, db, 1, jpg("1", 1), nil, 1) // фото и .face
	face("1", faceJSON(1))
	addRow(t, db, 2, jpg("2", 2), nil, 0)                                    // фото без .face
	face("2", faceJSON(2))                                                   // .face есть, но facemeta = 0: не отправляется
	addRow(t, db, 3, filepath.Join(src, "нет.jpg"), nil, 0)                  // нет файла
	addRow(t, db, 4, jpg("4", 4), nil, 1)                                    // facemeta = 1, а .face нет
	addRow(t, db, 5, jpg("5", 1), nil, 1)                                    // та же картинка, что у строки 1
	face("5", faceJSON(5))                                                   //
	addRow(t, db, 6, nil, nil, nil)                                          // file не заполнен
	addRow(t, db, 7, jpg("7", 7), "00000000-0000-0000-0000-000000000007", 1) // уже загружена
	addRow(t, db, 8, jpg("8", 8), nil, 1)                                    // некорректный .face
	face("8", `{"faces":`)
	addRow(t, db, 9, jpg("9", 9), nil, nil) // facemeta NULL - как 0
	face("9", "\xef\xbb\xbf"+faceJSON(9))

	cfg := config{db: dictPath, url: url, token: testToken, workers: 3, flushEvery: 10 * time.Millisecond}
	var out, errs bytes.Buffer
	s, err := run(context.Background(), cfg, &out, &errs)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + out.String() + errs.String())
	if s.todo != 7 || s.withFace != 4 || s.ok != 3 || s.dup != 1 || s.failed != 3 || s.written != 4 ||
		s.byStatus["чтение"] != 1 || s.byStatus["нет .face"] != 1 || s.byStatus["422"] != 1 {
		t.Fatalf("сводка: %+v", s)
	}
	got := photoIDs(t, db)
	for _, id := range []int64{3, 4, 6, 8} {
		if got[id] != "" {
			t.Errorf("строка %d: photo_id = %q, ожидался NULL", id, got[id])
		}
	}
	if got[7] != "00000000-0000-0000-0000-000000000007" {
		t.Errorf("строка 7 изменена: %q", got[7])
	}
	if got[1] == "" || got[1] != got[5] {
		t.Errorf("одинаковые картинки 1 и 5: photo_id %q и %q", got[1], got[5])
	}
	if countFiles(t, store) != 3 {
		t.Errorf("в хранилище %d картинок, ожидалось 3", countFiles(t, store))
	}
	rec := func(row int64) *metastore.Record {
		t.Helper()
		id, err := uuid.Parse(got[row])
		if err != nil {
			t.Fatalf("строка %d: photo_id %q: %v", row, got[row], err)
		}
		r, err := meta.Get(context.Background(), id)
		if err != nil {
			t.Fatalf("строка %d: %v", row, err)
		}
		return r
	}
	// facesearch записан только при facemeta; у строки 1/5 - .face того, кто загрузился первым
	if f := string(rec(1).FaceSearch); !strings.Contains(f, `"embedding":[0.1,-0.5]`) && !strings.Contains(f, `"embedding":[0.5,-0.5]`) {
		t.Errorf("facesearch строки 1: %s", f)
	}
	for _, row := range []int64{2, 9} {
		if f := rec(row).FaceSearch; f != nil {
			t.Errorf("строка %d без facemeta, а facesearch = %s", row, f)
		}
	}

	// Повторный запуск: берутся только строки без photo_id, ничего нового не сохраняется.
	s, err = run(context.Background(), cfg, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s.todo != 3 || s.ok != 0 || s.failed != 3 || countFiles(t, store) != 3 {
		t.Fatalf("повтор: %+v", s)
	}

	// photo_id потерян (оборвалось между загрузкой и записью в словарь): повтор получает 409 и тот же id.
	if _, err := db.Exec(`UPDATE photo_ids SET photo_id = NULL WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	s, err = run(context.Background(), cfg, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s.dup != 1 || s.ok != 0 || s.written != 1 || photoIDs(t, db)[2] != got[2] {
		t.Fatalf("восстановление photo_id: %+v, %q вместо %q", s, photoIDs(t, db)[2], got[2])
	}
}

func TestLimitAndDryRun(t *testing.T) {
	src := t.TempDir()
	url, _, store := testServer(t)
	dictPath, db := newDict(t)
	for i := range 5 {
		p := filepath.Join(src, fmt.Sprintf("%d.jpg", i))
		writeFile(t, p, testJPEG(t, 10+i))
		addRow(t, db, int64(100-i), p, nil, 0)
	}
	addRow(t, db, 1, filepath.Join(src, "нет.jpg"), nil, 0)
	addRow(t, db, 2, filepath.Join(src, "0.jpg"), nil, 1) // .face нет

	var out bytes.Buffer
	s, err := run(context.Background(), config{db: dictPath, dryRun: true}, &out, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s.todo != 7 || s.noFile != 1 || s.noFace != 1 || !strings.Contains(out.String(), "id 1:") {
		t.Fatalf("dry-run: %+v\n%s", s, out.String())
	}
	if countFiles(t, store) != 0 {
		t.Fatal("dry-run что-то отправил")
	}

	// -limit: по порядку id, порциями меньше лимита
	cfg := config{db: dictPath, url: url, token: testToken, workers: 2, limit: 4, batch: 3}
	if s, err = run(context.Background(), cfg, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := photoIDs(t, db)
	// по id: 1 (нет файла), 2 (нет .face), 96, 97
	if s.failed != 2 || s.ok != 2 || got[96] == "" || got[97] == "" || got[98] != "" || got[1] != "" {
		t.Fatalf("limit: %+v %v", s, got)
	}
}

func TestMissingDict(t *testing.T) {
	p := filepath.Join(t.TempDir(), "нет.sqlite")
	if _, err := run(context.Background(), config{db: p, dryRun: true}, io.Discard, io.Discard); err == nil {
		t.Fatal("нет ошибки")
	}
	if _, err := os.Stat(p); err == nil {
		t.Fatal("создан пустой словарь")
	}
}

// flakyServer - настоящий сервер, перед которым первые fails запросов получают 503 (БД недоступна).
func flakyServer(t *testing.T, fails int32) (url string, requests *atomic.Int32) {
	t.Helper()
	h, _, _ := testHandler(t)
	requests = &atomic.Int32{}
	left := &atomic.Int32{}
	left.Store(fails)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if left.Add(-1) >= 0 {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Retry-After", "5")
			http.Error(w, `{"detail":"база данных временно недоступна, повторите запрос позже"}`, http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts.URL, requests
}

func dictWithPhotos(t *testing.T, n int) (string, *sql.DB) {
	t.Helper()
	src := t.TempDir()
	dictPath, db := newDict(t)
	for i := range n {
		p := filepath.Join(src, fmt.Sprintf("%d.jpg", i))
		writeFile(t, p, testJPEG(t, 100+i))
		writeFile(t, facePath(p), []byte(faceJSON(i)))
		addRow(t, db, int64(i+1), p, nil, 1)
	}
	return dictPath, db
}

// Кратковременная недоступность БД (503) не теряет строки.
func TestRetry(t *testing.T) {
	dictPath, db := dictWithPhotos(t, 3)
	url, requests := flakyServer(t, 4)
	cfg := config{db: dictPath, url: url, token: testToken, workers: 1, retryFor: 10 * time.Second, retryBase: time.Millisecond}
	var errs bytes.Buffer
	s, err := run(context.Background(), cfg, io.Discard, &errs)
	if err != nil {
		t.Fatal(err)
	}
	if s.ok != 3 || s.failed != 0 || s.stopped != "" || s.written != 3 {
		t.Fatalf("%+v\n%s", s, errs.String())
	}
	if requests.Load() != 7 || !strings.Contains(errs.String(), "повтор через") {
		t.Fatalf("запросов %d, ожидалось 7 (4 отказа + 3 загрузки)\n%s", requests.Load(), errs.String())
	}
	for id, pid := range photoIDs(t, db) {
		if pid == "" {
			t.Fatalf("строка %d без photo_id", id)
		}
	}
}

// Сервер недоступен дольше -retry-for: загрузка останавливается на первой же строке, а не перебирает остальные.
func TestStopsWhenServerDown(t *testing.T) {
	for _, c := range []struct {
		name   string
		url    func() string
		status string
	}{
		{"503", func() string { u, _ := flakyServer(t, 1<<30); return u }, "503"},
		// 500 (например, на сервере заполнен диск) от файла не зависит: тоже повторы и остановка
		{"500", func() string {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				http.Error(w, `{"detail":"внутренняя ошибка сервера"}`, http.StatusInternalServerError)
			}))
			t.Cleanup(ts.Close)
			return ts.URL
		}, "500"},
		{"сервер не запущен", func() string {
			ts := httptest.NewServer(http.NotFoundHandler())
			ts.Close()
			return ts.URL
		}, "сеть"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dictPath, db := dictWithPhotos(t, 5)
			cfg := config{db: dictPath, url: c.url(), token: testToken, workers: 1,
				retryFor: 50 * time.Millisecond, retryBase: 10 * time.Millisecond}
			var out bytes.Buffer
			s, err := run(context.Background(), cfg, &out, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if s.ok != 0 || s.failed != 1 || s.byStatus[c.status] != 1 || s.stopped == "" ||
				!strings.Contains(out.String(), "остановлено: сервер не принимает загрузки") {
				t.Fatalf("%+v\n%s", s, out.String())
			}
			for id, pid := range photoIDs(t, db) {
				if pid != "" {
					t.Fatalf("строка %d: photo_id %q", id, pid)
				}
			}
		})
	}
}

// Отмена (Ctrl+C) посреди загрузки: уже полученные id записываются в словарь.
func TestCancelFlushes(t *testing.T) {
	dictPath, db := dictWithPhotos(t, 20)
	h, _, _ := testHandler(t)
	ctx, cancel := context.WithCancel(context.Background())
	var served atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
		if served.Add(1) == 5 {
			cancel()
		}
	}))
	t.Cleanup(ts.Close)
	cfg := config{db: dictPath, url: ts.URL, token: testToken, workers: 1, flushEvery: time.Hour}
	s, err := run(ctx, cfg, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	filled := 0
	for _, pid := range photoIDs(t, db) {
		if pid != "" {
			filled++
		}
	}
	if s.ok == 0 || s.ok >= 20 || s.failed != 0 || filled != s.ok || s.written != s.ok {
		t.Fatalf("загружено %d, записано %d, в словаре %d, ошибок %d", s.ok, s.written, filled, s.failed)
	}
}

// TestRealOutput - настоящие jpg и .face из папки (PHOTOSTORE_REAL_OUTPUT, например
// D:\PyProjs\EnrichPhotoBase\output) через словарь, собранный так же, как это делает fill_photo_files.
func TestRealOutput(t *testing.T) {
	dir := os.Getenv("PHOTOSTORE_REAL_OUTPUT")
	if dir == "" {
		t.Skip("PHOTOSTORE_REAL_OUTPUT не задан")
	}
	jpgs, err := filepath.Glob(filepath.Join(dir, "*.jpg"))
	if err != nil || len(jpgs) == 0 {
		t.Fatalf("нет jpg в %s: %v", dir, err)
	}
	dictPath, db := newDict(t)
	for i, p := range jpgs {
		face := 0
		if _, err := os.Stat(facePath(p)); err == nil {
			face = 1
		}
		addRow(t, db, int64(i+1), p, nil, face)
	}
	url, meta, store := testServer(t)
	var out, errs bytes.Buffer
	s, err := run(context.Background(), config{db: dictPath, url: url, token: testToken, workers: 4}, &out, &errs)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + out.String())
	if s.failed > 0 {
		t.Errorf("не загружено %d:\n%s", s.failed, errs.String())
	}
	if n := countFiles(t, store); n != s.ok || s.written != s.ok+s.dup {
		t.Errorf("в хранилище %d картинок, загружено %d, записано %d", n, s.ok, s.written)
	}
	withFace := 0
	for _, pid := range photoIDs(t, db) {
		r, err := meta.Get(context.Background(), uuid.MustParse(pid))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(r.FaceSearch, []byte(`"embedding"`)) {
			withFace++
		}
	}
	t.Logf("фото с facesearch: %d из %d", withFace, len(jpgs))
}

// Неверный токен: загрузка останавливается на первом же ответе 401, а не перебирает весь словарь.
func TestStopsOnBadToken(t *testing.T) {
	url, _, storeDir := testServer(t)
	dictPath, db := dictWithPhotos(t, 50)
	cfg := config{db: dictPath, url: url, token: "wrong-token-0123456789", workers: 1, retryFor: time.Minute}
	var out, errOut bytes.Buffer
	s, err := run(context.Background(), cfg, &out, &errOut)
	if err != nil {
		t.Fatal(err)
	}
	if s.ok != 0 || s.failed != 1 || s.byStatus["401"] != 1 || !strings.Contains(s.stopped, "токен") {
		t.Fatalf("%+v\n%s\n%s", s, out.String(), errOut.String())
	}
	if n := countFiles(t, storeDir); n != 0 {
		t.Fatalf("в хранилище %d картинок", n)
	}
	for id, pid := range photoIDs(t, db) {
		if pid != "" {
			t.Fatalf("строка %d: photo_id %q", id, pid)
		}
	}
}
