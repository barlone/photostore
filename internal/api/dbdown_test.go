package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"photostore-api-gate/internal/filestore"
	"photostore-api-gate/internal/metastore"
)

// flakyStore имитирует недоступную БД: заданные ошибки возвращаются вместо обращения к Memory.
type flakyStore struct {
	*metastore.Memory
	findErr, getErr, listErr, pingErr error
	insertErr                         error // Insert ничего не сохраняет и возвращает эту ошибку
	// commitLost - Insert сохраняет строку, но возвращает ErrCommitUnknown (COMMIT прошёл, ответ потерян)
	commitLost bool
}

var errDown = fmt.Errorf("%w: dial tcp 10.0.0.1:5432: connect: connection refused", metastore.ErrUnavailable)

func (f *flakyStore) FindSHA256(ctx context.Context, sha string) (metastore.PhotoRef, error) {
	if f.findErr != nil {
		return metastore.PhotoRef{}, f.findErr
	}
	return f.Memory.FindSHA256(ctx, sha)
}

func (f *flakyStore) Get(ctx context.Context, id uuid.UUID) (*metastore.Record, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.Memory.Get(ctx, id)
}

func (f *flakyStore) ListGroup(ctx context.Context, g int64, withFace bool) ([]metastore.Record, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.Memory.ListGroup(ctx, g, withFace)
}

func (f *flakyStore) Ping(ctx context.Context) error { return f.pingErr }

func (f *flakyStore) Insert(ctx context.Context, r *metastore.Record) error {
	if f.insertErr != nil {
		return f.insertErr
	}
	if err := f.Memory.Insert(ctx, r); err != nil {
		return err
	}
	if f.commitLost {
		return fmt.Errorf("%w (%w): unexpected EOF", metastore.ErrCommitUnknown, metastore.ErrUnavailable)
	}
	return nil
}

func newFlakyEnv(t *testing.T) (*env, *flakyStore) {
	t.Helper()
	root := t.TempDir()
	files, err := filestore.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	fs := &flakyStore{Memory: metastore.NewMemory()}
	srv := New(Options{APIToken: token, MaxUploadBytes: 1 << 20, MaxFaceSearchBytes: 1024, MaxImagePixels: 1_000_000},
		files, fs, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return &env{t: t, h: srv.Handler(), meta: fs.Memory, root: root}, fs
}

func expectUnavailable(t *testing.T, rec interface {
	Result() *http.Response
}, body string) {
	t.Helper()
	res := rec.Result()
	if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") == "" {
		t.Fatalf("ожидался 503 с Retry-After, получено %d (Retry-After %q): %s",
			res.StatusCode, res.Header.Get("Retry-After"), body)
	}
}

// Пока БД недоступна, все методы отвечают 503 с Retry-After (временная ошибка, а не 500),
// а после восстановления работают как обычно.
func TestDatabaseUnavailable(t *testing.T) {
	e, fs := newFlakyEnv(t)
	id, group := e.upload("")

	fs.findErr, fs.getErr, fs.listErr, fs.pingErr, fs.insertErr = errDown, errDown, errDown, errDown, errDown
	for _, path := range []string{"/photos/" + id, "/photos/" + id + "/meta", fmt.Sprintf("/groups/%d", group), "/health"} {
		rec := e.get(path)
		expectUnavailable(t, rec, rec.Body.String())
		if path != "/health" && !strings.Contains(rec.Body.String(), unavailableDetail) {
			t.Fatalf("%s: %s", path, rec.Body)
		}
	}

	// загрузка: отказ на быстрой проверке дубля - картинка не записывается
	img := makeJPEG(t, 10, 10)
	rec := e.do(uploadReq(part{"file", "a.jpg", string(img)}))
	expectUnavailable(t, rec, rec.Body.String())
	if n := countJPEG(t, e.root); n != 1 {
		t.Fatalf("в хранилище %d картинок, ожидалась 1", n)
	}
	// отказ в Insert (строка точно не сохранена) - записанная картинка удаляется
	fs.findErr = nil
	rec = e.do(uploadReq(part{"file", "a.jpg", string(img)}))
	expectUnavailable(t, rec, rec.Body.String())
	if n := countJPEG(t, e.root); n != 1 {
		t.Fatalf("после отказа Insert в хранилище %d картинок, ожидалась 1", n)
	}

	// БД вернулась
	fs.findErr, fs.getErr, fs.listErr, fs.pingErr, fs.insertErr = nil, nil, nil, nil, nil
	expect(t, e.get("/photos/"+id), http.StatusOK)
	expect(t, e.get("/health"), http.StatusOK)
	expect(t, e.do(uploadReq(part{"file", "a.jpg", string(img)})), http.StatusCreated)
}

// Обрыв связи во время COMMIT: строка могла сохраниться. Картинку удалять нельзя ни в каком случае;
// если строка прочиталась - это обычный успех (201).
func TestCommitUnknown(t *testing.T) {
	t.Run("строка сохранена", func(t *testing.T) {
		e, fs := newFlakyEnv(t)
		fs.commitLost = true
		rec := e.do(uploadReq(part{"facesearch", "", okFace}, part{"file", "a.jpg", string(makeJPEG(t, 10, 10))}))
		expect(t, rec, http.StatusCreated)
		got := decode[struct {
			ID    string `json:"id"`
			Group int64  `json:"group"`
		}](t, rec)
		if got.Group < 1 || rec.Header().Get("Location") != "/photos/"+got.ID {
			t.Fatalf("ответ: %s", rec.Body)
		}
		fs.commitLost = false
		expect(t, e.get("/photos/"+got.ID), http.StatusOK) // файл на месте
	})

	t.Run("неизвестно", func(t *testing.T) {
		e, fs := newFlakyEnv(t)
		fs.insertErr = fmt.Errorf("%w (%w): timeout", metastore.ErrCommitUnknown, metastore.ErrUnavailable)
		fs.getErr = errDown // проверить строку тоже не удаётся
		img := makeJPEG(t, 10, 10)
		rec := e.do(uploadReq(part{"file", "a.jpg", string(img)}))
		expectUnavailable(t, rec, rec.Body.String())
		if n := countJPEG(t, e.root); n != 1 {
			t.Fatalf("картинка удалена (или не записана) при неизвестном исходе COMMIT: %d файлов", n)
		}
		// клиент повторяет загрузку, когда БД вернулась: строки не было - фото сохраняется заново
		fs.insertErr, fs.getErr = nil, nil
		expect(t, e.do(uploadReq(part{"file", "a.jpg", string(img)})), http.StatusCreated)
	})
}
