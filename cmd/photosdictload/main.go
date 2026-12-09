// Команда photosdictload загружает в photostore фото из словаря photosdict.sqlite (его заполняет
// fill_photo_files из D:\PyProjs\EnrichPhotoBase) и записывает выданные сервером id обратно в словарь.
//
//	go run ./cmd/photosdictload -db D:/PyProjs/EnrichPhotoBase/photosdict.sqlite -token $env:PHOTOSTORE_TOKEN
//	go run ./cmd/photosdictload -db photosdict.sqlite -dry-run            # только посчитать и проверить файлы
//	go run ./cmd/photosdictload -db photosdict.sqlite -limit 20 -workers 2  # пробная загрузка
//
// Словарь - таблица photo_ids (id, file, photo_id, facemeta). Обрабатываются строки, у которых file задан,
// а photo_id ещё пуст, в порядке id. file - полный путь к JPEG; он уходит в POST /photos (поле file),
// а выданный сервером uuid пишется в photo_id. Если facemeta истинно, рядом лежит <file без расширения>.face
// (JSON с лицами и векторами SFace) - он уходит в том же запросе в поле facesearch и сохраняется в колонке
// photos.facesearch. Без .face (facemeta = 1, а файла нет) строка не загружается: иначе фото попало бы
// в хранилище без facesearch, а повтор получил бы 409 и данные о лице уже не добавил.
// Поле group не передаётся: каждое фото получает свою группу.
//
// photo_id записывается в словарь порциями (раз в -flush-every, по умолчанию 2 с) одной транзакцией:
// фиксация на каждую строку стоила бы fsync. Если программа оборвётся между загрузкой и записью,
// повторный запуск отправит те же файлы, сервер ответит 409 с id уже сохранённого фото, и этот id
// попадёт в photo_id. Так же записывается id при настоящем дубле (другая строка словаря с тем же JPEG):
// оба фото словаря ссылаются на одно фото хранилища (такие строки считаются отдельно - «уже в хранилище»).
// Журнала, кроме самого словаря, нет: продолжение прерванной загрузки - тот же запуск ещё раз.
//
// Отказы сервера, не зависящие от файла, - сервер недоступен (перезапуск) и любой ответ 5xx (503 - недоступна БД,
// 500 - например, заполнен диск, 502 и 504 - прокси) - повторяются для той же строки с паузой 1, 2, 4 ... 30 с,
// пока не пройдёт -retry-for (по умолчанию 10 минут). Если сервер так и не ожил, загрузка останавливается
// целиком. Ответы 401 и 403 (неверный токен) останавливают её сразу: остальные строки получили бы то же.
// Остальные ошибки (нет файла, 422 - некорректный JPEG или .face) печатаются с id строки, строка остаётся
// с пустым photo_id, загрузка идёт дальше.
//
// Ctrl+C: новые строки не берутся, уже полученные id записываются в словарь, программа выходит с кодом 1.
// Второе Ctrl+C - выход сразу (недописанные photo_id восстановит следующий запуск по ответам 409).
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

type config struct {
	db      string
	url     string
	token   string
	workers int
	limit   int
	dryRun  bool
	// retryFor - сколько повторять строку при временных отказах (0 - не повторять); retryBase - первая пауза.
	retryFor  time.Duration
	retryBase time.Duration
	// flushEvery - как часто записывать полученные photo_id в словарь.
	flushEvery time.Duration
	// batch - строк словаря за один запрос к нему.
	batch int
}

// row - строка словаря, которую нужно загрузить.
type row struct {
	id   int64
	file string // полный путь к JPEG
	face bool   // facemeta: рядом есть <file без расширения>.face
}

// facePath - путь к файлу .face для картинки.
func facePath(file string) string { return strings.TrimSuffix(file, filepath.Ext(file)) + ".face" }

type summary struct {
	todo     int            // строк с file и без photo_id (до -limit)
	withFace int            // из них с facemeta
	ok       int            // загружено
	dup      int            // уже были в хранилище (409): photo_id - id существующего фото
	failed   int            // не загружено
	byStatus map[string]int // причины отказов: HTTP-код, "сеть", "чтение", "нет .face"
	bytes    int64          // отправлено байт картинок
	written  int            // photo_id записано в словарь
	elapsed  time.Duration
	stopped  string // загрузка остановлена: сервер недоступен дольше -retry-for или словарь не пишется
	// unsaved - загружено, но photo_id в словарь записать не удалось (напечатаны в stderr).
	unsaved []result
	// только для -dry-run
	noFile, noFace int
}

func main() {
	cfg := config{}
	flag.StringVar(&cfg.db, "db", "", "словарь photosdict.sqlite, обязателен")
	flag.StringVar(&cfg.url, "url", "http://127.0.0.1:8000", "адрес сервера photostore")
	flag.StringVar(&cfg.token, "token", os.Getenv("PHOTOSTORE_TOKEN"), "api_token (или переменная PHOTOSTORE_TOKEN)")
	flag.IntVar(&cfg.workers, "workers", 4, "параллельных загрузок")
	flag.IntVar(&cfg.limit, "limit", 0, "загрузить не больше N строк (0 - все)")
	flag.BoolVar(&cfg.dryRun, "dry-run", false, "только посчитать строки и проверить наличие файлов, ничего не отправлять")
	flag.DurationVar(&cfg.retryFor, "retry-for", 10*time.Minute,
		"сколько повторять строку, если сервер или БД недоступны (5xx, сеть); 0 - не повторять")
	flag.DurationVar(&cfg.flushEvery, "flush-every", 2*time.Second, "как часто записывать полученные photo_id в словарь")
	flag.Parse()

	if cfg.db == "" {
		fmt.Fprintln(os.Stderr, "нужен словарь: -db photosdict.sqlite")
		os.Exit(2)
	}
	if !cfg.dryRun && cfg.token == "" {
		fmt.Fprintln(os.Stderr, "нужен токен: -token или переменная PHOTOSTORE_TOKEN")
		os.Exit(2)
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt)
	go func() {
		<-ctx.Done()
		stopSignals() // второе Ctrl+C завершает программу сразу
		fmt.Fprintln(os.Stderr, "\nCtrl+C: дожидаюсь записи полученных photo_id в словарь (ещё раз Ctrl+C - выйти сразу)")
	}()

	s, err := run(ctx, cfg, os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ошибка:", err)
		os.Exit(1)
	}
	if s.failed > 0 || s.stopped != "" || len(s.unsaved) > 0 || s.noFile > 0 || s.noFace > 0 || ctx.Err() != nil {
		os.Exit(1)
	}
}

// openDict открывает словарь. Несуществующий файл - ошибка (SQLite создал бы пустую базу).
// Транзакции - BEGIN IMMEDIATE: запись не упрётся во взаимоблокировку с другим писателем, а подождёт его
// (busy_timeout).
func openDict(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(30000)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // чтение порций и запись photo_id идут по очереди через одно соединение
	if _, err := db.Exec(`SELECT id, file, photo_id, facemeta FROM photo_ids LIMIT 0`); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: нет таблицы photo_ids с колонками id, file, photo_id, facemeta: %w", path, err)
	}
	return db, nil
}

// Строки к загрузке. Условие совпадает с частичным индексом idx_photo_ids_has_file (file IS NOT NULL),
// а он покрывает все нужные колонки: таблица (~142 млн строк) не читается.
const todoWhere = `file IS NOT NULL AND file <> '' AND photo_id IS NULL`

// fetch - следующие n строк к загрузке с id больше after.
func fetch(ctx context.Context, db *sql.DB, after int64, n int) ([]row, error) {
	rs, err := db.QueryContext(ctx, `SELECT id, file, IFNULL(facemeta, 0) <> 0 FROM photo_ids
		WHERE `+todoWhere+` AND id > ? ORDER BY id LIMIT ?`, after, n)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []row
	for rs.Next() {
		var r row
		if err := rs.Scan(&r.id, &r.file, &r.face); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

func run(ctx context.Context, cfg config, stdout, stderr io.Writer) (*summary, error) {
	if cfg.workers < 1 {
		cfg.workers = 1
	}
	if cfg.retryBase <= 0 {
		cfg.retryBase = time.Second
	}
	if cfg.flushEvery <= 0 {
		cfg.flushEvery = 2 * time.Second
	}
	if cfg.batch <= 0 {
		cfg.batch = 1000
	}
	db, err := openDict(cfg.db)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	s := &summary{byStatus: map[string]int{}}
	if err := db.QueryRowContext(ctx, `SELECT count(*), IFNULL(sum(IFNULL(facemeta, 0) <> 0), 0) FROM photo_ids
		WHERE `+todoWhere).Scan(&s.todo, &s.withFace); err != nil {
		return nil, fmt.Errorf("подсчёт строк словаря: %w", err)
	}
	fmt.Fprintf(stdout, "строк с file и без photo_id: %d (из них с .face: %d)\n", s.todo, s.withFace)
	total := s.todo
	if cfg.limit > 0 && total > cfg.limit {
		total = cfg.limit
	}
	if cfg.dryRun {
		return s, dryRun(ctx, db, cfg, total, s, stdout)
	}
	if total == 0 {
		return s, nil
	}

	userCtx := ctx
	// stop останавливает загрузку: сервер недоступен дольше -retry-for или словарь не пишется
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var (
		start   = time.Now()
		client  = &http.Client{Timeout: 5 * time.Minute}
		jobs    = make(chan row, cfg.workers*2)
		results = make(chan result, cfg.workers*2)
		wg      sync.WaitGroup
		feedErr error
		fed     = make(chan struct{})
	)
	fmt.Fprintf(stdout, "загружаю %d фото в %s, потоков: %d\n", total, cfg.url, cfg.workers)

	// Строки читаются порциями по ключу (id > последнего): пока photo_id ещё не записан, строка не попадёт
	// в выборку второй раз. Порция читается целиком и сразу закрывается - соединение свободно для записи.
	go func() {
		defer close(fed)
		defer close(jobs)
		after, sent := int64(math.MinInt64), 0
		for sent < total {
			rows, err := fetch(ctx, db, after, min(cfg.batch, total-sent))
			if err != nil {
				if ctx.Err() == nil {
					feedErr = fmt.Errorf("чтение словаря: %w", err)
					stop()
				}
				return
			}
			if len(rows) == 0 {
				return
			}
			for _, r := range rows {
				select {
				case jobs <- r:
					sent++
				case <-ctx.Done():
					return
				}
			}
			after = rows[len(rows)-1].id
		}
	}()
	for range cfg.workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range jobs {
				results <- uploadRetry(ctx, client, cfg, r, stderr)
			}
		}()
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	var (
		pending     []result // загружено, photo_id ещё не записан в словарь
		flushFailed bool     // словарь не пишется: загрузка остановлена, ещё одна попытка - в конце
	)
	ticker := time.NewTicker(cfg.flushEvery)
	defer ticker.Stop()
	processed := 0
collect:
	for {
		select {
		case res, ok := <-results:
			if !ok {
				break collect
			}
			name := fmt.Sprintf("id %d (%s)", res.row.id, res.row.file)
			switch {
			case res.err != nil && fatal(res.status):
				// токен не принят: остальные строки ждёт то же
				s.failed++
				s.byStatus[res.status]++
				if s.stopped == "" {
					s.stopped = fmt.Sprintf("сервер не принимает токен (%v)", res.err)
				}
				fmt.Fprintf(stderr, "ОШИБКА %s: %v\n", name, res.err)
				stop()
			case res.err != nil && transient(res.status) && ctx.Err() != nil:
				// не отправлена из-за остановки (Ctrl+C или сервер недоступен): не ошибка строки,
				// её возьмёт следующий запуск
				continue
			case res.err != nil && transient(res.status):
				// повторы за -retry-for не помогли: сервер недоступен, остальные строки ждёт то же
				s.failed++
				s.byStatus[res.status]++
				if s.stopped == "" {
					s.stopped = fmt.Sprintf("сервер не принимает загрузки дольше %s (%v)", cfg.retryFor, res.err)
				}
				fmt.Fprintf(stderr, "ОШИБКА %s: %v\n", name, res.err)
				stop()
			case res.err != nil:
				s.failed++
				s.byStatus[res.status]++
				fmt.Fprintf(stderr, "ОШИБКА %s: %v\n", name, res.err)
			case res.dup:
				s.dup++
				pending = append(pending, res)
			default:
				s.ok++
				s.bytes += res.size
				pending = append(pending, res)
			}
			if processed++; processed%100 == 0 {
				fmt.Fprintf(stdout, "  обработано %d из %d (%.1f фото/с)\n", processed, total, float64(processed)/time.Since(start).Seconds())
			}
		case <-ticker.C:
			if len(pending) == 0 || flushFailed {
				continue
			}
			n, err := flush(db, pending)
			s.written += n
			if err != nil {
				flushFailed = true
				s.stopped = fmt.Sprintf("не удалось записать photo_id в словарь (%v)", err)
				fmt.Fprintf(stderr, "ОШИБКА записи в словарь: %v\n", err)
				stop()
				continue
			}
			pending = pending[:0]
		}
	}
	<-fed
	// последняя запись - даже после Ctrl+C: эти фото уже в хранилище
	if len(pending) > 0 {
		n, err := flush(db, pending)
		s.written += n
		if err != nil {
			s.unsaved = append(s.unsaved, pending...)
			fmt.Fprintf(stderr, "ОШИБКА записи в словарь: %v\nне записаны photo_id (id словаря, photo_id) - их запишет "+
				"следующий запуск по ответам 409:\n", err)
			for _, r := range pending {
				fmt.Fprintf(stderr, "  %d\t%s\n", r.row.id, r.photoID)
			}
		}
	}
	s.elapsed = time.Since(start)
	printSummary(stdout, s, userCtx.Err() != nil)
	return s, feedErr
}

// flush записывает photo_id одной транзакцией и возвращает число обновлённых строк. Строку, у которой
// photo_id уже заполнен (кем-то другим), не трогает. Контекст не используется: запись нужна и после Ctrl+C.
func flush(db *sql.DB, done []result) (int, error) {
	if len(done) == 0 {
		return 0, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	st, err := tx.Prepare(`UPDATE photo_ids SET photo_id = ? WHERE id = ? AND photo_id IS NULL`)
	if err != nil {
		return 0, err
	}
	defer st.Close()
	n := 0
	for _, r := range done {
		res, err := st.Exec(r.photoID, r.row.id)
		if err != nil {
			return 0, err
		}
		if k, err := res.RowsAffected(); err == nil {
			n += int(k)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// dryRun проверяет, что у строк к загрузке есть файлы (jpg и, при facemeta, .face). Ничего не отправляет.
func dryRun(ctx context.Context, db *sql.DB, cfg config, total int, s *summary, stdout io.Writer) error {
	const show = 20
	var missing []string
	after, seen := int64(math.MinInt64), 0
	for seen < total && ctx.Err() == nil {
		rows, err := fetch(ctx, db, after, min(cfg.batch, total-seen))
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			return err
		}
		if len(rows) == 0 {
			break
		}
		for _, r := range rows {
			if _, err := os.Stat(r.file); err != nil {
				s.noFile++
				missing = append(missing, fmt.Sprintf("id %d: %v", r.id, err))
			} else if r.face {
				if _, err := os.Stat(facePath(r.file)); err != nil {
					s.noFace++
					missing = append(missing, fmt.Sprintf("id %d: нет .face: %v", r.id, err))
				}
			}
		}
		seen += len(rows)
		after = rows[len(rows)-1].id
	}
	fmt.Fprintf(stdout, "проверено строк: %d; нет jpg: %d; нет .face при facemeta: %d\n", seen, s.noFile, s.noFace)
	for i, m := range missing {
		if i == show {
			fmt.Fprintf(stdout, "  ... и ещё %d\n", len(missing)-show)
			break
		}
		fmt.Fprintln(stdout, " ", m)
	}
	return nil
}

// transient - отказ сервера, не зависящий от файла, после которого тот же запрос стоит повторить: сервер
// недоступен (перезапускается) или ответил 5xx (503 - недоступна БД, 500 - внутренняя ошибка вроде
// заполненного диска, 502/504 - прокси перед сервером).
func transient(status string) bool {
	return status == "сеть" || len(status) == 3 && status[0] == '5'
}

// fatal - отказ, который повторять бессмысленно и который получат все строки: сервер не принял токен.
func fatal(status string) bool { return status == "401" || status == "403" }

// result - итог отправки одной строки словаря.
type result struct {
	row     row
	photoID string // id фото в хранилище: новый (201) или существующего (409)
	dup     bool   // 409: файл уже был в хранилище
	size    int64  // байт картинки отправлено
	status  string // причина ошибки: HTTP-код, "сеть", "чтение", "нет .face", "ответ"
	err     error
}

// uploadRetry - upload с повторами временных отказов в течение cfg.retryFor. Повтор безопасен:
// если прошлая попытка всё-таки сохранила фото, сервер ответит 409 с его id.
func uploadRetry(ctx context.Context, client *http.Client, cfg config, r row, stderr io.Writer) result {
	deadline := time.Now().Add(cfg.retryFor)
	delay := cfg.retryBase
	for {
		res := upload(ctx, client, cfg, r)
		if res.err == nil || !transient(res.status) || ctx.Err() != nil {
			return res
		}
		if time.Now().Add(delay).After(deadline) {
			if cfg.retryFor > 0 {
				res.err = fmt.Errorf("%w (повторы в течение %s не помогли)", res.err, cfg.retryFor)
			}
			return res
		}
		fmt.Fprintf(stderr, "повтор через %s: id %d: %v\n", delay, r.id, res.err)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return res
		}
		delay = min(delay*2, 30*time.Second)
	}
}

// upload отправляет картинку строки (и .face в поле facesearch, если facemeta). Ответ 409 (файл уже есть) -
// не ошибка: res.dup и id существующего фото.
func upload(ctx context.Context, client *http.Client, cfg config, r row) (res result) {
	res.row = r
	fail := func(status string, err error) result {
		res.status, res.err = status, err
		return res
	}
	var face []byte // nil - поле facesearch не отправляется
	if r.face {
		var err error
		if face, err = os.ReadFile(facePath(r.file)); err != nil {
			return fail("нет .face", err)
		}
		face = bytes.TrimPrefix(face, []byte("\xef\xbb\xbf")) // BOM сервер не примет: это не JSON
	}
	img, err := os.Open(r.file)
	if err != nil {
		return fail("чтение", err)
	}
	defer img.Close()
	info, err := img.Stat()
	if err != nil {
		return fail("чтение", err)
	}

	// тело собирается потоком: картинка не читается в память целиком
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		pw.CloseWithError(func() error {
			if face != nil {
				if err := mw.WriteField("facesearch", string(face)); err != nil {
					return err
				}
			}
			fw, err := mw.CreateFormFile("file", filepath.Base(r.file))
			if err != nil {
				return err
			}
			if _, err := io.Copy(fw, img); err != nil {
				return err
			}
			return mw.Close()
		}())
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(cfg.url, "/")+"/photos", pr)
	if err != nil {
		pr.Close()
		return fail("сеть", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+cfg.token)
	resp, err := client.Do(req)
	if err != nil {
		return fail("сеть", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var ans struct {
		Detail string `json:"detail"`
		ID     string `json:"id"`
	}
	_ = json.Unmarshal(body, &ans)
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusConflict:
		// 409: файл уже в хранилище (совпал sha256), в ответе id существующего фото
		if _, err := uuid.Parse(ans.ID); err != nil {
			return fail("ответ", fmt.Errorf("HTTP %d без корректного id: %s", resp.StatusCode, body))
		}
		res.photoID = ans.ID
		if resp.StatusCode == http.StatusConflict {
			res.dup = true
		} else {
			res.size = info.Size()
		}
		return res
	}
	if ans.Detail == "" {
		ans.Detail = strings.TrimSpace(string(body))
	}
	return fail(fmt.Sprint(resp.StatusCode), fmt.Errorf("HTTP %d: %s", resp.StatusCode, ans.Detail))
}

func printSummary(w io.Writer, s *summary, interrupted bool) {
	if interrupted {
		fmt.Fprintln(w, "прервано пользователем")
	}
	if s.stopped != "" {
		fmt.Fprintf(w, "остановлено: %s. Запустите ту же команду позже - загрузка продолжится с незаполненных photo_id\n", s.stopped)
	}
	fmt.Fprintf(w, "готово за %s: загружено %d, уже в хранилище %d, ошибок %d, отправлено %.1f МБ; photo_id записано %d\n",
		s.elapsed.Round(time.Millisecond), s.ok, s.dup, s.failed, float64(s.bytes)/(1<<20), s.written)
	if len(s.unsaved) > 0 {
		fmt.Fprintf(w, "  не записано в словарь: %d (см. stderr)\n", len(s.unsaved))
	}
	if len(s.byStatus) > 0 {
		var keys []string
		for k := range s.byStatus {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(w, "  отказов %s: %d\n", k, s.byStatus[k])
		}
	}
}
