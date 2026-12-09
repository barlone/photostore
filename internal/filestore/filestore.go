// Package filestore хранит картинки (фото) на диске.
//
// Раскладка: <root>/<ГГГГ>/<ММ>/<XX>/<YY>/<uuid>.jpg. Год и месяц (UTC) берутся из метки времени в uuid7,
// XX и YY - последние четыре hex-символа uuid (байты 14 и 15, случайные; по ним файл легко найти по id вручную).
// Путь вычисляется из id при загрузке (Rel) и записывается в БД (photos.file); читается файл уже по значению
// из БД (Abs), поэтому раскладку можно менять для новых файлов без переноса старых.
//
// Сотни миллионов файлов: папка месяца делится на 256*256 = 65536 конечных папок, равномерно по случайным
// битам. В каждой папке не больше 256 подпапок, а в конечной при 10 тыс. файлов помещается 655 млн фото
// в месяц - даже если весь архив загрузить за один месяц (cmd/photosdictload), папки не разрастаются. При обычном
// потоке (100 млн в год, ~8 млн в месяц) в конечной папке ~130 файлов. Папки по месяцам удобны для
// инкрементного бэкапа.
//
// Запись атомарная: <root>/tmp/*.part -> fsync -> rename -> fsync папки (и новых папок на пути к ней).
// Файл неизменяем, перезаписи нет.
package filestore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
)

const (
	tmpDirName = "tmp"
	partSuffix = ".part"
	// Недописанные временные файлы старше этого возраста удаляются при старте.
	staleTmpAge = time.Hour
	// Права картинок: владелец пишет, группа читает.
	fileMode = 0o640
)

type Store struct {
	root string
	tmp  string
}

// Open создаёт папки хранилища, проверяет, что в них можно писать, и удаляет зависшие временные файлы
// от прошлых запусков.
func Open(root string) (*Store, error) {
	s := &Store{root: root, tmp: filepath.Join(root, tmpDirName)}
	if err := os.MkdirAll(s.tmp, 0o755); err != nil {
		return nil, writeErr(root, err)
	}
	if err := s.checkWritable(); err != nil {
		return nil, err
	}
	s.cleanTmp()
	return s, nil
}

// checkWritable пробует записать файл туда, где Put создаёт файлы и папки: в tmp, в корень и в уже
// существующие папки текущего года и месяца. Без этой проверки сервер с папкой, созданной другим
// пользователем (например, при ручном запуске от root), стартовал бы и отвечал 500 на каждую загрузку.
// Новых папок проверка не создаёт: при недоступной БД systemd перезапускает службу каждые 5 с.
func (s *Store) checkWritable() error {
	now := time.Now().UTC()
	year := filepath.Join(s.root, fmt.Sprintf("%04d", now.Year()))
	dirs := []string{s.tmp, s.root, year, filepath.Join(year, fmt.Sprintf("%02d", int(now.Month())))}
	for i, dir := range dirs {
		if i >= 2 {
			if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
				break // папки года (или месяца) ещё нет: её создаст Put в корне (или в папке года)
			}
		}
		f, err := os.CreateTemp(dir, ".write-check-*")
		if err != nil {
			return writeErr(s.root, err)
		}
		name := f.Name()
		_ = f.Close()
		if err := os.Remove(name); err != nil {
			return writeErr(s.root, err)
		}
	}
	return nil
}

// writeErr - понятная ошибка нехватки прав: от какого пользователя работает процесс и что исправить.
func writeErr(root string, err error) error {
	who := "?"
	if u, uerr := user.Current(); uerr == nil {
		who = u.Username
	}
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("нет прав на запись в хранилище %s (процесс работает от пользователя %s): %w. "+
			"Папки хранилища должны принадлежать пользователю службы (User= в unit-файле); если их создал root "+
			"при ручном запуске, верните их: chown -R <пользователь>:<группа> %s", root, who, err, root)
	}
	return fmt.Errorf("папка хранилища %s: %w", root, err)
}

func (s *Store) cleanTmp() {
	entries, err := os.ReadDir(s.tmp)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), partSuffix) {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > staleTmpAge {
			_ = os.Remove(filepath.Join(s.tmp, e.Name()))
		}
	}
}

// Rel - путь к картинке относительно корня хранилища, с разделителем "/" на любой ОС.
// Именно он записывается в photos.file.
func Rel(id uuid.UUID) string {
	return path.Join(relDir(id), id.String()+".jpg")
}

// Path - полный путь к картинке (существование файла не проверяет).
func (s *Store) Path(id uuid.UUID) string {
	return filepath.Join(s.root, filepath.FromSlash(Rel(id)))
}

// Abs превращает путь из photos.file в полный путь. Путь из БД не должен выходить за корень хранилища.
func (s *Store) Abs(rel string) (string, error) {
	// fs.ValidPath знает только "/"; "\" и ":" на Windows дают выход за корень (..\x, C:x)
	if !fs.ValidPath(rel) || rel == "." || strings.ContainsAny(rel, `\:`) {
		return "", fmt.Errorf("недопустимый путь к файлу фото %q", rel)
	}
	return filepath.Join(s.root, filepath.FromSlash(rel)), nil
}

// relDir: для uuid7 - ГГГГ/ММ по метке времени и две папки по байтам 14 и 15 (в uuid7 они случайные;
// байты 6-7 у google/uuid - счётчик, а не случай, их брать нельзя). Другие версии сервер не выдаёт,
// но на всякий случай они раскладываются по первым двум байтам.
func relDir(id uuid.UUID) string {
	s := id.String() // 8-4-4-4-12: байты 14 и 15 - символы 32..35
	if id.Version() != 7 {
		return path.Join("other", s[0:2], s[2:4])
	}
	var b [8]byte
	copy(b[2:], id[:6]) // первые 48 бит uuid7 - миллисекунды Unix
	t := time.UnixMilli(int64(binary.BigEndian.Uint64(b[:]))).UTC()
	return path.Join(fmt.Sprintf("%04d", t.Year()), fmt.Sprintf("%02d", int(t.Month())), s[32:34], s[34:36])
}

// Put атомарно записывает картинку. Вызывается до записи метаданных: фото существует,
// только когда есть строка в БД, поэтому недописанный файл никому не виден.
func (s *Store) Put(id uuid.UUID, data []byte) (err error) {
	dst := s.Path(id)
	dir := filepath.Dir(dst)
	if err := s.mkdirAll(dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.tmp, "*"+partSuffix)
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	// CreateTemp создаёт файл с правами 0600; картинки должны читаться и группой службы (резервное
	// копирование, раздача файлов), как папки хранилища. Остальным доступа нет.
	if err = f.Chmod(fileMode); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, dst); err != nil {
		return err
	}
	// Без fsync папки имя файла может не пережить отключение питания, а строка в БД к тому времени
	// уже зафиксирована: получилась бы строка без файла.
	if err = syncDir(dir); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}

// mkdirAll создаёт папку dir внутри хранилища вместе с недостающими родителями. Обычный случай - папка
// уже есть (один Stat). Иначе путь проходится от корня, и после каждого уровня выполняется fsync
// родителя - в том числе когда папку только что создала параллельная загрузка и ещё не успела
// закрепить её сама.
func (s *Store) mkdirAll(dir string) error {
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return nil
	}
	rel, err := filepath.Rel(s.root, dir)
	if err != nil {
		return err
	}
	cur := s.root
	for _, name := range strings.Split(rel, string(filepath.Separator)) {
		parent := cur
		cur = filepath.Join(cur, name)
		if err := os.Mkdir(cur, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := syncDir(parent); err != nil {
			return err
		}
	}
	return nil
}

// syncDir - fsync папки: закрепляет на диске имена созданных в ней файлов и папок. На Windows папку
// так синхронизировать нельзя (и NTFS ведёт журнал метаданных сам) - там это пустая операция.
// EINVAL означает, что файловая система не умеет fsync для папок, - это не ошибка записи.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if errors.Is(err, syscall.EINVAL) {
		return nil
	}
	return err
}

// Remove удаляет картинку - откат, если метаданные записать не удалось.
func (s *Store) Remove(id uuid.UUID) error {
	err := os.Remove(s.Path(id))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// RemoveRel удаляет картинку по пути из photos.file (удаление дублей, photostore -dedupe -apply).
// Вызывается только после удаления строки из БД. Если файла уже нет, ошибка оборачивает fs.ErrNotExist.
func (s *Store) RemoveRel(rel string) error {
	p, err := s.Abs(rel)
	if err != nil {
		return err
	}
	return os.Remove(p)
}
