package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"photostore-api-gate/internal/filestore"
	"photostore-api-gate/internal/metastore"
)

const token = "test-token-0123456789"

type env struct {
	t    *testing.T
	h    http.Handler
	meta *metastore.Memory
	root string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	root := t.TempDir()
	files, err := filestore.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	meta := metastore.NewMemory()
	srv := New(Options{
		APIToken: token, MaxUploadBytes: 1 << 20, MaxFaceSearchBytes: 1024, MaxImagePixels: 1_000_000,
	}, files, meta, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return &env{t: t, h: srv.Handler(), meta: meta, root: root}
}

func (e *env) do(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *env) get(path string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	return e.do(req)
}

type part struct{ name, filename, content string }

func uploadReq(parts ...part) *http.Request {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, p := range parts {
		var w io.Writer
		if p.filename != "" {
			w, _ = mw.CreateFormFile(p.name, p.filename)
		} else {
			w, _ = mw.CreateFormField(p.name)
		}
		_, _ = io.WriteString(w, p.content)
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/photos", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

// jpegSeq делает картинки makeJPEG разными: одинаковые файлы сервер не принимает (409).
var jpegSeq atomic.Uint32

// makeJPEG - каждый вызов даёт новый файл (номер вызова закодирован чёрными и белыми пикселями).
func makeJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		img.Set(x, x%h, color.RGBA{200, 30, 30, 255})
	}
	n := jpegSeq.Add(1)
	for bit := range 32 {
		c := color.RGBA{0, 0, 0, 255}
		if n&(1<<bit) != 0 {
			c = color.RGBA{255, 255, 255, 255}
		}
		img.Set(bit%w, h-1-bit/w%h, c)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("ответ не JSON: %v: %s", err, rec.Body)
	}
	return v
}

func expect(t *testing.T, rec *httptest.ResponseRecorder, status int) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("код %d, ожидался %d: %s", rec.Code, status, rec.Body)
	}
}

// okFace - какой-нибудь допустимый facesearch.
const okFace = `{"album":"отпуск"}`

func TestUploadAndRead(t *testing.T) {
	e := newEnv(t)
	img := makeJPEG(t, 120, 80)
	meta := `{"type":"portrait","album":"Отпуск <2026>","n":12345678901234567890,` +
		`"exif":{"camera":"X100","taken":"09.11.2026","gps":[55.75,37.50]},"tags":["море","закат"]}`
	rec := e.do(uploadReq(part{"facesearch", "", meta}, part{"file", "IMG_0107.jpg", string(img)}))
	expect(t, rec, http.StatusCreated)

	up := decode[map[string]any](t, rec)
	id := up["id"].(string)
	sum := sha256.Sum256(img)
	if up["sha256"] != hex.EncodeToString(sum[:]) || up["width"] != 120.0 || up["height"] != 80.0 ||
		up["size_bytes"] != float64(len(img)) {
		t.Fatalf("неверный ответ: %v", up)
	}
	if rec.Header().Get("Location") != "/photos/"+id {
		t.Fatalf("Location = %q", rec.Header().Get("Location"))
	}
	if !strings.HasSuffix(up["created_at"].(string), "+00:00") {
		t.Fatalf("created_at = %v", up["created_at"])
	}

	// метаданные: служебные колонки + весь JSON клиента без потерь (в т.ч. большое число, кириллица и <>)
	rec = e.get("/photos/" + id + "/meta")
	expect(t, rec, http.StatusOK)
	got := decode[struct {
		ID         string          `json:"id"`
		File       string          `json:"file"`
		Group      int64           `json:"group"`
		FaceSearch json.RawMessage `json:"facesearch"`
	}](t, rec)
	if got.ID != id || got.Group < 1 {
		t.Fatalf("неверные метаданные: %s", rec.Body)
	}
	// ровно эти ключи: колонок документа (doctype, docnum, person_*) здесь нет
	keys := decode[map[string]json.RawMessage](t, rec)
	wantKeys := []string{"id", "file", "group", "sha256", "size_bytes", "width", "height", "created_at", "facesearch"}
	if len(keys) != len(wantKeys) {
		t.Fatalf("ключи /meta: %s", rec.Body)
	}
	for _, k := range wantKeys {
		if _, has := keys[k]; !has {
			t.Fatalf("в /meta нет ключа %q: %s", k, rec.Body)
		}
	}
	// facesearch хранится целиком: ничего не вынесено и не выброшено, числа не искажены
	var wantMeta, gotMeta any
	for src, dst := range map[string]*any{meta: &wantMeta, string(got.FaceSearch): &gotMeta} {
		dec := json.NewDecoder(strings.NewReader(src))
		dec.UseNumber()
		if err := dec.Decode(dst); err != nil {
			t.Fatalf("разбор %s: %v", src, err)
		}
	}
	if !reflect.DeepEqual(gotMeta, wantMeta) {
		t.Fatalf("facesearch искажена: %s", got.FaceSearch)
	}
	if !bytes.Contains(got.FaceSearch, []byte(`12345678901234567890`)) || !bytes.Contains(got.FaceSearch, []byte(`"Отпуск <2026>"`)) {
		t.Fatalf("facesearch перекодирована с потерями: %s", got.FaceSearch)
	}

	// картинка отдаётся байт в байт
	rec = e.get("/photos/" + id)
	expect(t, rec, http.StatusOK)
	if !bytes.Equal(rec.Body.Bytes(), img) || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("картинка искажена (%d байт, %s)", rec.Body.Len(), rec.Header().Get("Content-Type"))
	}
	etag := rec.Header().Get("ETag")
	if etag != `"`+hex.EncodeToString(sum[:])+`"` {
		t.Fatalf("ETag = %q", etag)
	}
	expect(t, e.get("/photos/"+id, "If-None-Match", etag), http.StatusNotModified)

	rec = e.get("/photos/"+id, "Range", "bytes=0-9")
	expect(t, rec, http.StatusPartialContent)
	if !bytes.Equal(rec.Body.Bytes(), img[:10]) {
		t.Fatal("неверный диапазон")
	}

	// файл лежит в store/ГГГГ/ММ/XX/YY/<uuid>.jpg, и photos.file указывает именно на него
	matches, _ := filepath.Glob(filepath.Join(e.root, "*", "*", id[32:34], id[34:36], id+".jpg"))
	if len(matches) != 1 {
		t.Fatalf("файл не найден в раскладке ГГГГ/ММ/XX/YY: %v", matches)
	}
	if want := filepath.ToSlash(strings.TrimPrefix(matches[0], e.root+string(filepath.Separator))); got.File != want {
		t.Fatalf("file = %q, ожидалось %q", got.File, want)
	}
}

// upload загружает фото (с полем group, если groupField не пустой) и возвращает id и group из ответа.
func (e *env) upload(groupField string) (id string, group int64) {
	e.t.Helper()
	parts := []part{{"facesearch", "", okFace}}
	if groupField != "" {
		parts = append(parts, part{"group", "", groupField})
	}
	parts = append(parts, part{"file", "a.jpg", string(makeJPEG(e.t, 10, 10))})
	rec := e.do(uploadReq(parts...))
	expect(e.t, rec, http.StatusCreated)
	up := decode[struct {
		ID    string `json:"id"`
		Group int64  `json:"group"`
	}](e.t, rec)
	return up.ID, up.Group
}

func TestGroup(t *testing.T) {
	e := newEnv(t)

	// без group фото получает новую группу
	idA, g1 := e.upload("")
	if g1 < 1 {
		t.Fatalf("group = %d", g1)
	}
	// остальные фото группы передают этот номер и остаются в той же группе
	idB, gB := e.upload(strconv.FormatInt(g1, 10))
	if gB != g1 {
		t.Fatalf("group второго фото %d, ожидалась %d", gB, g1)
	}
	// пустое поле - как отсутствующее: новая группа
	_, g2 := e.upload(" ")
	if g2 == g1 || g2 < 1 {
		t.Fatalf("пустой group дал группу %d (первая %d)", g2, g1)
	}
	// в метаданных группа та же, что вернула загрузка
	for id, want := range map[string]int64{idA: g1, idB: g1} {
		got := decode[struct {
			Group int64 `json:"group"`
		}](t, e.get("/photos/"+id+"/meta"))
		if got.Group != want {
			t.Fatalf("/meta %s: group %d, ожидался %d", id, got.Group, want)
		}
	}

	// несуществующая группа отклоняется, картинка не остаётся
	before := countJPEG(t, e.root)
	rec := e.do(uploadReq(part{"facesearch", "", okFace}, part{"group", "", strconv.FormatInt(g2+100, 10)},
		part{"file", "a.jpg", string(makeJPEG(t, 10, 10))}))
	expect(t, rec, http.StatusUnprocessableEntity)
	if !strings.Contains(decode[map[string]string](t, rec)["detail"], "group") {
		t.Fatalf("в detail нет group: %s", rec.Body)
	}
	if after := countJPEG(t, e.root); after != before {
		t.Fatalf("после отказа в хранилище %d картинок, было %d", after, before)
	}
}

func TestGetGroup(t *testing.T) {
	e := newEnv(t)
	meta := `{"album":"Отпуск","exif":{"camera":"X100"}}`
	up := func(group string, extra ...part) string {
		parts := []part{{"facesearch", "", meta}, {"file", "a.jpg", string(makeJPEG(t, 10, 10))}}
		if group != "" {
			parts = append(parts, part{"group", "", group})
		}
		rec := e.do(uploadReq(append(parts, extra...)...))
		expect(t, rec, http.StatusCreated)
		return decode[struct {
			ID    string `json:"id"`
			Group int64  `json:"group"`
		}](t, rec).ID
	}
	idA := up("")
	g := decode[struct {
		Group int64 `json:"group"`
	}](t, e.get("/photos/"+idA+"/meta")).Group
	gs := strconv.FormatInt(g, 10)
	idB := up(gs)
	idC := up(gs)
	idOther := up("") // отдельная группа

	rec := e.get("/groups/" + gs)
	expect(t, rec, http.StatusOK)
	got := decode[struct {
		Group  int64 `json:"group"`
		Count  int   `json:"count"`
		Photos []struct {
			ID         string          `json:"id"`
			SizeBytes  int64           `json:"size_bytes"`
			Width      int             `json:"width"`
			CreatedAt  string          `json:"created_at"`
			FaceSearch json.RawMessage `json:"facesearch"`
		} `json:"photos"`
	}](t, rec)
	// в элементах нет file, group, sha256 и facesearch (group есть только на верхнем уровне)
	var raw struct {
		Photos []map[string]json.RawMessage `json:"photos"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, sc := range raw.Photos {
		for _, k := range []string{"file", "group", "sha256", "facesearch", "doctype", "docnum"} {
			if _, has := sc[k]; has {
				t.Fatalf("в элементе группы есть ключ %q: %v", k, sc)
			}
		}
		for _, k := range []string{"id", "size_bytes", "width", "height", "created_at"} {
			if _, has := sc[k]; !has {
				t.Fatalf("в элементе группы нет ключа %q: %v", k, sc)
			}
		}
	}
	if got.Group != g || got.Count != 3 || len(got.Photos) != 3 {
		t.Fatalf("группа %d: %s", g, rec.Body)
	}
	// порядок загрузки, и только своя группа
	for i, want := range []string{idA, idB, idC} {
		s := got.Photos[i]
		if s.ID != want || s.SizeBytes == 0 || s.Width != 10 || len(s.FaceSearch) != 0 ||
			!strings.HasSuffix(s.CreatedAt, "+00:00") {
			t.Fatalf("фото %d группы: %+v", i, s)
		}
	}
	for _, s := range got.Photos {
		if s.ID == idOther {
			t.Fatal("в группе фото другой группы")
		}
	}

	// facesearch: по умолчанию и при facesearch=no его нет в ответе вообще; при facesearch=yes есть у каждого фото
	for _, q := range []string{"", "?facesearch=no", "?facesearch=NO", "?facesearch="} {
		if body := e.get("/groups/" + gs + q).Body.String(); strings.Contains(body, `"facesearch"`) {
			t.Fatalf("facesearch%q: в ответе есть facesearch: %s", q, body)
		}
	}
	for _, q := range []string{"?facesearch=yes", "?facesearch=YES"} {
		rec := e.get("/groups/" + gs + q)
		expect(t, rec, http.StatusOK)
		with := decode[struct {
			Photos []struct {
				FaceSearch json.RawMessage `json:"facesearch"`
			} `json:"photos"`
		}](t, rec)
		if len(with.Photos) != 3 {
			t.Fatalf("%s: %d фото", q, len(with.Photos))
		}
		for _, s := range with.Photos {
			if !bytes.Contains(s.FaceSearch, []byte(`"album":"Отпуск"`)) {
				t.Fatalf("%s: facesearch = %s", q, s.FaceSearch)
			}
		}
	}
	for _, q := range []string{"?facesearch=true", "?facesearch=1", "?facesearch=yes,no", "?sha256=true", "?sha256=1", "?facesearch=yes&sha256=maybe"} {
		expect(t, e.get("/groups/"+gs+q), http.StatusUnprocessableEntity)
	}

	// sha256: по умолчанию нет, при sha256=yes равен хешу из /meta, не зависит от facesearch
	for _, q := range []string{"", "?sha256=no", "?sha256=", "?facesearch=yes"} {
		if body := e.get("/groups/" + gs + q).Body.String(); strings.Contains(body, `"sha256"`) {
			t.Fatalf("sha256%q: в ответе есть sha256: %s", q, body)
		}
	}
	for _, q := range []string{"?sha256=yes", "?sha256=YES", "?sha256=yes&facesearch=no", "?facesearch=yes&sha256=yes"} {
		rec := e.get("/groups/" + gs + q)
		expect(t, rec, http.StatusOK)
		withSHA := decode[struct {
			Photos []struct {
				ID         string          `json:"id"`
				SHA256     string          `json:"sha256"`
				FaceSearch json.RawMessage `json:"facesearch"`
			} `json:"photos"`
		}](t, rec)
		if len(withSHA.Photos) != 3 {
			t.Fatalf("%s: %d фото", q, len(withSHA.Photos))
		}
		for _, s := range withSHA.Photos {
			want := decode[struct {
				SHA256 string `json:"sha256"`
			}](t, e.get("/photos/"+s.ID+"/meta")).SHA256
			if len(want) != 64 || s.SHA256 != want {
				t.Fatalf("%s: sha256 = %q, ожидался %q", q, s.SHA256, want)
			}
			if hasFace := len(s.FaceSearch) > 0; hasFace != strings.Contains(q, "facesearch=yes") {
				t.Fatalf("%s: facesearch присутствует = %v", q, hasFace)
			}
		}
	}
	// /meta отдаёт facesearch всегда
	if body := e.get("/photos/" + idA + "/meta").Body.String(); !strings.Contains(body, `"facesearch"`) {
		t.Fatalf("/meta без facesearch: %s", body)
	}

	// группа из одного фото, у других фото своя
	other := decode[struct {
		Group int64 `json:"group"`
	}](t, e.get("/photos/"+idOther+"/meta")).Group
	one := decode[struct{ Count int }](t, e.get("/groups/"+strconv.FormatInt(other, 10)))
	if one.Count != 1 {
		t.Fatalf("count = %d, ожидался 1", one.Count)
	}

	expect(t, e.get("/groups/"+strconv.FormatInt(g+1000, 10)), http.StatusNotFound)
	for _, bad := range []string{"abc", "0", "-3", "1.5", "99999999999999999999"} {
		expect(t, e.get("/groups/"+bad), http.StatusUnprocessableEntity)
	}

	// без токена
	req := httptest.NewRequest(http.MethodGet, "/groups/"+gs, nil)
	expect(t, e.do(req), http.StatusUnauthorized)
}

func countJPEG(t *testing.T, root string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".jpg") {
			n++
		}
		return nil
	})
	return n
}

// TestUploadOptionalFaceSearch: facesearch необязателен. Без поля и с пустым полем facesearch - null (и в /meta, и в группе
// при ?facesearch=yes), пустой объект остаётся пустым объектом.
func TestUploadOptionalFaceSearch(t *testing.T) {
	e := newEnv(t)
	for name, c := range map[string]struct {
		parts []part
		want  string
	}{
		"без facesearch":     {nil, "null"},
		"пустой facesearch":  {[]part{{"facesearch", "", ""}}, "null"},
		"facesearch пробелы": {[]part{{"facesearch", "", " \n"}}, "null"},
		"пустой объект":      {[]part{{"facesearch", "", " {} "}}, "{}"},
	} {
		rec := e.do(uploadReq(append(c.parts, part{"file", "a.jpg", string(makeJPEG(t, 10, 10))})...))
		expect(t, rec, http.StatusCreated)
		up := decode[struct {
			ID    string `json:"id"`
			Group int64  `json:"group"`
		}](t, rec)
		m := decode[map[string]json.RawMessage](t, e.get("/photos/"+up.ID+"/meta"))
		if string(m["facesearch"]) != c.want {
			t.Fatalf("%s: facesearch = %s, ожидалось %s", name, m["facesearch"], c.want)
		}
		g := decode[struct {
			Photos []map[string]json.RawMessage `json:"photos"`
		}](t, e.get("/groups/"+strconv.FormatInt(up.Group, 10)+"?facesearch=yes"))
		if len(g.Photos) != 1 || string(g.Photos[0]["facesearch"]) != c.want {
			t.Fatalf("%s: facesearch в группе = %v, ожидалось %s", name, g.Photos, c.want)
		}
	}
}

func TestUploadRejected(t *testing.T) {
	e := newEnv(t)
	img := string(makeJPEG(t, 50, 50))
	cases := []struct {
		name   string
		req    *http.Request
		status int
	}{
		{"нет файла", uploadReq(part{"facesearch", "", okFace}), 422},
		{"не JPEG", uploadReq(part{"facesearch", "", okFace}, part{"file", "a.png", "\x89PNG\r\n\x1a\nxxxx"}), 422},
		{"обрезанный JPEG", uploadReq(part{"facesearch", "", okFace}, part{"file", "a.jpg", img[:len(img)-40]}), 422},
		{"JPEG без EOI", uploadReq(part{"facesearch", "", okFace}, part{"file", "a.jpg", img[:len(img)-2]}), 422},
		{"слишком много пикселей", uploadReq(part{"facesearch", "", okFace}, part{"file", "a.jpg", string(makeJPEG(t, 1100, 1000))}), 422},
		{"старое поле meta", uploadReq(part{"meta", "", okFace}, part{"file", "a.jpg", img}), 422},
		{"facesearch не JSON", uploadReq(part{"file", "a.jpg", img}, part{"facesearch", "", `{"a":`}), 422},
		{"facesearch не объект", uploadReq(part{"file", "a.jpg", img}, part{"facesearch", "", `[1,2]`}), 422},
		{"facesearch null", uploadReq(part{"file", "a.jpg", img}, part{"facesearch", "", `null`}), 422},
		{"facesearch строка", uploadReq(part{"file", "a.jpg", img}, part{"facesearch", "", `"фото"`}), 422},
		{"facesearch с хвостом", uploadReq(part{"file", "a.jpg", img}, part{"facesearch", "", `{"type":"a"} {}`}), 422},
		{"facesearch с NUL", uploadReq(part{"file", "a.jpg", img}, part{"facesearch", "", `{"type":"a","a":"x\u0000y"}`}), 422},
		{"facesearch слишком большая", uploadReq(part{"file", "a.jpg", img}, part{"facesearch", "", `{"type":"a","a":"` + strings.Repeat("x", 2000) + `"}`}), 413},
		{"файл слишком большой", uploadReq(part{"facesearch", "", okFace}, part{"file", "a.jpg", strings.Repeat("x", 1<<20+1)}), 413},
		{"два файла", uploadReq(part{"facesearch", "", okFace}, part{"file", "a.jpg", img}, part{"file", "b.jpg", img}), 422},
		{"два facesearch", uploadReq(part{"facesearch", "", okFace}, part{"facesearch", "", okFace}, part{"file", "a.jpg", img}), 422},
		{"group не число", uploadReq(part{"facesearch", "", okFace}, part{"group", "", "abc"}, part{"file", "a.jpg", img}), 422},
		{"group дробный", uploadReq(part{"facesearch", "", okFace}, part{"group", "", "1.5"}, part{"file", "a.jpg", img}), 422},
		{"group ноль", uploadReq(part{"facesearch", "", okFace}, part{"group", "", "0"}, part{"file", "a.jpg", img}), 422},
		{"group отрицательный", uploadReq(part{"facesearch", "", okFace}, part{"group", "", "-5"}, part{"file", "a.jpg", img}), 422},
		{"group слишком длинный", uploadReq(part{"facesearch", "", okFace}, part{"group", "", strings.Repeat("9", 40)}, part{"file", "a.jpg", img}), 413},
		{"group не существует", uploadReq(part{"facesearch", "", okFace}, part{"group", "", "999"}, part{"file", "a.jpg", img}), 422},
		{"два group", uploadReq(part{"facesearch", "", okFace}, part{"group", "", "1"}, part{"group", "", "1"}, part{"file", "a.jpg", img}), 422},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := e.do(c.req)
			expect(t, rec, c.status)
			if decode[map[string]string](t, rec)["detail"] == "" {
				t.Fatal("нет detail")
			}
		})
	}

	req := httptest.NewRequest(http.MethodPost, "/photos", strings.NewReader(img))
	req.Header.Set("Content-Type", "image/jpeg")
	req.Header.Set("Authorization", "Bearer "+token)
	expect(t, e.do(req), http.StatusUnsupportedMediaType)

	// ни один отклонённый запрос не оставил файлов
	assertNoImages(t, e.root)
}

func TestInsertFailureRemovesImage(t *testing.T) {
	e := newEnv(t)
	e.meta.Fail = errors.New("БД упала")
	expect(t, e.do(uploadReq(part{"facesearch", "", okFace}, part{"file", "a.jpg", string(makeJPEG(t, 10, 10))})), http.StatusInternalServerError)
	assertNoImages(t, e.root)

	e.meta.Fail = metastore.ErrInvalidMeta
	expect(t, e.do(uploadReq(part{"facesearch", "", okFace}, part{"file", "a.jpg", string(makeJPEG(t, 10, 10))})), http.StatusUnprocessableEntity)
	assertNoImages(t, e.root)
}

func assertNoImages(t *testing.T, root string) {
	t.Helper()
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("лишний файл в хранилище: %s", path)
		}
		return nil
	})
}

func TestAuth(t *testing.T) {
	e := newEnv(t)
	for _, auth := range []string{"", "Bearer", "Bearer wrong-token-0123456789", "Basic " + token, token} {
		req := httptest.NewRequest(http.MethodGet, "/photos/0199c1a2-0000-7000-8000-000000000000/meta", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := e.do(req)
		expect(t, rec, http.StatusUnauthorized)
		if rec.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Fatal("нет WWW-Authenticate")
		}
	}
	// схема без учёта регистра
	req := httptest.NewRequest(http.MethodGet, "/photos/0199c1a2-0000-7000-8000-000000000000/meta", nil)
	req.Header.Set("Authorization", "bearer "+token)
	expect(t, e.do(req), http.StatusNotFound)

	// /health без авторизации
	rec := e.do(httptest.NewRequest(http.MethodGet, "/health", nil))
	expect(t, rec, http.StatusOK)
	if decode[map[string]string](t, rec)["status"] != "ok" {
		t.Fatal(rec.Body)
	}
}

func TestNotFound(t *testing.T) {
	e := newEnv(t)
	expect(t, e.get("/photos/0199c1a2-0000-7000-8000-000000000000"), http.StatusNotFound)
	expect(t, e.get("/photos/0199c1a2-0000-7000-8000-000000000000/meta"), http.StatusNotFound)
	expect(t, e.get("/photos/not-a-uuid"), http.StatusUnprocessableEntity)
	expect(t, e.get("/nothing"), http.StatusNotFound)
}

// dupAnswer - тело ответа 409.
type dupAnswer struct {
	Detail string `json:"detail"`
	ID     string `json:"id"`
	Group  int64  `json:"group"`
	SHA256 string `json:"sha256"`
}

func expectDuplicate(t *testing.T, rec *httptest.ResponseRecorder, id string, group int64, img []byte) {
	t.Helper()
	expect(t, rec, http.StatusConflict)
	sum := sha256.Sum256(img)
	got := decode[dupAnswer](t, rec)
	want := dupAnswer{Detail: "файл уже есть в хранилище (совпадает sha256)", ID: id, Group: group, SHA256: hex.EncodeToString(sum[:])}
	if got != want {
		t.Fatalf("ответ 409: %+v, ожидался %+v", got, want)
	}
	if loc := rec.Header().Get("Location"); loc != "/photos/"+id {
		t.Fatalf("Location = %q", loc)
	}
	// порядок ключей - как в контракте
	if !strings.HasPrefix(rec.Body.String(), `{"detail":`) || !strings.Contains(rec.Body.String(), `,"id":"`+id+`","group":`) {
		t.Fatalf("формат ответа 409: %s", rec.Body)
	}
}

func TestDuplicateUpload(t *testing.T) {
	e := newEnv(t)
	img := makeJPEG(t, 30, 20)
	rec := e.do(uploadReq(part{"facesearch", "", okFace}, part{"file", "a.jpg", string(img)}))
	expect(t, rec, http.StatusCreated)
	first := decode[struct {
		ID    string `json:"id"`
		Group int64  `json:"group"`
	}](t, rec)
	_, other := e.upload("") // другая группа с другим файлом

	// тот же файл: без group, в свою группу, в чужую группу, в несуществующую группу, с другим facesearch
	for _, group := range []string{"", strconv.FormatInt(first.Group, 10), strconv.FormatInt(other, 10), "999"} {
		parts := []part{{"facesearch", "", `{"album":"другой"}`}, {"file", "b.jpg", string(img)}}
		if group != "" {
			parts = append(parts, part{"group", "", group})
		}
		expectDuplicate(t, e.do(uploadReq(parts...)), first.ID, first.Group, img)
	}
	// некорректный запрос с тем же файлом - по-прежнему 422: сначала проверка запроса, потом дубль
	expect(t, e.do(uploadReq(part{"facesearch", "", `[1,2]`}, part{"file", "a.jpg", string(img)})), http.StatusUnprocessableEntity)

	// ничего не сохранено: две картинки, в группе первого фото оно одно, новые группы не выдавались
	if n := countJPEG(t, e.root); n != 2 {
		t.Fatalf("в хранилище %d картинок, ожидалось 2", n)
	}
	if g := decode[struct{ Count int }](t, e.get("/groups/"+strconv.FormatInt(first.Group, 10))); g.Count != 1 {
		t.Fatalf("в группе %d фото, ожидалось 1", g.Count)
	}
	if _, g := e.upload(""); g != other+1 {
		t.Fatalf("следующая новая группа %d, ожидалась %d: отказ 409 не должен расходовать номера", g, other+1)
	}
}

// raceStore пропускает быструю проверку FindSHA256, как будто тот же файл загрузили одновременно:
// дубль ловит только Insert.
type raceStore struct{ *metastore.Memory }

func (raceStore) FindSHA256(context.Context, string) (metastore.PhotoRef, error) {
	return metastore.PhotoRef{}, metastore.ErrNotFound
}

func TestDuplicateUploadRace(t *testing.T) {
	root := t.TempDir()
	files, err := filestore.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Options{APIToken: token, MaxUploadBytes: 1 << 20, MaxFaceSearchBytes: 1024, MaxImagePixels: 1_000_000},
		files, raceStore{metastore.NewMemory()}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	e := &env{t: t, h: srv.Handler(), root: root}
	img := makeJPEG(t, 10, 10)
	rec := e.do(uploadReq(part{"facesearch", "", okFace}, part{"file", "a.jpg", string(img)}))
	expect(t, rec, http.StatusCreated)
	first := decode[struct {
		ID    string `json:"id"`
		Group int64  `json:"group"`
	}](t, rec)
	expectDuplicate(t, e.do(uploadReq(part{"facesearch", "", okFace}, part{"file", "a.jpg", string(img)})), first.ID, first.Group, img)
	// записанная до Insert картинка удалена
	if n := countJPEG(t, root); n != 1 {
		t.Fatalf("в хранилище %d картинок, ожидалась 1", n)
	}
}

func TestDuplicatesList(t *testing.T) {
	e := newEnv(t)
	rec := e.get("/duplicates")
	expect(t, rec, http.StatusOK)
	if body := strings.TrimSpace(rec.Body.String()); body != `{"count":0,"duplicates":[]}` {
		t.Fatalf("пустой список дублей: %s", body)
	}

	// дубли, попавшие в таблицу мимо API: кладутся в обход проверки
	idA, gA := e.upload("")
	idB, gB := e.upload("")
	e.upload("") // фото без копий в список не попадает
	shaOf := func(id string) string {
		return decode[struct {
			SHA256 string `json:"sha256"`
		}](t, e.get("/photos/"+id+"/meta")).SHA256
	}
	put := func(sha string, group int64) string {
		id, _ := uuid.NewV7()
		e.meta.Put(metastore.Record{ID: id, File: filestore.Rel(id), SHA256: sha, Group: group})
		return id.String()
	}
	// для B копии кладутся раньше, чем для A, но порядок элементов - по keep.id (A загружен первым)
	b2 := put(shaOf(idB), gA)
	a2 := put(shaOf(idA), gB)
	a3 := put(shaOf(idA), gA)

	rec = e.get("/duplicates")
	expect(t, rec, http.StatusOK)
	type ref struct {
		ID    string `json:"id"`
		Group int64  `json:"group"`
	}
	type dup struct {
		SHA256 string `json:"sha256"`
		Keep   ref    `json:"keep"`
		Drop   []ref  `json:"drop"`
	}
	got := decode[struct {
		Count      int   `json:"count"`
		Duplicates []dup `json:"duplicates"`
	}](t, rec)
	want := []dup{
		{SHA256: shaOf(idA), Keep: ref{idA, gA}, Drop: []ref{{a2, gB}, {a3, gA}}},
		{SHA256: shaOf(idB), Keep: ref{idB, gB}, Drop: []ref{{b2, gA}}},
	}
	if got.Count != 2 || len(got.Duplicates) != 2 {
		t.Fatalf("дубли: %s", rec.Body)
	}
	for i := range want {
		g, w := got.Duplicates[i], want[i]
		if g.SHA256 != w.SHA256 || g.Keep != w.Keep || len(g.Drop) != len(w.Drop) {
			t.Fatalf("элемент %d: %+v, ожидался %+v", i, g, w)
		}
		for j := range w.Drop {
			if g.Drop[j] != w.Drop[j] {
				t.Fatalf("элемент %d, drop %d: %+v, ожидался %+v", i, j, g.Drop[j], w.Drop[j])
			}
		}
	}
	// ровно эти ключи
	var raw struct {
		Duplicates []map[string]json.RawMessage `json:"duplicates"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil || len(raw.Duplicates[0]) != 3 {
		t.Fatalf("ключи элемента: %v %s", err, rec.Body)
	}

	// без токена
	expect(t, e.do(httptest.NewRequest(http.MethodGet, "/duplicates", nil)), http.StatusUnauthorized)
}

func TestProgressiveJPEG(t *testing.T) {
	img := makeJPEG(t, 16, 16)
	if progressiveJPEG(img) {
		t.Fatal("baseline JPEG принят за progressive")
	}
	if got := decodeBytes(img, 100); got != 300 {
		t.Fatalf("оценка памяти baseline: %d", got)
	}
	// тот же файл с заголовком кадра SOF2 вместо SOF0
	i := bytes.Index(img, []byte{0xFF, 0xC0})
	if i < 0 {
		t.Fatal("в файле нет SOF0")
	}
	prog := bytes.Clone(img)
	prog[i+1] = 0xC2
	if !progressiveJPEG(prog) {
		t.Fatal("SOF2 не распознан")
	}
	if got := decodeBytes(prog, 100); got != 1500 {
		t.Fatalf("оценка памяти progressive: %d", got)
	}
	// непонятное считается progressive: оценку памяти нельзя занижать
	for _, data := range [][]byte{nil, {0xFF, 0xD8}, {0xFF, 0xD8, 0, 1, 2, 3}, {0xFF, 0xD8, 0xFF, 0xE0, 0, 0}, img[:i]} {
		if !progressiveJPEG(data) {
			t.Fatalf("%x не считается progressive", data)
		}
	}
}

// Бюджет памяти меньше одной картинки: она берёт его целиком и всё равно проверяется.
func TestDecodeBudgetSmallerThanImage(t *testing.T) {
	files, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Options{APIToken: token, MaxUploadBytes: 1 << 20, MaxFaceSearchBytes: 1024, MaxImagePixels: 1_000_000,
		MaxDecodeBytes: 1, MaxParallelUploads: 1}, files, metastore.NewMemory(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	e := &env{t: t, h: srv.Handler()}
	for range 3 {
		expect(t, e.do(uploadReq(part{"file", "a.jpg", string(makeJPEG(t, 20, 20))})), http.StatusCreated)
	}
}

// slowDupStore - поиск дублей, который не заканчивается, пока его не прервут.
type slowDupStore struct {
	*metastore.Memory
	entered chan struct{}
}

func (s slowDupStore) Duplicates(ctx context.Context) ([]metastore.Duplicate, error) {
	s.entered <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestDuplicatesOneAtATimeAndTimeout(t *testing.T) {
	files, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := slowDupStore{metastore.NewMemory(), make(chan struct{}, 1)}
	srv := New(Options{APIToken: token, MaxUploadBytes: 1 << 20, MaxFaceSearchBytes: 1024, MaxImagePixels: 1_000_000},
		files, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv.dupTimeout = 300 * time.Millisecond
	e := &env{t: t, h: srv.Handler()}

	first := make(chan *httptest.ResponseRecorder)
	go func() { first <- e.get("/duplicates") }()
	<-store.entered

	// второй запрос, пока идёт первый: сразу 503, в БД не идёт
	rec := e.get("/duplicates")
	expect(t, rec, http.StatusServiceUnavailable)
	if rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "уже выполняется") {
		t.Fatalf("ответ на второй запрос: %v %s", rec.Header(), rec.Body)
	}
	// загрузка при этом работает
	expect(t, e.do(uploadReq(part{"file", "a.jpg", string(makeJPEG(t, 10, 10))})), http.StatusCreated)

	// первый прерван по времени
	rec = <-first
	expect(t, rec, http.StatusServiceUnavailable)
	if !strings.Contains(rec.Body.String(), "не уложился") {
		t.Fatalf("ответ на прерванный запрос: %s", rec.Body)
	}
	// место освободилось: следующий запрос снова доходит до поиска
	go func() { first <- e.get("/duplicates") }()
	<-store.entered
	<-first
}
