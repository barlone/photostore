// Команда bulkload загружает фото через API: обходит папку рекурсивно и каждый <имя>.jpg отправляет
// в POST /photos. Если рядом лежит <имя>.json, он уходит в поле meta; без него фото загружается без meta.
//
//	go run ./cmd/bulkload -dir D:/Photos -token $env:PHOTOSTORE_TOKEN
//	go run ./cmd/bulkload -dir D:/Photos -dry-run               # только посчитать файлы, ничего не отправляя
//	go run ./cmd/bulkload -dir D:/Photos -limit 20 -workers 2   # пробная загрузка
//
// Файлы одной папки получают общий group: первый файл папки отправляется без него, сервер выдаёт
// новый номер группы, остальные файлы папки отправляются с этим номером. Папку обрабатывает один поток,
// параллельно идут разные папки.
//
// Каждый успешно загруженный файл дописывается в журнал (-out, по умолчанию bulkload.jsonl) вместе с id
// и group. Повторный запуск пропускает файлы из журнала и достраивает группы уже начатых папок,
// поэтому прерванную загрузку можно продолжить.
//
// Файл, который уже есть в хранилище (тот же sha256), сервер не сохраняет и отвечает 409 с id и group
// существующего фото. Такой файл тоже пишется в журнал - с этим id, его группой и "dup": true - и считается
// отдельно («уже в хранилище»). Группу существующего фото папка не перенимает: её группу создаёт первый
// новый файл папки, а строки журнала с dup при восстановлении групп папок не учитываются.
//
// Временные отказы - сервер недоступен (перезапуск), 503 (недоступна БД), 502 и 504 - повторяются для того же
// файла с паузой 1, 2, 4 ... 30 с, пока не пройдёт -retry-for (по умолчанию 10 минут). Повтор безопасен: если
// первая попытка всё-таки сохранила фото, сервер ответит 409 с его id. Если сервер так и не ожил, загрузка
// останавливается целиком (продолжить - тем же запуском позже, по журналу), а не перебирает оставшиеся файлы
// впустую.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"os"
	"os/signal"
	slashpath "path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type config struct {
	dir     string
	url     string
	token   string
	out     string
	workers int
	limit   int
	dirs    int
	dryRun  bool
	// retryFor - сколько повторять файл при временных отказах (0 - не повторять); retryBase - первая пауза.
	retryFor  time.Duration
	retryBase time.Duration
}

// pair - картинка и JSON с её описанием (meta == "" - JSON рядом нет, фото загружается без meta).
type pair struct {
	img, meta string
}

type summary struct {
	pairs      int            // найдено картинок (с json или без)
	skipped    int            // уже есть в журнале
	ok         int            // загружено
	dup        int            // уже были в хранилище (409): не сохранены повторно
	failed     int            // не загружено
	byStatus   map[string]int // причины отказов: HTTP-код или "сеть"
	bytes      int64          // отправлено байт картинок
	noJSON     []string       // jpg без json: загружаются без meta
	noImage    []string       // json без jpg: не загружаются
	elapsed    time.Duration
	failedList []string
	stopped    string // загрузка остановлена: сервер недоступен дольше -retry-for
}

func main() {
	cfg := config{}
	flag.StringVar(&cfg.dir, "dir", "", "папка с фото (обход рекурсивный), обязателен")
	flag.StringVar(&cfg.url, "url", "http://127.0.0.1:8000", "адрес сервера")
	flag.StringVar(&cfg.token, "token", os.Getenv("PHOTOSTORE_TOKEN"), "api_token (или переменная PHOTOSTORE_TOKEN)")
	flag.StringVar(&cfg.out, "out", "bulkload.jsonl", "журнал загруженных файлов (для продолжения)")
	flag.IntVar(&cfg.workers, "workers", 4, "параллельных загрузок")
	flag.IntVar(&cfg.limit, "limit", 0, "загрузить не больше N файлов (0 - все)")
	flag.IntVar(&cfg.dirs, "dirs", 0, "загрузить не больше N папок целиком (0 - все); считается после -limit")
	flag.BoolVar(&cfg.dryRun, "dry-run", false, "только найти файлы, ничего не отправлять")
	flag.DurationVar(&cfg.retryFor, "retry-for", 10*time.Minute,
		"сколько повторять файл, если сервер или БД недоступны (503, сеть); 0 - не повторять")
	flag.Parse()

	if cfg.dir == "" {
		fmt.Fprintln(os.Stderr, "нужна папка с фото: -dir")
		os.Exit(2)
	}
	if !cfg.dryRun && cfg.token == "" {
		fmt.Fprintln(os.Stderr, "нужен токен: -token или переменная PHOTOSTORE_TOKEN")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	s, err := run(ctx, cfg, os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ошибка:", err)
		os.Exit(1)
	}
	if s.failed > 0 || s.stopped != "" || ctx.Err() != nil {
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config, stdout, stderr io.Writer) (*summary, error) {
	if cfg.workers < 1 {
		cfg.workers = 1
	}
	if cfg.retryBase <= 0 {
		cfg.retryBase = time.Second
	}
	s := &summary{byStatus: map[string]int{}}
	pairs, err := findPairs(cfg.dir, s)
	if err != nil {
		return nil, err
	}
	s.pairs = len(pairs)
	fmt.Fprintf(stdout, "найдено jpg: %d (из них без json: %d); json без jpg: %d\n",
		len(pairs), len(s.noJSON), len(s.noImage))
	if cfg.dryRun {
		return s, nil
	}

	done, err := readLog(cfg.out)
	if err != nil {
		return nil, err
	}
	var todo []pair
	// группа каталога из журнала: продолжая прерванную загрузку, остальные файлы папки попадают в ту же группу.
	// Строки dup не в счёт: в них группа чужого (ранее загруженного) фото.
	groups := map[string]int64{}
	for img, rec := range done {
		if rec.Group > 0 && !rec.Dup {
			groups[slashpath.Dir(img)] = rec.Group
		}
	}
	for _, p := range pairs {
		if _, ok := done[rel(cfg.dir, p.img)]; ok {
			s.skipped++
			continue
		}
		todo = append(todo, p)
	}
	if cfg.limit > 0 && len(todo) > cfg.limit {
		todo = todo[:cfg.limit]
	}
	if s.skipped > 0 {
		fmt.Fprintf(stdout, "уже загружено (по журналу %s): %d\n", cfg.out, s.skipped)
	}
	dirs := groupByDir(cfg.dir, todo, groups)
	if cfg.dirs > 0 && len(dirs) > cfg.dirs {
		dirs = dirs[:cfg.dirs]
		todo = todo[:0:0]
		for _, d := range dirs {
			todo = append(todo, d.pairs...)
		}
	}

	logf, err := os.OpenFile(cfg.out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	defer logf.Close()

	userCtx := ctx
	// stop останавливает все потоки, если сервер недоступен дольше -retry-for
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var (
		mu      sync.Mutex // журнал и сводка
		counter atomic.Int64
		start   = time.Now()
		client  = &http.Client{Timeout: 5 * time.Minute}
		jobs    = make(chan *dirTask)
		wg      sync.WaitGroup
	)
	fmt.Fprintf(stdout, "загружаю %d файлов из %d папок в %s, потоков: %d\n", len(todo), len(dirs), cfg.url, cfg.workers)
	for i := 0; i < cfg.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Папка обрабатывается одним потоком по порядку: первый файл без group получает от сервера
			// новую группу, остальные файлы папки загружаются уже с её номером.
			for d := range jobs {
				for _, p := range d.pairs {
					if ctx.Err() != nil {
						return
					}
					name := rel(cfg.dir, p.img)
					res, status, err := uploadRetry(ctx, client, cfg, p, d.group, name, stderr)
					if err != nil && transient(status) && ctx.Err() != nil {
						// не отправлен из-за остановки (Ctrl+C или сервер недоступен): не ошибка файла,
						// следующий запуск отправит его по журналу
						return
					}
					mu.Lock()
					switch {
					case err != nil && transient(status):
						// повторы за -retry-for не помогли: сервер недоступен, остальные файлы ждёт то же
						s.failed++
						s.byStatus[status]++
						s.failedList = append(s.failedList, name)
						if s.stopped == "" {
							s.stopped = fmt.Sprintf("сервер недоступен дольше %s (%v)", cfg.retryFor, err)
						}
						fmt.Fprintf(stderr, "ОШИБКА %s: %v\n", name, err)
						stop()
					case err != nil:
						s.failed++
						s.byStatus[status]++
						s.failedList = append(s.failedList, name)
						fmt.Fprintf(stderr, "ОШИБКА %s: %v\n", name, err)
					case res.dup:
						// файл уже в хранилище: id и группа - существующего фото, группа папки не меняется
						s.dup++
						line, _ := json.Marshal(logRec{Img: name, ID: res.id, Group: res.group, Dup: true})
						_, _ = logf.Write(append(line, '\n'))
					default:
						d.group = res.group
						s.ok++
						s.bytes += res.size
						line, _ := json.Marshal(logRec{Img: name, ID: res.id, Group: res.group})
						_, _ = logf.Write(append(line, '\n'))
					}
					mu.Unlock()
					if n := counter.Add(1); n%100 == 0 {
						fmt.Fprintf(stdout, "  обработано %d из %d (%.1f файл/с)\n", n, len(todo), float64(n)/time.Since(start).Seconds())
					}
				}
			}
		}()
	}
feed:
	for _, d := range dirs {
		select {
		case jobs <- d:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	s.elapsed = time.Since(start)
	printSummary(stdout, s, userCtx.Err() != nil)
	return s, nil
}

// transient - временный отказ, после которого тот же запрос стоит повторить: сервер недоступен
// (перезапускается), 503 (недоступна БД), 502/504 (прокси перед сервером).
func transient(status string) bool {
	switch status {
	case "сеть", "502", "503", "504":
		return true
	}
	return false
}

// uploadRetry - upload с повторами временных отказов в течение cfg.retryFor. Повтор безопасен:
// если прошлая попытка всё-таки сохранила фото, сервер ответит 409 с его id.
func uploadRetry(ctx context.Context, client *http.Client, cfg config, p pair, group int64, name string, stderr io.Writer) (uploadResult, string, error) {
	deadline := time.Now().Add(cfg.retryFor)
	delay := cfg.retryBase
	for {
		res, status, err := upload(ctx, client, cfg, p, group)
		if err == nil || !transient(status) || ctx.Err() != nil {
			return res, status, err
		}
		if time.Now().Add(delay).After(deadline) {
			if cfg.retryFor > 0 {
				err = fmt.Errorf("%w (повторы в течение %s не помогли)", err, cfg.retryFor)
			}
			return res, status, err
		}
		fmt.Fprintf(stderr, "повтор через %s: %s: %v\n", delay, name, err)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return res, status, err
		}
		delay = min(delay*2, 30*time.Second)
	}
}

// findPairs обходит дерево и для каждого <имя>.jpg ищет <имя>.json в той же папке (его может не быть).
func findPairs(root string, s *summary) ([]pair, error) {
	images := map[string]string{} // путь без расширения (в нижнем регистре) -> путь к jpg
	metas := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		key := strings.ToLower(strings.TrimSuffix(path, filepath.Ext(path)))
		switch ext {
		case ".jpg", ".jpeg":
			images[key] = path
		case ".json":
			metas[key] = path
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var pairs []pair
	for key, img := range images {
		m, ok := metas[key]
		if !ok {
			s.noJSON = append(s.noJSON, img)
		}
		pairs = append(pairs, pair{img: img, meta: m})
	}
	for key, m := range metas {
		if _, ok := images[key]; !ok {
			s.noImage = append(s.noImage, m)
		}
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].img < pairs[j].img })
	sort.Strings(s.noJSON)
	sort.Strings(s.noImage)
	return pairs, nil
}

// dirTask - файлы одной папки: у них общий group.
type dirTask struct {
	dir   string
	pairs []pair
	group int64 // 0 - группы ещё нет: её выдаст сервер при загрузке первого файла
}

// groupByDir раскладывает файлы по папкам, сохраняя порядок. known - уже известные группы папок (из журнала).
func groupByDir(root string, pairs []pair, known map[string]int64) []*dirTask {
	var out []*dirTask
	byDir := map[string]*dirTask{}
	for _, p := range pairs {
		dir := slashpath.Dir(rel(root, p.img))
		d := byDir[dir]
		if d == nil {
			d = &dirTask{dir: dir, group: known[dir]}
			byDir[dir] = d
			out = append(out, d)
		}
		d.pairs = append(d.pairs, p)
	}
	return out
}

// uploadResult - итог отправки одной картинки.
type uploadResult struct {
	id    string
	group int64
	size  int64 // байт картинки отправлено
	dup   bool  // 409: файл уже был в хранилище, id и group - существующего фото
}

// upload отправляет одну картинку (с meta, если есть JSON). group > 0 - добавить фото в существующую группу, 0 - выдать новую.
// При ошибке возвращает причину (код ответа или "сеть"). Ответ 409 (файл уже есть) - не ошибка: res.dup.
func upload(ctx context.Context, client *http.Client, cfg config, p pair, group int64) (res uploadResult, status string, err error) {
	var meta []byte // nil - JSON рядом с картинкой нет: поле meta не отправляется
	if p.meta != "" {
		if meta, err = os.ReadFile(p.meta); err != nil {
			return res, "чтение", err
		}
		meta = bytes.TrimPrefix(meta, []byte("\xef\xbb\xbf")) // BOM сервер не примет: это не JSON
	}
	img, err := os.Open(p.img)
	if err != nil {
		return res, "чтение", err
	}
	defer img.Close()
	info, err := img.Stat()
	if err != nil {
		return res, "чтение", err
	}

	// тело собирается потоком: картинка не читается в память целиком
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		pw.CloseWithError(func() error {
			if meta != nil {
				if err := mw.WriteField("meta", string(meta)); err != nil {
					return err
				}
			}
			if group > 0 {
				if err := mw.WriteField("group", strconv.FormatInt(group, 10)); err != nil {
					return err
				}
			}
			fw, err := mw.CreateFormFile("file", filepath.Base(p.img))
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
		return res, "сеть", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+cfg.token)
	resp, err := client.Do(req)
	if err != nil {
		return res, "сеть", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var ans struct {
		Detail string `json:"detail"`
		ID     string `json:"id"`
		Group  int64  `json:"group"`
	}
	_ = json.Unmarshal(body, &ans)
	switch resp.StatusCode {
	case http.StatusCreated:
		if ans.ID == "" || ans.Group < 1 {
			return res, "ответ", fmt.Errorf("HTTP 201, но в ответе нет id или group: %s", body)
		}
		if group > 0 && ans.Group != group {
			return res, "ответ", fmt.Errorf("сервер вернул group %d вместо %d", ans.Group, group)
		}
		return uploadResult{id: ans.ID, group: ans.Group, size: info.Size()}, "", nil
	case http.StatusConflict:
		// файл уже в хранилище (совпал sha256): в ответе id и group существующего фото
		if ans.ID == "" || ans.Group < 1 {
			return res, "409", fmt.Errorf("HTTP 409 без id или group существующего фото: %s", body)
		}
		return uploadResult{id: ans.ID, group: ans.Group, dup: true}, "", nil
	}
	if ans.Detail == "" {
		ans.Detail = strings.TrimSpace(string(body))
	}
	return res, fmt.Sprint(resp.StatusCode), fmt.Errorf("HTTP %d: %s", resp.StatusCode, ans.Detail)
}

func rel(root, path string) string {
	r, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(r)
}

// logRec - строка журнала загрузки.
type logRec struct {
	Img   string `json:"img"` // путь от -dir, разделитель "/"
	ID    string `json:"id"`
	Group int64  `json:"group,omitempty"`
	// Dup - сервер ответил 409: файл уже был в хранилище, ID и Group - существующего фото.
	// Формат журнала - как у bulkload из scanstore, только docgroup здесь называется group.
	Dup bool `json:"dup,omitempty"`
}

// readLog читает журнал: какие картинки уже загружены и в какую группу.
func readLog(path string) (map[string]logRec, error) {
	done := map[string]logRec{}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return done, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var rec logRec
		if json.Unmarshal(sc.Bytes(), &rec) == nil && rec.Img != "" {
			done[rec.Img] = rec
		}
	}
	return done, sc.Err()
}

func printSummary(w io.Writer, s *summary, interrupted bool) {
	if interrupted {
		fmt.Fprintln(w, "прервано пользователем")
	}
	if s.stopped != "" {
		fmt.Fprintf(w, "остановлено: %s. Запустите ту же команду позже - загрузка продолжится по журналу\n", s.stopped)
	}
	fmt.Fprintf(w, "готово за %s: загружено %d, уже в хранилище %d, ошибок %d, отправлено %.1f МБ\n",
		s.elapsed.Round(time.Millisecond), s.ok, s.dup, s.failed, float64(s.bytes)/(1<<20))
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
