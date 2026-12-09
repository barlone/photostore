package metastore

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schemaSQL string

// Устойчивость к перезапуску и недоступности БД:
//   - пул pgx сам выбрасывает оборванные соединения и открывает новые; соединение, простоявшее в пуле
//     дольше секунды, перед выдачей проверяется ping-ом, так что после перезапуска БД запросы не идут
//     в мёртвые соединения;
//   - у каждого запроса (кроме Duplicates) есть таймаут queryTimeout: без него при пропаже сети
//     (пакеты теряются, RST не приходит) запрос висел бы до таймаута TCP (на Linux ~15 мин),
//     держал соединение пула, и сервер вставал бы целиком;
//   - подключение ограничено defaultConnectTimeout, TCP keepalive находит мёртвое соединение примерно за минуту;
//   - ошибки связи и таймауты оборачиваются в ErrUnavailable (API отвечает 503, клиент повторяет запрос),
//     а обрыв во время COMMIT в Insert - в ErrCommitUnknown.
const (
	// DefaultQueryTimeout - таймаут запроса, если в OpenPostgres передан 0.
	DefaultQueryTimeout = 30 * time.Second
	// defaultConnectTimeout - таймаут установки соединения, если в строке подключения нет connect_timeout.
	defaultConnectTimeout = 10 * time.Second
	// connectCheckTimeout - сколько OpenPostgres ждёт первого ответа БД (подключение и ping).
	connectCheckTimeout = 15 * time.Second
)

type Postgres struct {
	pool         *pgxpool.Pool
	queryTimeout time.Duration
}

// OpenPostgres подключается к БД (ждёт ответа не дольше connectCheckTimeout) и, если migrate, создаёт
// таблицы и индексы - это ограничено только ctx. queryTimeout ограничивает каждый запрос
// (0 - DefaultQueryTimeout).
func OpenPostgres(ctx context.Context, dsn string, maxConns int32, migrate bool, queryTimeout time.Duration) (*Postgres, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("строка подключения к БД: %w", err)
	}
	cfg.MaxConns = maxConns
	if cfg.ConnConfig.ConnectTimeout == 0 {
		// connect_timeout в строке подключения задаёт свой dialer; иначе - этот: стандартный dialer pgx
		// не ограничивает подключение по времени, а keepalive у него - 5 минут.
		d := &net.Dialer{
			Timeout:         defaultConnectTimeout,
			KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 30 * time.Second, Interval: 10 * time.Second, Count: 3},
		}
		cfg.ConnConfig.ConnectTimeout = defaultConnectTimeout
		cfg.ConnConfig.DialFunc = d.DialContext
	}
	if queryTimeout <= 0 {
		queryTimeout = DefaultQueryTimeout
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	pingCtx, cancel := context.WithTimeout(ctx, connectCheckTimeout)
	err = pool.Ping(pingCtx)
	cancel()
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("подключение к БД: %w", wrapErr(err))
	}
	if migrate {
		// Схема выполняется без своего таймаута (только ctx вызывающего): если на большой таблице нет
		// одного из индексов, CREATE INDEX идёт долго, и предел по времени превратил бы старт в
		// бесконечные перезапуски. Оборванную связь находит TCP keepalive.
		// простой протокол: несколько команд в одном Exec
		if _, err := pool.Exec(ctx, schemaSQL, pgx.QueryExecModeSimpleProtocol); err != nil {
			pool.Close()
			return nil, fmt.Errorf("создание схемы БД: %w", wrapErr(err))
		}
	}
	return &Postgres{pool: pool, queryTimeout: queryTimeout}, nil
}

func (p *Postgres) Close() { p.pool.Close() }

func (p *Postgres) Ping(ctx context.Context) error {
	ctx, cancel := p.withTimeout(ctx)
	defer cancel()
	return wrapErr(p.pool.Ping(ctx))
}

func (p *Postgres) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, p.queryTimeout)
}

// unavailable - ошибка говорит о недоступности БД, а не о запросе: обрыв или отказ соединения, таймаут,
// перезапуск или остановка сервера БД, нехватка соединений. Отмена запроса клиентом (context.Canceled)
// сюда не относится.
func unavailable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		c := pgErr.Code
		// 08 - connection exception; 57P01..57P05 - остановка/перезапуск сервера, БД ещё запускается;
		// 57014 - запрос отменён (statement_timeout или наш таймаут); 53 - нехватка ресурсов (too_many_connections)
		return strings.HasPrefix(c, "08") || strings.HasPrefix(c, "57P") || c == "57014" || strings.HasPrefix(c, "53")
	}
	var (
		connErr *pgconn.ConnectError
		netErr  net.Error
	)
	return errors.As(err, &connErr) || errors.As(err, &netErr) || errors.Is(err, pgconn.ErrConnClosed) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE)
}

// wrapErr помечает ошибки недоступности БД как ErrUnavailable; исходная ошибка остаётся в цепочке.
func wrapErr(err error) error {
	if unavailable(err) {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return err
}

// commitRejected - COMMIT точно не выполнен: сервер ответил ошибкой уровня ERROR или откатил транзакцию,
// которая уже была прервана. Всё остальное - обрыв связи, таймаут ожидания ответа, FATAL (остановка сервера) -
// неизвестный исход.
//
// pgconn.SafeToRetry здесь использовать нельзя: если ответ на COMMIT оборвался, pgx помечает соединение
// закрытым и возвращает "conn closed" с SafeToRetry() == true, хотя COMMIT уже ушёл в БД и выполнился
// (проверено на живой БД через прокси, обрывающий ответ на COMMIT). Поверив этому, сервер удалил бы
// картинку сохранённого фото.
func commitRejected(err error) bool {
	if errors.Is(err, pgx.ErrTxCommitRollback) {
		return true
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.SeverityUnlocalized == "ERROR"
}

// Insert добавляет фото. Если r.Group == 0, фото получает новую группу из последовательности;
// иначе группа должна уже существовать (ErrGroupNotFound). Итоговое значение записывается в r.Group.
//
// Защита от дублей: в транзакции берётся advisory-блокировка по sha256, затем проверяется, нет ли уже
// фото с этим sha256 (*DuplicateError), и только потом идёт вставка. Одновременные загрузки одного файла
// выстраиваются в очередь на блокировке, и вторая видит строку первой. UNIQUE-индекса по sha256 нет:
// строки, вставленные в обход API, не должны ломать schema.sql (такие дубли убирает photostore -dedupe -apply).
//
// Ошибки: недоступность БД - ErrUnavailable (строка точно не сохранена); обрыв связи во время COMMIT -
// ErrCommitUnknown (строка могла сохраниться: проверить можно только позже, через Get).
func (p *Postgres) Insert(ctx context.Context, r *Record) error {
	ctx, cancel := p.withTimeout(ctx)
	defer cancel()
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return wrapErr(err)
	}
	// откат при любой ошибке до COMMIT (после COMMIT Rollback ничего не делает); если связи нет,
	// соединение закрывается, и сервер БД откатывает транзакцию сам
	defer func() { _ = tx.Rollback(ctx) }()
	group, err := insertTx(ctx, tx, r)
	if err != nil {
		var pgErr *pgconn.PgError
		// класс 22 - data exception: jsonb не принял значение (\u0000, переполнение numeric и т.п.)
		if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "22") {
			return fmt.Errorf("%w: %s", ErrInvalidMeta, pgErr.Message)
		}
		return wrapErr(err)
	}
	if err := tx.Commit(ctx); err != nil {
		if commitRejected(err) {
			return wrapErr(err)
		}
		return fmt.Errorf("%w (%w): %w", ErrCommitUnknown, ErrUnavailable, err)
	}
	r.Group = group
	return nil
}

// insertTx - тело транзакции Insert; возвращает группу вставленной строки.
func insertTx(ctx context.Context, tx pgx.Tx, r *Record) (int64, error) {
	// блокировка снимается сама в конце транзакции (COMMIT или ROLLBACK)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, r.SHA256); err != nil {
		return 0, err
	}
	var dup PhotoRef
	err := tx.QueryRow(ctx,
		`SELECT id, "group" FROM photos WHERE sha256 = $1 ORDER BY id LIMIT 1`, r.SHA256).Scan(&dup.ID, &dup.Group)
	switch {
	case err == nil:
		return 0, &DuplicateError{SHA256: r.SHA256, Existing: dup}
	case !errors.Is(err, pgx.ErrNoRows):
		return 0, err
	}
	var group *int64 // nil -> DEFAULT-подобное поведение: COALESCE берёт nextval
	if r.Group != 0 {
		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM photos WHERE "group" = $1)`, r.Group).Scan(&exists); err != nil {
			return 0, err
		}
		if !exists {
			return 0, ErrGroupNotFound
		}
		group = &r.Group
	}
	var meta any // nil -> NULL в колонке facesearch
	if r.FaceSearch != nil {
		meta = string(r.FaceSearch)
	}
	var got int64
	err = tx.QueryRow(ctx, `
		INSERT INTO photos (id, file, facesearch, sha256, size_bytes, width, height, created_at, "group")
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, COALESCE($9, nextval('photos_group_seq')))
		RETURNING "group"`,
		r.ID, r.File, meta, r.SHA256, r.SizeBytes, r.Width, r.Height, r.CreatedAt, group).Scan(&got)
	return got, err
}

// FindSHA256 - самое раннее фото с этим sha256 (по индексу photos_sha256_idx).
func (p *Postgres) FindSHA256(ctx context.Context, sha256 string) (PhotoRef, error) {
	ctx, cancel := p.withTimeout(ctx)
	defer cancel()
	var ref PhotoRef
	err := p.pool.QueryRow(ctx,
		`SELECT id, "group" FROM photos WHERE sha256 = $1 ORDER BY id LIMIT 1`, sha256).Scan(&ref.ID, &ref.Group)
	if errors.Is(err, pgx.ErrNoRows) {
		return PhotoRef{}, ErrNotFound
	}
	return ref, wrapErr(err)
}

// Duplicates читает все строки повторяющихся sha256 одним запросом; Keep - первая строка каждого sha256
// (минимальный id), Drop - остальные. Порядок элементов - по Keep.ID.
// Таймаута queryTimeout здесь нет: на сотнях миллионов строк GROUP BY по всей таблице идёт минуты.
func (p *Postgres) Duplicates(ctx context.Context) ([]Duplicate, error) {
	out, err := p.duplicates(ctx)
	return out, wrapErr(err)
}

func (p *Postgres) duplicates(ctx context.Context) ([]Duplicate, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT sha256, id, "group", file FROM photos
		WHERE sha256 IN (SELECT sha256 FROM photos GROUP BY sha256 HAVING count(*) > 1)
		ORDER BY sha256, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Duplicate{}
	for rows.Next() {
		var (
			sha, file string
			ref       PhotoRef
		)
		if err := rows.Scan(&sha, &ref.ID, &ref.Group, &file); err != nil {
			return nil, err
		}
		if n := len(out); n > 0 && out[n-1].SHA256 == sha {
			out[n-1].Drop = append(out[n-1].Drop, ref)
			out[n-1].DropFiles = append(out[n-1].DropFiles, file)
		} else {
			out = append(out, Duplicate{SHA256: sha, Keep: ref})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// uuid в PostgreSQL сравниваются побайтно, как bytes.Compare
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i].Keep.ID[:], out[j].Keep.ID[:]) < 0 })
	return out, nil
}

// DeleteDuplicate удаляет строку, только если остаётся более раннее фото с тем же sha256: самую раннюю
// копию этот метод не удалит никогда, даже при повторном или одновременном запуске.
func (p *Postgres) DeleteDuplicate(ctx context.Context, id uuid.UUID) (string, error) {
	ctx, cancel := p.withTimeout(ctx)
	defer cancel()
	file, err := p.deleteDuplicate(ctx, id)
	return file, wrapErr(err)
}

func (p *Postgres) deleteDuplicate(ctx context.Context, id uuid.UUID) (string, error) {
	var file string
	err := p.pool.QueryRow(ctx, `
		DELETE FROM photos s
		WHERE s.id = $1
		  AND EXISTS (SELECT 1 FROM photos k WHERE k.sha256 = s.sha256 AND k.id < s.id)
		RETURNING s.file`, id).Scan(&file)
	if !errors.Is(err, pgx.ErrNoRows) {
		return file, err
	}
	var exists bool
	if err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM photos WHERE id = $1)`, id).Scan(&exists); err != nil {
		return "", err
	}
	if exists {
		return "", ErrNotDuplicate
	}
	return "", ErrNotFound
}

func (p *Postgres) Get(ctx context.Context, id uuid.UUID) (*Record, error) {
	ctx, cancel := p.withTimeout(ctx)
	defer cancel()
	r := Record{ID: id}
	var meta []byte
	err := p.pool.QueryRow(ctx, `
		SELECT file, facesearch, sha256, size_bytes, width, height, created_at, "group"
		FROM photos WHERE id = $1`, id).
		Scan(&r.File, &meta, &r.SHA256, &r.SizeBytes, &r.Width, &r.Height, &r.CreatedAt, &r.Group)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, wrapErr(err)
	}
	r.FaceSearch = meta // NULL в колонке -> nil
	return &r, nil
}

// ListGroup читает всю группу одним запросом по индексу photos_group_idx.
// facesearch читается, только если он нужен: иначе БД не достаёт JSON из TOAST и не передаёт его.
func (p *Postgres) ListGroup(ctx context.Context, group int64, withFaceSearch bool) ([]Record, error) {
	ctx, cancel := p.withTimeout(ctx)
	defer cancel()
	out, err := p.listGroup(ctx, group, withFaceSearch)
	return out, wrapErr(err)
}

func (p *Postgres) listGroup(ctx context.Context, group int64, withFaceSearch bool) ([]Record, error) {
	face := "NULL::jsonb"
	if withFaceSearch {
		face = "facesearch"
	}
	rows, err := p.pool.Query(ctx, `
		SELECT id, file, `+face+`, sha256, size_bytes, width, height, created_at
		FROM photos WHERE "group" = $1 ORDER BY id`, group)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		r := Record{Group: group}
		var meta []byte
		if err := rows.Scan(&r.ID, &r.File, &meta, &r.SHA256, &r.SizeBytes, &r.Width, &r.Height, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.FaceSearch = meta
		out = append(out, r)
	}
	return out, rows.Err()
}
