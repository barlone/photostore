// Package api - HTTP-обработчики хранилища фото.
//
// Методы (кроме /health нужен заголовок "Authorization: Bearer <api_token>"):
//
//	POST /photos            multipart: file=<JPEG>, facesearch=<JSON-объект, необязательно>, group=<номер, необязательно>
//	                        -> 201 {id, group, ...}; без group фото получает новую группу, а её номер из ответа
//	                        передают с остальными фото той же группы;
//	                        файл с уже известным sha256 не сохраняется -> 409 {detail, id, group, sha256}
//	                        с id и группой самого раннего такого фото (и Location на него)
//	GET  /photos/{id}       картинка (поддерживаются Range, If-None-Match, If-Modified-Since)
//	GET  /groups/{n}        {group, count, photos: [...]} - метаданные всех фото группы в порядке загрузки;
//	                        поля facesearch и sha256 - только при ?facesearch=yes и ?sha256=yes
//	GET  /photos/{id}/meta  колонки таблицы photos; "facesearch" - переданный facesearch (null, если его не передавали)
//	GET  /duplicates        {count, duplicates: [{sha256, keep: {id, group}, drop: [{id, group}, ...]}]} -
//	                        дубли, попавшие в таблицу в обход API (удаляет их photostore -dedupe -apply);
//	                        один запрос за раз и не дольше 4 минут, иначе 503
//	GET  /health            проверка живости и доступности БД
//
// Ошибки - JSON {"detail": "..."}, как в scanstore. Если БД недоступна (перезапуск, обрыв сети, таймаут
// запроса), любой метод отвечает 503 с заголовком Retry-After: запрос можно повторить.
package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/semaphore"

	"photostore-api-gate/internal/filestore"
	"photostore-api-gate/internal/metastore"
)

type Options struct {
	APIToken           string
	MaxUploadBytes     int64
	MaxFaceSearchBytes int64
	MaxImagePixels     int64
	MaxParallelJPEG    int // 0 - по числу ядер
	// MaxDecodeBytes - сколько памяти одновременно могут занять проверки JPEG; 0 - DefaultMaxDecodeBytes.
	MaxDecodeBytes int64
	// MaxParallelUploads - сколько загрузок обрабатывается одновременно (остальные ждут); 0 - DefaultMaxParallelUploads.
	MaxParallelUploads int
}

const (
	DefaultMaxDecodeBytes     = 2 << 30
	DefaultMaxParallelUploads = 32
	// duplicatesTimeout - предел поиска дублей через API. Он меньше WriteTimeout сервера (5 минут): ответ,
	// найденный позже, отправить уже нельзя. На большой таблице дубли ищет photostore -dedupe (без предела).
	duplicatesTimeout = 4 * time.Minute
)

type Server struct {
	opt       Options
	tokenHash [sha256.Size]byte
	files     *filestore.Store
	meta      metastore.Store
	log       *slog.Logger
	// Полное декодирование JPEG занимает от 3 (baseline) до 15 (progressive) байт памяти на пиксель.
	// decodeSlots ограничивает число одновременных декодирований (процессор), decodeMem - их общую
	// память: каждая проверка берёт из него свою оценку (decodeBytes), но не больше decodeBudget.
	decodeSlots  chan struct{}
	decodeMem    *semaphore.Weighted
	decodeBudget int64
	// uploadSlots ограничивает число загрузок, тела которых одновременно лежат в памяти.
	uploadSlots chan struct{}
	// dupSlot - поиск дублей (GROUP BY по всей таблице) идёт не больше одного за раз, не дольше dupTimeout.
	dupSlot    chan struct{}
	dupTimeout time.Duration
	// pingNow - проверка БД для /health, идущая прямо сейчас (nil - не идёт); под pingMu.
	pingMu  sync.Mutex
	pingNow *pingCall
}

func New(opt Options, files *filestore.Store, meta metastore.Store, log *slog.Logger) *Server {
	n := opt.MaxParallelJPEG
	if n <= 0 {
		n = runtime.GOMAXPROCS(0)
	}
	budget := opt.MaxDecodeBytes
	if budget <= 0 {
		budget = DefaultMaxDecodeBytes
	}
	uploads := opt.MaxParallelUploads
	if uploads <= 0 {
		uploads = DefaultMaxParallelUploads
	}
	return &Server{
		opt:          opt,
		tokenHash:    sha256.Sum256([]byte(opt.APIToken)),
		files:        files,
		meta:         meta,
		log:          log,
		decodeSlots:  make(chan struct{}, n),
		decodeMem:    semaphore.NewWeighted(budget),
		decodeBudget: budget,
		uploadSlots:  make(chan struct{}, uploads),
		dupSlot:      make(chan struct{}, 1),
		dupTimeout:   duplicatesTimeout,
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("POST /photos", s.auth(http.HandlerFunc(s.addPhoto)))
	mux.Handle("GET /photos/{id}", s.auth(http.HandlerFunc(s.getPhoto)))
	mux.Handle("GET /photos/{id}/meta", s.auth(http.HandlerFunc(s.getMeta)))
	mux.Handle("GET /groups/{group}", s.auth(http.HandlerFunc(s.getGroup)))
	mux.Handle("GET /duplicates", s.auth(http.HandlerFunc(s.getDuplicates)))
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "Not Found")
	})
	return s.accessLog(mux)
}

// auth сравнивает хэши, а не сами токены: время сравнения не зависит и от длины.
func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		got := sha256.Sum256([]byte(strings.TrimSpace(token)))
		if !ok || !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare(got[:], s.tokenHash[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "неверный или отсутствующий токен")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Ответы - порядок и имена полей как в scanstore (только docgroup здесь называется group).
type uploadJSON struct {
	ID        string `json:"id"`
	Group     int64  `json:"group"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	CreatedAt string `json:"created_at"`
}

type recordJSON struct {
	ID        string `json:"id"`
	File      string `json:"file"`
	Group     int64  `json:"group"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	CreatedAt string `json:"created_at"`
	// всегда задан (nil заменяется на null)
	FaceSearch json.RawMessage `json:"facesearch"`
}

// groupPhotoJSON - фото в выдаче группы: без file и group (она на верхнем уровне);
// sha256 и facesearch - только если их просили (?sha256=yes, ?facesearch=yes).
type groupPhotoJSON struct {
	ID         string          `json:"id"`
	SizeBytes  int64           `json:"size_bytes"`
	Width      int             `json:"width"`
	Height     int             `json:"height"`
	CreatedAt  string          `json:"created_at"`
	SHA256     string          `json:"sha256,omitempty"`
	FaceSearch json.RawMessage `json:"facesearch,omitempty"`
}

func newGroupPhotoJSON(rec *metastore.Record, withSHA, withFace bool) groupPhotoJSON {
	r := newRecordJSON(rec)
	out := groupPhotoJSON{
		ID: r.ID, SizeBytes: r.SizeBytes, Width: r.Width, Height: r.Height, CreatedAt: r.CreatedAt,
	}
	if withSHA {
		out.SHA256 = r.SHA256
	}
	if withFace {
		out.FaceSearch = r.FaceSearch
	}
	return out
}

// yesNoParam разбирает необязательный параметр запроса yes/no (регистр не важен): без параметра - false.
// При другом значении сам пишет ответ 422 и возвращает ok == false.
func yesNoParam(w http.ResponseWriter, r *http.Request, name string) (value, ok bool) {
	switch strings.ToLower(r.URL.Query().Get(name)) {
	case "yes":
		return true, true
	case "", "no":
		return false, true
	}
	writeError(w, http.StatusUnprocessableEntity, name+" принимает значения yes или no")
	return false, false
}

// formatTime - формат created_at, общий со scanstore: 2026-10-08T12:00:00+00:00
func formatTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05-07:00") }

func newRecordJSON(rec *metastore.Record) recordJSON {
	out := recordJSON{
		ID: rec.ID.String(), File: rec.File, Group: rec.Group,
		SHA256: rec.SHA256, SizeBytes: rec.SizeBytes, Width: rec.Width, Height: rec.Height,
		CreatedAt: formatTime(rec.CreatedAt), FaceSearch: rec.FaceSearch,
	}
	if out.FaceSearch == nil {
		out.FaceSearch = json.RawMessage("null") // facesearch не передавали: в колонке NULL
	}
	return out
}

func (s *Server) getMeta(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.lookup(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, newRecordJSON(rec))
}

type groupJSON struct {
	Group  int64            `json:"group"`
	Count  int              `json:"count"`
	Photos []groupPhotoJSON `json:"photos"`
}

// getGroup отдаёт метаданные всех фото группы в порядке загрузки (uuid7 растёт со временем).
// facesearch (JSON клиента - он может быть большим) включается только при ?facesearch=yes,
// sha256 - только при ?sha256=yes.
// Картинки по-прежнему забираются по id через GET /photos/{id}.
func (s *Server) getGroup(w http.ResponseWriter, r *http.Request) {
	group, err := strconv.ParseInt(r.PathValue("group"), 10, 64)
	if err != nil || group < 1 {
		writeError(w, http.StatusUnprocessableEntity, "group должен быть целым числом больше нуля")
		return
	}
	withFace, ok := yesNoParam(w, r, "facesearch")
	if !ok {
		return
	}
	withSHA, ok := yesNoParam(w, r, "sha256")
	if !ok {
		return
	}
	recs, err := s.meta.ListGroup(r.Context(), group, withFace)
	if err != nil {
		s.internalError(w, r, "чтение группы", err)
		return
	}
	if len(recs) == 0 {
		writeError(w, http.StatusNotFound, "группа не найдена")
		return
	}
	out := groupJSON{Group: group, Count: len(recs), Photos: make([]groupPhotoJSON, len(recs))}
	for i := range recs {
		out.Photos[i] = newGroupPhotoJSON(&recs[i], withSHA, withFace)
	}
	writeJSON(w, http.StatusOK, out)
}

type photoRefJSON struct {
	ID    string `json:"id"`
	Group int64  `json:"group"`
}

type duplicateGroupJSON struct {
	SHA256 string         `json:"sha256"`
	Keep   photoRefJSON   `json:"keep"`
	Drop   []photoRefJSON `json:"drop"`
}

type duplicatesJSON struct {
	Count      int                  `json:"count"`
	Duplicates []duplicateGroupJSON `json:"duplicates"` // пустой массив, а не null
}

func newPhotoRefJSON(r metastore.PhotoRef) photoRefJSON {
	return photoRefJSON{ID: r.ID.String(), Group: r.Group}
}

// getDuplicates - только чтение: по одному элементу на sha256, у которого больше одного фото.
// keep - самое раннее фото (минимальный id), drop - остальные в порядке id; элементы - в порядке keep.id.
// Внешние базы, хранящие id фото, по этому списку переводят ссылки с drop на keep.
//
// Запрос читает всю таблицу и держит соединение пула, поэтому одновременно идёт только один (второй
// сразу получает 503) и не дольше dupTimeout: иначе несколько таких запросов заняли бы весь пул,
// и загрузки получали бы 503.
func (s *Server) getDuplicates(w http.ResponseWriter, r *http.Request) {
	select {
	case s.dupSlot <- struct{}{}:
		defer func() { <-s.dupSlot }()
	default:
		w.Header().Set("Retry-After", retryAfterSec)
		writeError(w, http.StatusServiceUnavailable, "поиск дублей уже выполняется, повторите запрос позже")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.dupTimeout)
	defer cancel()
	dups, err := s.meta.Duplicates(ctx)
	if err != nil && ctx.Err() == context.DeadlineExceeded && r.Context().Err() == nil {
		s.log.Warn("поиск дублей прерван по времени", "timeout", s.dupTimeout, "err", err)
		writeError(w, http.StatusServiceUnavailable, fmt.Sprintf(
			"поиск дублей не уложился в %s: на большой таблице используйте photostore -dedupe", s.dupTimeout))
		return
	}
	if err != nil {
		s.internalError(w, r, "поиск дублей", err)
		return
	}
	out := duplicatesJSON{Count: len(dups), Duplicates: make([]duplicateGroupJSON, len(dups))}
	for i, d := range dups {
		g := duplicateGroupJSON{SHA256: d.SHA256, Keep: newPhotoRefJSON(d.Keep), Drop: make([]photoRefJSON, len(d.Drop))}
		for j, ref := range d.Drop {
			g.Drop[j] = newPhotoRefJSON(ref)
		}
		out.Duplicates[i] = g
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getPhoto(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.lookup(w, r)
	if !ok {
		return
	}
	path, err := s.files.Abs(rec.File)
	if err != nil {
		s.log.Error("путь к файлу фото в БД некорректен", "id", rec.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "файл фото недоступен")
		return
	}
	f, err := os.Open(path)
	if err != nil {
		// запись в БД есть, а файла нет - потеря данных, а не "не найдено"
		s.log.Error("файл фото недоступен", "id", rec.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "файл фото недоступен")
		return
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("ETag", `"`+rec.SHA256+`"`)
	// файл неизменяем, поэтому кэшировать можно надолго (но не в общих кэшах: доступ к фото только по токену)
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeContent(w, r, "", rec.CreatedAt, f)
}

// lookup разбирает {id} и читает запись; при ошибке сам пишет ответ.
func (s *Server) lookup(w http.ResponseWriter, r *http.Request) (*metastore.Record, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "id должен быть UUID")
		return nil, false
	}
	rec, err := s.meta.Get(r.Context(), id)
	switch {
	case errors.Is(err, metastore.ErrNotFound):
		writeError(w, http.StatusNotFound, "фото не найдено")
		return nil, false
	case err != nil:
		s.internalError(w, r, "чтение метаданных", err)
		return nil, false
	}
	return rec, true
}

// pingCall - идущая проверка БД и её итог (err читают после закрытия done).
type pingCall struct {
	done chan struct{}
	err  error
}

// ping проверяет БД для /health. Метод открыт без токена, поэтому одновременные запросы не идут в БД
// каждый сам: они ждут итог одной общей проверки и занимают не больше одного соединения пула.
func (s *Server) ping() error {
	s.pingMu.Lock()
	call := s.pingNow
	if call == nil {
		call = &pingCall{done: make(chan struct{})}
		s.pingNow = call
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			call.err = s.meta.Ping(ctx)
			cancel()
			s.pingMu.Lock()
			s.pingNow = nil
			s.pingMu.Unlock()
			close(call.done)
		}()
	}
	s.pingMu.Unlock()
	<-call.done
	return call.err
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.ping(); err != nil {
		s.log.Warn("health: БД недоступна", "err", err)
		w.Header().Set("Retry-After", retryAfterSec)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "db unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// retryAfterSec - через сколько секунд клиенту повторить запрос, если БД недоступна.
const retryAfterSec = "5"

// unavailableDetail - текст detail в ответе 503 при недоступной БД.
const unavailableDetail = "база данных временно недоступна, повторите запрос позже"

func (s *Server) internalError(w http.ResponseWriter, r *http.Request, what string, err error) {
	if r.Context().Err() != nil {
		// Клиент ушёл, отвечать некому. Отмена запроса - его обычное следствие, а настоящая ошибка
		// (не записалась картинка, отказала БД) должна остаться в журнале.
		if errors.Is(err, context.Canceled) {
			s.log.Info(what+": клиент отключился", "method", r.Method, "path", r.URL.Path)
		} else {
			s.log.Error(what+" (клиент отключился)", "method", r.Method, "path", r.URL.Path, "err", err)
		}
		return
	}
	if errors.Is(err, metastore.ErrUnavailable) {
		s.log.Warn(what+": БД недоступна", "method", r.Method, "path", r.URL.Path, "err", err)
		writeUnavailable(w)
		return
	}
	s.log.Error(what, "method", r.Method, "path", r.URL.Path, "err", err)
	writeError(w, http.StatusInternalServerError, "внутренняя ошибка сервера")
}

func writeUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", retryAfterSec)
	writeError(w, http.StatusServiceUnavailable, unavailableDetail)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}
