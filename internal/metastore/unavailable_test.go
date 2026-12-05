package metastore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestUnavailable(t *testing.T) {
	opErr := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"отказ в соединении", fmt.Errorf("failed to connect: %w", opErr), true},
		{"обрыв", fmt.Errorf("failed to receive message: %w", io.ErrUnexpectedEOF), true},
		{"соединение закрыто", fmt.Errorf("x: %w", pgconn.ErrConnClosed), true},
		{"таймаут запроса", context.DeadlineExceeded, true},
		{"перезапуск сервера", &pgconn.PgError{Code: "57P01", SeverityUnlocalized: "FATAL"}, true},
		{"БД запускается", &pgconn.PgError{Code: "57P03", SeverityUnlocalized: "FATAL"}, true},
		{"too_many_connections", &pgconn.PgError{Code: "53300", SeverityUnlocalized: "FATAL"}, true},
		{"statement_timeout", &pgconn.PgError{Code: "57014", SeverityUnlocalized: "ERROR"}, true},
		{"клиент ушёл", context.Canceled, false},
		{"ошибка запроса", &pgconn.PgError{Code: "42703", SeverityUnlocalized: "ERROR"}, false},
		{"нет строк", pgx.ErrNoRows, false},
	} {
		if got := unavailable(c.err); got != c.want {
			t.Errorf("%s: unavailable = %v, ожидалось %v", c.name, got, c.want)
		}
		if c.want && !errors.Is(wrapErr(c.err), ErrUnavailable) {
			t.Errorf("%s: wrapErr не даёт ErrUnavailable", c.name)
		}
	}
}

// safeToRetryErr - как ошибка "conn closed" из pgconn: SafeToRetry() == true, хотя COMMIT мог уйти в БД.
type safeToRetryErr struct{}

func (safeToRetryErr) Error() string     { return "conn closed" }
func (safeToRetryErr) SafeToRetry() bool { return true }
func (safeToRetryErr) Unwrap() error     { return pgconn.ErrConnClosed }

func TestCommitRejected(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool // true - COMMIT точно не выполнен, картинку можно удалять
	}{
		{"сервер откатил транзакцию", pgx.ErrTxCommitRollback, true},
		{"ошибка ERROR на COMMIT", &pgconn.PgError{Code: "40001", Severity: "ОШИБКА", SeverityUnlocalized: "ERROR"}, true},
		{"обрыв после отправки", fmt.Errorf("failed to receive message: %w", io.ErrUnexpectedEOF), false},
		{"таймаут ожидания ответа", context.DeadlineExceeded, false},
		{"остановка сервера (FATAL)", &pgconn.PgError{Code: "57P01", SeverityUnlocalized: "FATAL"}, false},
		// ответ на COMMIT оборвался: pgx отдаёт "conn closed" с SafeToRetry, а COMMIT уже выполнен
		{"conn closed после отправки", safeToRetryErr{}, false},
	} {
		if got := commitRejected(c.err); got != c.want {
			t.Errorf("%s: commitRejected = %v, ожидалось %v", c.name, got, c.want)
		}
	}
}
