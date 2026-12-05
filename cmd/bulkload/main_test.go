package main

import (
	"bytes"
	"context"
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

	"photostore-api-gate/internal/api"
	"photostore-api-gate/internal/filestore"
	"photostore-api-gate/internal/metastore"
)

const testToken = "test-token-0123456789"

// testServer - настоящие обработчики и файловое хранилище на диске; метаданные в памяти.
func testServer(t *testing.T) (url, storeDir string) {
	t.Helper()
	storeDir = t.TempDir()
	files, err := filestore.Open(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	srv := api.New(api.Options{
		APIToken: testToken, MaxUploadBytes: 20 << 20, MaxMetaBytes: 256 << 10, MaxImagePixels: 80_000_000,
	}, files, metastore.NewMemory(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts.URL, storeDir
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
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBulkload(t *testing.T) {
	var jpg bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 40, 30))
	img.Set(5, 5, color.RGBA{200, 0, 0, 255})
	if err := jpeg.Encode(&jpg, img, nil); err != nil {
		t.Fatal(err)
	}

	src := t.TempDir()
	meta := []byte(`{"album":"Отпуск","tags":["море"]}`)
	writeFile(t, filepath.Join(src, "a", "one.jpg"), jpg.Bytes())
	writeFile(t, filepath.Join(src, "a", "one.json"), meta)
	// BOM в начале json не должен мешать
	writeFile(t, filepath.Join(src, "a", "b", "c", "two.JPG"), testJPEG(t, 1))
	writeFile(t, filepath.Join(src, "a", "b", "c", "two.json"), append([]byte("\xef\xbb\xbf"), meta...))
	// jpg без json загружается без meta
	writeFile(t, filepath.Join(src, "no_json.jpg"), testJPEG(t, 2))
	writeFile(t, filepath.Join(src, "no_image.json"), meta)
	// битый json - сервер ответит 422
	writeFile(t, filepath.Join(src, "bad.jpg"), jpg.Bytes())
	writeFile(t, filepath.Join(src, "bad.json"), []byte(`{"album":`))

	url, store := testServer(t)
	cfg := config{dir: src, url: url, token: testToken, out: filepath.Join(t.TempDir(), "log.jsonl"), workers: 3}

	s, err := run(context.Background(), cfg, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s.pairs != 4 || s.ok != 3 || s.failed != 1 || s.byStatus["422"] != 1 {
		t.Fatalf("сводка: %+v", s)
	}
	if len(s.noJSON) != 1 || len(s.noImage) != 1 {
		t.Fatalf("сироты: noJSON=%v noImage=%v", s.noJSON, s.noImage)
	}
	if n := countFiles(t, store); n != 3 {
		t.Fatalf("в хранилище %d картинок, ожидалось 3", n)
	}

	// повторный запуск: загруженное пропускается, отказавший файл пробуется снова
	s, err = run(context.Background(), cfg, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s.skipped != 3 || s.ok != 0 || s.failed != 1 {
		t.Fatalf("повторный запуск: %+v", s)
	}
	if n := countFiles(t, store); n != 3 {
		t.Fatalf("после повтора в хранилище %d картинок, ожидалось 3", n)
	}

	// неверный токен
	cfg.token = "wrong-token-0123456789"
	cfg.out = filepath.Join(t.TempDir(), "log2.jsonl")
	if s, _ = run(context.Background(), cfg, io.Discard, io.Discard); s.ok != 0 || s.byStatus["401"] != 4 {
		t.Fatalf("неверный токен: %+v", s)
	}

	// -dry-run ничего не отправляет и не создаёт журнал
	cfg.dryRun = true
	cfg.out = filepath.Join(t.TempDir(), "never.jsonl")
	if s, _ = run(context.Background(), cfg, io.Discard, io.Discard); s.pairs != 4 || s.ok != 0 {
		t.Fatalf("dry-run: %+v", s)
	}
	if _, err := os.Stat(cfg.out); err == nil {
		t.Fatal("dry-run создал журнал")
	}
}

// journalGroups читает журнал: путь картинки -> group.
func journalGroups(t *testing.T, path string) map[string]int64 {
	t.Helper()
	recs, err := readLog(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for img, r := range recs {
		out[img] = r.Group
	}
	return out
}

func TestBulkloadGroups(t *testing.T) {
	meta := []byte(`{"album":"a"}`)
	src := t.TempDir()
	n := 0
	add := func(rel string) {
		n++
		writeFile(t, filepath.Join(src, filepath.FromSlash(rel)+".jpg"), testJPEG(t, n))
		writeFile(t, filepath.Join(src, filepath.FromSlash(rel)+".json"), meta)
	}
	for _, f := range []string{"d1/x1", "d1/x2", "d1/x3", "d2/y1", "d2/y2", "d2/deep/z1", "top"} {
		add(f)
	}

	url, _ := testServer(t)
	cfg := config{dir: src, url: url, token: testToken, out: filepath.Join(t.TempDir(), "log.jsonl"), workers: 3}
	s, err := run(context.Background(), cfg, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s.ok != 7 || s.failed != 0 {
		t.Fatalf("сводка: %+v", s)
	}
	g := journalGroups(t, cfg.out)
	if g["d1/x1.jpg"] == 0 || g["d1/x1.jpg"] != g["d1/x2.jpg"] || g["d1/x1.jpg"] != g["d1/x3.jpg"] {
		t.Fatalf("файлы папки d1 в разных группах: %v", g)
	}
	if g["d2/y1.jpg"] == 0 || g["d2/y1.jpg"] != g["d2/y2.jpg"] {
		t.Fatalf("файлы папки d2 в разных группах: %v", g)
	}
	// у каждой папки своя группа, вложенная папка - отдельная
	seen := map[int64]string{}
	for _, f := range []string{"d1/x1.jpg", "d2/y1.jpg", "d2/deep/z1.jpg", "top.jpg"} {
		if other, dup := seen[g[f]]; dup {
			t.Fatalf("%s и %s в одной группе %d", f, other, g[f])
		}
		seen[g[f]] = f
	}

	// -dirs N: берутся первые N папок целиком (d1 с тремя файлами и d2/deep с одним)
	lim := cfg
	lim.dirs = 2
	lim.out = filepath.Join(t.TempDir(), "limited.jsonl")
	url2, _ := testServer(t)
	lim.url = url2
	if s, err = run(context.Background(), lim, io.Discard, io.Discard); err != nil || s.ok != 4 || s.failed != 0 {
		t.Fatalf("-dirs 2: %v %+v", err, s)
	}
	lg := journalGroups(t, lim.out)
	if len(lg) != 4 || lg["d1/x1.jpg"] == 0 || lg["d1/x1.jpg"] != lg["d1/x3.jpg"] || lg["d2/deep/z1.jpg"] == 0 {
		t.Fatalf("-dirs 2: %v", lg)
	}

	// продолжение: новый файл в уже загруженной папке попадает в её группу, а не в новую
	add("d1/x4")
	add("d3/w1")
	if s, err = run(context.Background(), cfg, io.Discard, io.Discard); err != nil || s.ok != 2 || s.skipped != 7 {
		t.Fatalf("продолжение: %v %+v", err, s)
	}
	g2 := journalGroups(t, cfg.out)
	if g2["d1/x4.jpg"] != g["d1/x1.jpg"] {
		t.Fatalf("x4 в группе %d, ожидалась %d", g2["d1/x4.jpg"], g["d1/x1.jpg"])
	}
	if _, dup := seen[g2["d3/w1.jpg"]]; dup || g2["d3/w1.jpg"] == 0 {
		t.Fatalf("новая папка d3 должна получить новую группу: %v", g2)
	}
}

// TestBulkloadDuplicates: на 409 файл пишется в журнал с id и группой существующего фото и dup=true,
// считается отдельно, а группу существующего фото папка не перенимает.
func TestBulkloadDuplicates(t *testing.T) {
	meta := []byte(`{"album":"a"}`)
	src := t.TempDir()
	add := func(rel string, n int) {
		writeFile(t, filepath.Join(src, filepath.FromSlash(rel)+".jpg"), testJPEG(t, n))
		writeFile(t, filepath.Join(src, filepath.FromSlash(rel)+".json"), meta)
	}
	const a, b, c, d, e = 1, 2, 3, 4, 5 // разные картинки
	add("d1/x1", a)
	add("d1/x2", b)
	add("d1/x3", a) // дубль внутри своей папки
	add("d2/y1", a) // первый файл папки - дубль: группа папки d1 не перенимается
	add("d2/y2", c)
	add("d2/y3", b)
	add("d3/z1", a) // папка целиком из дублей
	add("d3/z2", b)

	url, store := testServer(t)
	// один поток: папки идут по порядку, поэтому «первым» загружен всегда файл из d1
	cfg := config{dir: src, url: url, token: testToken, out: filepath.Join(t.TempDir(), "log.jsonl"), workers: 1}
	var out bytes.Buffer
	s, err := run(context.Background(), cfg, &out, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s.ok != 3 || s.dup != 5 || s.failed != 0 {
		t.Fatalf("сводка: %+v", s)
	}
	if !strings.Contains(out.String(), "уже в хранилище 5") {
		t.Fatalf("в сводке нет числа дублей: %s", out.String())
	}
	if n := countFiles(t, store); n != 3 {
		t.Fatalf("в хранилище %d картинок, ожидалось 3", n)
	}
	j, err := readLog(cfg.out)
	if err != nil {
		t.Fatal(err)
	}
	if len(j) != 8 {
		t.Fatalf("в журнале %d строк, ожидалось 8: %v", len(j), j)
	}
	x1, x2, y2 := j["d1/x1.jpg"], j["d1/x2.jpg"], j["d2/y2.jpg"]
	if x1.Dup || x2.Dup || y2.Dup || x1.Group == 0 || x2.Group != x1.Group {
		t.Fatalf("новые файлы: %+v %+v %+v", x1, x2, y2)
	}
	if y2.Group == x1.Group {
		t.Fatalf("папка d2 переняла группу d1 (%d) у дубля", y2.Group)
	}
	for img, want := range map[string]logRec{
		"d1/x3.jpg": x1, "d2/y1.jpg": x1, "d2/y3.jpg": x2, "d3/z1.jpg": x1, "d3/z2.jpg": x2,
	} {
		got := j[img]
		if !got.Dup || got.ID != want.ID || got.Group != want.Group {
			t.Fatalf("%s: %+v, ожидался дубль %s в группе %d", img, got, want.ID, want.Group)
		}
	}
	// в строке журнала поле "dup": true, у новых файлов его нет
	raw, _ := os.ReadFile(cfg.out)
	if strings.Count(string(raw), `"dup":true`) != 5 || strings.Contains(string(raw), `"dup":false`) {
		t.Fatalf("журнал: %s", raw)
	}

	// продолжение: строки dup пропускаются; новый файл d2 попадает в группу y2, а не в группу дубля y1;
	// новый файл d3 (там были только дубли) получает новую группу
	add("d2/y4", d)
	add("d3/z3", e)
	if s, err = run(context.Background(), cfg, io.Discard, io.Discard); err != nil || s.ok != 2 || s.skipped != 8 || s.dup != 0 {
		t.Fatalf("продолжение: %v %+v", err, s)
	}
	j, _ = readLog(cfg.out)
	if j["d2/y4.jpg"].Group != y2.Group {
		t.Fatalf("y4 в группе %d, ожидалась %d (группа y2)", j["d2/y4.jpg"].Group, y2.Group)
	}
	if g := j["d3/z3.jpg"].Group; g == 0 || g == x1.Group || g == y2.Group {
		t.Fatalf("новый файл папки из одних дублей должен получить новую группу, получено %d", g)
	}
}

// TestRealOutput загружает настоящую папку с фото во встроенный сервер (метаданные в памяти, файлы на диск
// во временную папку): проверяет, что сервер принимает все реальные файлы. В базу ничего не пишется.
//
//	$env:PHOTOSTORE_REAL_OUTPUT = "D:/Photos"; go test ./cmd/bulkload -run RealOutput -v
func TestRealOutput(t *testing.T) {
	dir := os.Getenv("PHOTOSTORE_REAL_OUTPUT")
	if dir == "" {
		t.Skip("PHOTOSTORE_REAL_OUTPUT не задан")
	}
	url, store := testServer(t)
	var out, errs bytes.Buffer
	cfg := config{dir: dir, url: url, token: testToken, out: filepath.Join(t.TempDir(), "log.jsonl"), workers: 4}
	s, err := run(context.Background(), cfg, &out, &errs)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + out.String())
	if s.failed > 0 {
		t.Errorf("не загружено %d файлов:\n%s", s.failed, errs.String())
	}
	if n := countFiles(t, store); n != s.ok {
		t.Errorf("в хранилище %d картинок, загружено %d", n, s.ok)
	}
}

// flakyServer - настоящий сервер, перед которым первые fails запросов получают 503 (БД недоступна).
func flakyServer(t *testing.T, fails int32) (url, storeDir string, requests *atomic.Int32) {
	t.Helper()
	storeDir = t.TempDir()
	files, err := filestore.Open(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	h := api.New(api.Options{
		APIToken: testToken, MaxUploadBytes: 20 << 20, MaxMetaBytes: 256 << 10, MaxImagePixels: 80_000_000,
	}, files, metastore.NewMemory(), slog.New(slog.NewTextHandler(io.Discard, nil))).Handler()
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
	return ts.URL, storeDir, requests
}

// Кратковременная недоступность БД (503) не теряет файлы и не разбивает папку на несколько групп.
func TestBulkloadRetry(t *testing.T) {
	src := t.TempDir()
	for i := range 3 {
		writeFile(t, filepath.Join(src, "a", fmt.Sprintf("%d.jpg", i)), testJPEG(t, 100+i))
	}
	url, store, requests := flakyServer(t, 4)
	logPath := filepath.Join(t.TempDir(), "log.jsonl")
	cfg := config{dir: src, url: url, token: testToken, out: logPath, workers: 1,
		retryFor: 10 * time.Second, retryBase: time.Millisecond}
	var errs bytes.Buffer
	s, err := run(context.Background(), cfg, io.Discard, &errs)
	if err != nil {
		t.Fatal(err)
	}
	if s.ok != 3 || s.failed != 0 || s.stopped != "" || countFiles(t, store) != 3 {
		t.Fatalf("загружено %d, ошибок %d, остановка %q, файлов %d\n%s", s.ok, s.failed, s.stopped, countFiles(t, store), errs.String())
	}
	if requests.Load() != 7 || !strings.Contains(errs.String(), "повтор через") {
		t.Fatalf("запросов %d, ожидалось 7 (4 отказа + 3 загрузки)\n%s", requests.Load(), errs.String())
	}
	done, _ := readLog(logPath)
	groups := map[int64]bool{}
	for _, rec := range done {
		groups[rec.Group] = true
	}
	if len(done) != 3 || len(groups) != 1 {
		t.Fatalf("журнал: %v", done)
	}
}

// Сервер недоступен дольше -retry-for: загрузка останавливается на первом же файле, а не перебирает остальные.
func TestBulkloadStopsWhenServerDown(t *testing.T) {
	src := t.TempDir()
	for i := range 5 {
		writeFile(t, filepath.Join(src, fmt.Sprintf("d%d", i), "x.jpg"), testJPEG(t, 200+i))
	}
	for _, c := range []struct {
		name   string
		url    func() string
		status string
	}{
		{"503", func() string { u, _, _ := flakyServer(t, 1<<30); return u }, "503"},
		{"сервер не запущен", func() string {
			ts := httptest.NewServer(http.NotFoundHandler())
			ts.Close()
			return ts.URL
		}, "сеть"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := config{dir: src, url: c.url(), token: testToken, out: filepath.Join(t.TempDir(), "log.jsonl"),
				workers: 1, retryFor: 50 * time.Millisecond, retryBase: 10 * time.Millisecond}
			var out bytes.Buffer
			s, err := run(context.Background(), cfg, &out, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if s.ok != 0 || s.failed != 1 || s.byStatus[c.status] != 1 || s.stopped == "" ||
				!strings.Contains(out.String(), "остановлено: сервер недоступен") {
				t.Fatalf("загружено %d, ошибок %d %v, остановка %q\n%s", s.ok, s.failed, s.byStatus, s.stopped, out.String())
			}
		})
	}
}
