package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"photostore-api-gate/internal/config"
	"photostore-api-gate/internal/filestore"
	"photostore-api-gate/internal/metastore"
)

// runDedupe - режим photostore -dedupe [-apply]: без HTTP, с тем же конфигом, БД и папкой хранилища.
// Без apply только печатает отчёт.
func runDedupe(ctx context.Context, configPath string, apply bool, out io.Writer) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	files, err := filestore.Open(cfg.StoreDir)
	if err != nil {
		return err // в ошибке уже есть путь и, при нехватке прав, что исправить
	}
	db, err := metastore.OpenPostgres(ctx, cfg.DatabaseURL, 2, cfg.MigrateOnStart, cfg.DBQueryTimeout)
	if err != nil {
		return err
	}
	defer db.Close()
	return dedupe(ctx, db, files, apply, out)
}

// dedupe печатает дубли и, если apply, удаляет все копии из drop: сначала строку в БД, потом файл.
// Файл без строки - безвредный сирота, а строка без файла - потеря данных (500 на GET /photos/{id}),
// поэтому порядок именно такой. Ошибки отдельных фото не останавливают удаление остальных,
// но в конце возвращается ошибка.
func dedupe(ctx context.Context, db metastore.Store, files *filestore.Store, apply bool, out io.Writer) error {
	dups, err := db.Duplicates(ctx)
	if err != nil {
		return fmt.Errorf("поиск дублей: %w", err)
	}
	extra := 0
	for _, d := range dups {
		extra += len(d.Drop)
	}
	fmt.Fprintf(out, "повторяющихся sha256: %d, лишних копий: %d\n", len(dups), extra)
	for _, d := range dups {
		fmt.Fprintf(out, "%s…  оставить %s (group %d)\n", shortSHA(d.SHA256), d.Keep.ID, d.Keep.Group)
		for _, ref := range d.Drop {
			fmt.Fprintf(out, "               удалить  %s (group %d)\n", ref.ID, ref.Group)
		}
	}
	if extra == 0 {
		return nil
	}
	if !apply {
		fmt.Fprintln(out, "ничего не изменено. Если id фото хранятся во внешней базе, сначала переведите ссылки "+
			"с удаляемых фото на оставляемые (по GET /duplicates), затем удалите дубли: photostore -dedupe -apply")
		return nil
	}

	var deleted, failed, noFile, left int
	for _, d := range dups {
		for i, ref := range d.Drop {
			if ctx.Err() != nil {
				left++
				continue
			}
			file, err := db.DeleteDuplicate(ctx, ref.ID)
			switch {
			case errors.Is(err, metastore.ErrNotFound):
				// строки уже нет (повторный запуск после прерванного): убираем файл-сироту, если он остался.
				// Путь - из photos.file (фото старой раскладки лежит не там, где его ищет Remove по id).
				var err error
				if i < len(d.DropFiles) && d.DropFiles[i] != "" {
					if err = files.RemoveRel(d.DropFiles[i]); errors.Is(err, fs.ErrNotExist) {
						err = nil
					}
				} else {
					err = files.Remove(ref.ID)
				}
				if err != nil {
					fmt.Fprintf(out, "уже удалён   %s, но файл не удалился: %v\n", ref.ID, err)
					failed++
				} else {
					fmt.Fprintf(out, "уже удалён   %s\n", ref.ID)
					deleted++
				}
				continue
			case err != nil:
				fmt.Fprintf(out, "ОШИБКА       %s: %v\n", ref.ID, err)
				failed++
				continue
			}
			deleted++
			if err := files.RemoveRel(file); errors.Is(err, fs.ErrNotExist) {
				noFile++
				fmt.Fprintf(out, "удалён       %s (group %d; файла %s уже не было)\n", ref.ID, ref.Group, file)
			} else if err != nil {
				// строки уже нет, остался файл-сирота: данные целы, но место занято
				fmt.Fprintf(out, "удалён       %s (group %d), но файл %s не удалился: %v\n", ref.ID, ref.Group, file, err)
				failed++
			} else {
				fmt.Fprintf(out, "удалён       %s (group %d, %s)\n", ref.ID, ref.Group, file)
			}
		}
	}
	if left > 0 {
		fmt.Fprintf(out, "прервано: не обработано %d копий\n", left)
	}
	fmt.Fprintf(out, "итого: удалено копий %d из %d, ошибок %d", deleted, extra, failed)
	if noFile > 0 {
		fmt.Fprintf(out, ", без файла %d", noFile)
	}
	fmt.Fprintln(out)
	if failed > 0 || left > 0 {
		return fmt.Errorf("удалено %d копий из %d, ошибок %d, не обработано %d", deleted, extra, failed, left)
	}
	return nil
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha + strings.Repeat(" ", 12-len(sha))
}
