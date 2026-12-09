package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"photostore-api-gate/internal/filestore"
	"photostore-api-gate/internal/metastore"
)

// httpError - ошибка клиента с готовым кодом ответа.
type httpError struct {
	status int
	detail string
}

func (e *httpError) Error() string { return e.detail }

func clientErr(status int, format string, args ...any) error {
	return &httpError{status, fmt.Sprintf(format, args...)}
}

// multipartOverhead - запас на заголовки частей и границы сверх лимитов файла и facesearch.
const multipartOverhead = 64 * 1024

func (s *Server) addPhoto(w http.ResponseWriter, r *http.Request) {
	// Тело загрузки (до max_upload_mb) читается в память целиком, поэтому число одновременных загрузок
	// ограничено: лишние ждут здесь, ещё не прочитав тело.
	select {
	case s.uploadSlots <- struct{}{}:
		defer func() { <-s.uploadSlots }()
	case <-r.Context().Done():
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.opt.MaxUploadBytes+s.opt.MaxFaceSearchBytes+multipartOverhead)
	up, err := s.readUpload(r)
	if err != nil {
		var he *httpError
		if errors.As(err, &he) {
			writeError(w, he.status, he.detail)
		} else {
			s.internalError(w, r, "приём файла", err)
		}
		return
	}

	sum := sha256.Sum256(up.data)
	shaHex := hex.EncodeToString(sum[:])
	// Дубль отсекается до записи картинки, чтобы не тратить на него диск. Гарантию даёт проверка
	// внутри Insert (одновременная загрузка того же файла), здесь - только быстрый путь.
	existing, err := s.meta.FindSHA256(r.Context(), shaHex)
	switch {
	case err == nil:
		writeDuplicate(w, shaHex, existing)
		return
	case !errors.Is(err, metastore.ErrNotFound):
		s.internalError(w, r, "поиск дубля", err)
		return
	}

	id, err := uuid.NewV7()
	if err != nil {
		s.internalError(w, r, "генерация uuid", err)
		return
	}
	rec := &metastore.Record{
		ID:         id,
		File:       filestore.Rel(id),
		FaceSearch: up.facesearch,
		Group:      up.group,
		SHA256:     shaHex,
		SizeBytes:  int64(len(up.data)),
		Width:      up.width,
		Height:     up.height,
		CreatedAt:  time.Now().UTC().Truncate(time.Microsecond), // точность timestamptz
	}
	// Картинка пишется раньше метаданных: фото существует, только когда есть запись в БД.
	if err := s.files.Put(id, up.data); err != nil {
		s.internalError(w, r, "запись картинки", err)
		return
	}
	if err := s.meta.Insert(r.Context(), rec); err != nil {
		if errors.Is(err, metastore.ErrCommitUnknown) {
			s.commitUnknown(w, r, rec, err)
			return
		}
		// строка точно не сохранена - картинку можно удалить
		if rmErr := s.files.Remove(id); rmErr != nil {
			s.log.Error("откат: не удалось удалить картинку", "id", id, "err", rmErr)
		}
		if dup, ok := errors.AsType[*metastore.DuplicateError](err); ok {
			writeDuplicate(w, shaHex, dup.Existing)
			return
		}
		if errors.Is(err, metastore.ErrInvalidMeta) {
			writeError(w, http.StatusUnprocessableEntity, "facesearch: "+err.Error())
			return
		}
		if errors.Is(err, metastore.ErrGroupNotFound) {
			writeError(w, http.StatusUnprocessableEntity, "group: группа не найдена (номер выдаёт сервер при загрузке первого фото группы)")
			return
		}
		s.internalError(w, r, "запись метаданных", err)
		return
	}

	writeCreated(w, rec)
}

func writeCreated(w http.ResponseWriter, rec *metastore.Record) {
	w.Header().Set("Location", "/photos/"+rec.ID.String())
	writeJSON(w, http.StatusCreated, uploadJSON{
		ID: rec.ID.String(), Group: rec.Group, SHA256: rec.SHA256, SizeBytes: rec.SizeBytes,
		Width: rec.Width, Height: rec.Height, CreatedAt: formatTime(rec.CreatedAt),
	})
}

// commitUnknown - связь с БД пропала во время COMMIT: строка фото могла сохраниться, а могла и нет.
// Картинка не удаляется ни в каком случае: строка без файла - потеря данных, а лишний файл без строки
// только занимает место (его id и путь - в журнале). Если строку удаётся прочитать, фото сохранено,
// и клиент получает обычный ответ 201. Иначе - 503: при повторе клиент получит либо 201 (строки не было),
// либо 409 с id этого же фото (COMMIT всё-таки прошёл).
func (s *Server) commitUnknown(w http.ResponseWriter, r *http.Request, rec *metastore.Record, err error) {
	// клиент мог уже уйти, а проверить строку всё равно нужно - хотя бы ради журнала
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer cancel()
	got, getErr := s.meta.Get(ctx, rec.ID)
	if getErr == nil {
		s.log.Warn("связь с БД прервалась во время COMMIT, но фото сохранено", "id", rec.ID, "err", err)
		writeCreated(w, got)
		return
	}
	s.log.Error("связь с БД прервалась во время COMMIT: неизвестно, сохранена ли строка; картинка оставлена",
		"id", rec.ID, "file", rec.File, "err", err, "check_err", getErr)
	writeUnavailable(w)
}

// duplicateJSON - ответ 409 на загрузку файла, который уже есть в хранилище: id и группа самого раннего
// фото с тем же sha256. Клиент использует этот id вместо нового.
type duplicateJSON struct {
	Detail string `json:"detail"`
	ID     string `json:"id"`
	Group  int64  `json:"group"`
	SHA256 string `json:"sha256"`
}

// duplicateDetail - текст detail в ответе 409; на него (и на поля id, group) опираются клиенты.
const duplicateDetail = "файл уже есть в хранилище (совпадает sha256)"

func writeDuplicate(w http.ResponseWriter, sha string, existing metastore.PhotoRef) {
	w.Header().Set("Location", "/photos/"+existing.ID.String())
	writeJSON(w, http.StatusConflict, duplicateJSON{
		Detail: duplicateDetail, ID: existing.ID.String(), Group: existing.Group, SHA256: sha,
	})
}

type upload struct {
	data          []byte
	width, height int
	facesearch    json.RawMessage // нормализованный JSON клиента; nil - facesearch не передан
	group         int64           // 0 - поле не передано: сервер выдаст новую группу
}

// readUpload читает multipart потоком (без временных файлов) и проверяет обе части.
func (s *Server) readUpload(r *http.Request) (*upload, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, clientErr(http.StatusUnsupportedMediaType, "ожидается multipart/form-data с полем file")
	}
	var (
		up        upload
		haveFile  bool
		haveGroup bool
		rawFace   []byte
	)
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, bodyErr(err)
		}
		switch part.FormName() {
		case "file":
			if haveFile {
				return nil, clientErr(http.StatusUnprocessableEntity, "поле file передано больше одного раза")
			}
			haveFile = true
			if up.data, err = readLimited(part, s.opt.MaxUploadBytes, "файл больше %s", mb(s.opt.MaxUploadBytes)); err != nil {
				return nil, err
			}
		case "facesearch":
			if rawFace != nil {
				return nil, clientErr(http.StatusUnprocessableEntity, "поле facesearch передано больше одного раза")
			}
			if rawFace, err = readLimited(part, s.opt.MaxFaceSearchBytes, "facesearch больше %d КБ", s.opt.MaxFaceSearchBytes/1024); err != nil {
				return nil, err
			}
		case "meta":
			// поле переименовано: молча пропустить его - значит потерять данные старого клиента
			return nil, clientErr(http.StatusUnprocessableEntity, "поле meta больше не принимается: JSON поиска по лицу передаётся в поле facesearch")
		case "group":
			if haveGroup {
				return nil, clientErr(http.StatusUnprocessableEntity, "поле group передано больше одного раза")
			}
			haveGroup = true
			raw, err := readLimited(part, 32, "group должен быть целым числом")
			if err != nil {
				return nil, err
			}
			// пустое значение допустимо: как будто поля нет (фото получит новую группу)
			if txt := strings.TrimSpace(string(raw)); txt != "" {
				if up.group, err = strconv.ParseInt(txt, 10, 64); err != nil || up.group < 1 {
					return nil, clientErr(http.StatusUnprocessableEntity, "group должен быть целым числом больше нуля")
				}
			}
		default:
			if _, err := io.Copy(io.Discard, part); err != nil {
				return nil, bodyErr(err)
			}
		}
	}
	if !haveFile {
		return nil, clientErr(http.StatusUnprocessableEntity, "нужен файл в поле file")
	}
	if up.facesearch, err = parseFaceSearch(rawFace); err != nil {
		return nil, err
	}
	if up.width, up.height, err = s.checkJPEG(r.Context(), up.data); err != nil {
		return nil, err
	}
	return &up, nil
}

func readLimited(part *multipart.Part, limit int64, tooBig string, args ...any) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(part, limit+1))
	if err != nil {
		return nil, bodyErr(err)
	}
	if int64(len(data)) > limit {
		return nil, clientErr(http.StatusRequestEntityTooLarge, tooBig, args...)
	}
	return data, nil
}

func bodyErr(err error) error {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return clientErr(http.StatusRequestEntityTooLarge, "запрос больше %s", mb(mbe.Limit))
	}
	return clientErr(http.StatusBadRequest, "некорректное тело multipart: %v", err)
}

func mb(n int64) string { return fmt.Sprintf("%.4g МБ", float64(n)/(1024*1024)) }

// Память декодера image/jpeg на пиксель. Baseline: только картинка (YCbCr, без прореживания - 3 байта).
// Progressive: до конца файла хранятся ещё и коэффициенты всех блоков как int32 (progCoeffs) - 4 байта
// на отсчёт, 12 на пиксель.
const (
	baselineBytesPerPixel    = 3
	progressiveBytesPerPixel = 15
)

// decodeBytes - оценка сверху памяти, которую займёт jpeg.Decode.
func decodeBytes(data []byte, pixels int64) int64 {
	if progressiveJPEG(data) {
		return pixels * progressiveBytesPerPixel
	}
	return pixels * baselineBytesPerPixel
}

// progressiveJPEG сообщает, нужно ли считать файл progressive. false - только если первый заголовок кадра
// точно baseline (SOF0) или extended sequential (SOF1); всё непонятное считается progressive, чтобы
// не занизить оценку памяти (декодер терпимее к мусору между сегментами, чем этот разбор).
func progressiveJPEG(data []byte) bool {
	i := 2 // после SOI
	for i+4 <= len(data) {
		if data[i] != 0xFF {
			return true
		}
		m := data[i+1]
		switch {
		case m == 0xFF: // заполнитель перед маркером
			i++
			continue
		case m == 0xC0 || m == 0xC1:
			return false
		case m == 0xC2 || m == 0xDA || m == 0xD9: // SOF2; данные или конец файла раньше заголовка кадра
			return true
		case m == 0x01 || m >= 0xD0 && m <= 0xD7: // маркеры без длины
			i += 2
			continue
		}
		n := int(data[i+2])<<8 | int(data[i+3])
		if n < 2 {
			return true
		}
		i += 2 + n
	}
	return true
}

// checkJPEG: файл должен полностью декодироваться (обрезанный не попадёт в хранилище).
// Хранится он как получен, без перекодирования. Перед декодированием проверка ждёт свою долю памяти
// (decodeMem) и свободное ядро (decodeSlots); если клиент за это время ушёл, возвращает ошибку контекста.
func (s *Server) checkJPEG(ctx context.Context, data []byte) (width, height int, err error) {
	bad := clientErr(http.StatusUnprocessableEntity, "file должен быть корректным JPEG-изображением")
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, bad
	}
	pixels := int64(cfg.Width) * int64(cfg.Height)
	if pixels > s.opt.MaxImagePixels {
		return 0, 0, clientErr(http.StatusUnprocessableEntity, "изображение %dx%d больше %d мегапикселей",
			cfg.Width, cfg.Height, s.opt.MaxImagePixels/1_000_000)
	}
	// картинка крупнее всего бюджета берёт его целиком и декодируется одна
	need := min(decodeBytes(data, pixels), s.decodeBudget)
	if err := s.decodeMem.Acquire(ctx, need); err != nil {
		return 0, 0, err
	}
	defer s.decodeMem.Release(need)
	select {
	case s.decodeSlots <- struct{}{}:
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	}
	_, err = jpeg.Decode(bytes.NewReader(data))
	<-s.decodeSlots
	if err != nil {
		return 0, 0, bad
	}
	return cfg.Width, cfg.Height, nil
}

// parseFaceSearch проверяет необязательное поле facesearch и возвращает его в нормализованном виде (перекодированный
// JSON, а не сырые байты клиента). Пустое или отсутствующее поле - nil: в колонке facesearch будет NULL.
// Иначе facesearch должен быть JSON-объектом, пригодным для jsonb: одиночные суррогаты и битый UTF-8 при разборе
// заменяются, \u0000 отвергается (jsonb его не хранит). Числа остаются json.Number, поэтому большие
// значения не теряются при обратной записи.
func parseFaceSearch(raw []byte) (json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	invalid := clientErr(http.StatusUnprocessableEntity, "facesearch должен быть корректным JSON")
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, invalid
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, invalid // после объекта что-то ещё
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, clientErr(http.StatusUnprocessableEntity, "facesearch должен быть JSON-объектом")
	}
	if hasNUL(v) {
		return nil, clientErr(http.StatusUnprocessableEntity, `facesearch не может содержать символ \u0000`)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return nil, invalid
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func hasNUL(v any) bool {
	switch t := v.(type) {
	case string:
		return strings.IndexByte(t, 0) >= 0
	case map[string]any:
		for k, x := range t {
			if strings.IndexByte(k, 0) >= 0 || hasNUL(x) {
				return true
			}
		}
	case []any:
		for _, x := range t {
			if hasNUL(x) {
				return true
			}
		}
	}
	return false
}
