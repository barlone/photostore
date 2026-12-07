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
// Запись атомарная: <root>/tmp/*.part -> fsync -> rename. Файл неизменяем, перезаписи нет.
package filestore

import (
	"encoding/binary"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	tmpDirName = "tmp"
	partSuffix = ".part"
	// Недописанные временные файлы старше этого возраста удаляются при старте.
	staleTmpAge = time.Hour
)

type Store struct {
	root string
	tmp  string
}

// Open создаёт папки хранилища и удаляет зависшие временные файлы от прошлых запусков.
func Open(root string) (*Store, error) {
	s := &Store{root: root, tmp: filepath.Join(root, tmpDirName)}
	if err := os.MkdirAll(s.tmp, 0o755); err != nil {
		return nil, err
	}
	s.cleanTmp()
	return s, nil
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
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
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
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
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
