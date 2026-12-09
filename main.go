// photostore - REST API хранилища фотографий: картинки (JPEG) на файловой системе,
// метаинформация в PostgreSQL. Сделан на основе scanstore (хранилище сканов документов), но без привязки
// к документам: JSON поиска по лицу (поле facesearch) хранится целиком в одноимённой колонке.
//
//	photostore [-config config.ini]
//	photostore -gen-token
//	photostore [-config config.ini] -dedupe [-apply]   отчёт о дублях (sha256) / удаление лишних копий, без HTTP
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"photostore-api-gate/internal/api"
	"photostore-api-gate/internal/config"
	"photostore-api-gate/internal/filestore"
	"photostore-api-gate/internal/metastore"
)

func main() {
	configPath := flag.String("config", "config.ini", "путь к файлу конфигурации")
	genToken := flag.Bool("gen-token", false, "напечатать случайный api_token и выйти")
	dedupeMode := flag.Bool("dedupe", false, "напечатать дубли (фото с одинаковым sha256) и выйти, ничего не меняя")
	apply := flag.Bool("apply", false, "вместе с -dedupe: удалить лишние копии (строки в БД и файлы)")
	flag.Parse()

	if *genToken {
		b := make([]byte, 32)
		_, _ = rand.Read(b) // crypto/rand.Read не возвращает ошибок
		fmt.Println(base64.RawURLEncoding.EncodeToString(b))
		return
	}

	if *apply && !*dedupeMode {
		fmt.Fprintln(os.Stderr, "-apply используется только вместе с -dedupe")
		os.Exit(2)
	}
	if *dedupeMode {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err := runDedupe(ctx, *configPath, *apply, os.Stdout)
		stop()
		if err != nil {
			fmt.Fprintln(os.Stderr, "ошибка:", err)
			os.Exit(1)
		}
		return
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(*configPath, log); err != nil {
		log.Error("сервер остановлен с ошибкой", "err", err)
		os.Exit(1)
	}
}

func run(configPath string, log *slog.Logger) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	files, err := filestore.Open(cfg.StoreDir)
	if err != nil {
		return err // в ошибке уже есть путь и, при нехватке прав, что исправить
	}

	// Ctrl+C и Ctrl+Break на Windows приходят как os.Interrupt
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cfg.MigrateOnStart {
		log.Info("подключение к БД и проверка схемы (создание недостающего индекса на большой таблице идёт долго)")
	}
	db, err := metastore.OpenPostgres(ctx, cfg.DatabaseURL, cfg.DBMaxConns, cfg.MigrateOnStart, cfg.DBQueryTimeout)
	if err != nil {
		return err
	}
	defer db.Close()

	srv := &http.Server{
		Addr: cfg.Addr,
		Handler: api.New(api.Options{
			APIToken:           cfg.APIToken,
			MaxUploadBytes:     cfg.MaxUploadBytes,
			MaxFaceSearchBytes: cfg.MaxFaceSearchBytes,
			MaxImagePixels:     cfg.MaxImagePixels,
			MaxParallelJPEG:    cfg.MaxParallelJPEG,
			MaxDecodeBytes:     cfg.MaxDecodeBytes,
			MaxParallelUploads: cfg.MaxParallelUploads,
		}, files, db, log).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute, // загрузка 20 МБ по медленному каналу
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("сервер запущен", "addr", cfg.Addr, "store", cfg.StoreDir)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("остановка: дожидаемся текущих запросов")
	shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
