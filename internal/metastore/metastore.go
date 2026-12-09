// Package metastore хранит метаинформацию фото (служебные поля + JSON клиента).
package metastore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

var (
	ErrNotFound = errors.New("фото не найдено")
	// ErrInvalidMeta - БД отвергла данные (например, число вне диапазона numeric в jsonb).
	ErrInvalidMeta = errors.New("метаданные не принимаются базой данных")
	// ErrGroupNotFound - указанной группы (group) нет: в существующую группу можно добавлять,
	// новую выдаёт только сервер.
	ErrGroupNotFound = errors.New("группа не найдена")
	// ErrDuplicate - файл с таким sha256 уже есть в хранилище. Insert возвращает *DuplicateError,
	// errors.Is(err, ErrDuplicate) для неё истинно.
	ErrDuplicate = errors.New("файл уже есть в хранилище (совпадает sha256)")
	// ErrNotDuplicate - DeleteDuplicate отказался удалять фото: более раннего фото с тем же sha256 нет,
	// то есть это единственная (или оставляемая) копия.
	ErrNotDuplicate = errors.New("фото не дубль: более раннего фото с тем же sha256 нет")
	// ErrUnavailable - БД недоступна или не ответила за отведённое время (обрыв связи, перезапуск сервера БД,
	// таймаут запроса). Временная ошибка: API отвечает 503, запрос можно повторить.
	ErrUnavailable = errors.New("база данных недоступна")
	// ErrCommitUnknown - связь с БД пропала во время COMMIT в Insert: строка могла сохраниться, а могла и нет.
	// Записанную картинку в этом случае удалять нельзя (строка без файла - потеря данных).
	// errors.Is(err, ErrUnavailable) для неё тоже истинно.
	ErrCommitUnknown = errors.New("неизвестно, сохранена ли запись: связь с базой данных прервалась во время COMMIT")
)

// PhotoRef - ссылка на фото: id и его группа.
type PhotoRef struct {
	ID    uuid.UUID
	Group int64
}

// DuplicateError - отказ Insert: фото с тем же sha256 уже есть. Existing - самое раннее из них (минимальный id).
type DuplicateError struct {
	SHA256   string
	Existing PhotoRef
}

func (e *DuplicateError) Error() string {
	return fmt.Sprintf("%v: %s (group %d)", ErrDuplicate, e.Existing.ID, e.Existing.Group)
}

func (e *DuplicateError) Is(target error) bool { return target == ErrDuplicate }

// Duplicate - фото с одинаковым sha256 (через API такие не появляются: это строки, вставленные в обход него).
// Keep - самый ранний (минимальный id, uuid7 растёт со временем), Drop - остальные в порядке id.
type Duplicate struct {
	SHA256 string
	Keep   PhotoRef
	Drop   []PhotoRef
	// DropFiles - пути к картинкам (photos.file) фото из Drop, в том же порядке: по ним -dedupe убирает
	// файл, если строка уже удалена прошлым прерванным запуском.
	DropFiles []string
}

type Record struct {
	ID   uuid.UUID
	File string // путь к картинке относительно корня хранилища, разделитель "/"
	// FaceSearch - JSON клиента (объект) в нормализованном виде; nil - facesearch не передавали (в БД NULL).
	FaceSearch json.RawMessage
	// Group объединяет фото одной группы (альбом, папка, серия). При Insert 0 - выдать новую группу, иначе добавить в существующую;
	// после Insert содержит итоговое значение.
	Group int64

	SHA256    string
	SizeBytes int64
	Width     int
	Height    int
	CreatedAt time.Time
}

// Store - всё, что API нужно от хранилища метаданных.
type Store interface {
	// Insert добавляет фото. Если фото с тем же sha256 уже есть, возвращает *DuplicateError (ErrDuplicate) -
	// эта проверка идёт раньше проверки группы. Проверка и вставка атомарны: два одновременных Insert
	// одного файла не сохранят две копии.
	Insert(ctx context.Context, r *Record) error
	// FindSHA256 - самое раннее фото с этим sha256 (быстрая проверка до записи картинки); нет такого - ErrNotFound.
	FindSHA256(ctx context.Context, sha256 string) (PhotoRef, error)
	// Duplicates - все sha256, у которых больше одного фото, в порядке Keep.ID; нет дублей - пустой список.
	Duplicates(ctx context.Context) ([]Duplicate, error)
	// DeleteDuplicate удаляет строку фото, только если есть более раннее фото с тем же sha256 (ErrNotDuplicate),
	// и возвращает путь к картинке из photos.file - файл удаляет вызывающий, после строки. Нет фото - ErrNotFound.
	DeleteDuplicate(ctx context.Context, id uuid.UUID) (file string, err error)
	Get(ctx context.Context, id uuid.UUID) (*Record, error)
	// ListGroup возвращает все фото группы в порядке загрузки (по id: uuid7 растёт со временем).
	// Для несуществующей группы список пуст. FaceSearch заполняется только при withFaceSearch: JSON бывает
	// большим (до max_facesearch_kb на фото), и без надобности его из БД не читают.
	ListGroup(ctx context.Context, group int64, withFaceSearch bool) ([]Record, error)
	Ping(ctx context.Context) error
}

// Memory - хранилище в памяти для тестов.
type Memory struct {
	mu        sync.Mutex
	recs      map[uuid.UUID]Record
	groups    map[int64]bool
	lastGroup int64
	// Fail, если задан, возвращается из Insert (проверка отката записи картинки).
	Fail error
}

func NewMemory() *Memory {
	return &Memory{recs: map[uuid.UUID]Record{}, groups: map[int64]bool{}}
}

func (m *Memory) Insert(_ context.Context, r *Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail != nil {
		return m.Fail
	}
	if ref, ok := m.firstSHA256(r.SHA256); ok {
		return &DuplicateError{SHA256: r.SHA256, Existing: ref}
	}
	switch {
	case r.Group == 0:
		m.lastGroup++
		r.Group = m.lastGroup
		m.groups[r.Group] = true
	case !m.groups[r.Group]:
		return ErrGroupNotFound
	}
	m.recs[r.ID] = *r
	return nil
}

// Put добавляет запись как есть, без проверок дублей и группы: в тестах так создаются дубли,
// оставшиеся от старых версий сервера.
func (m *Memory) Put(r Record) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recs[r.ID] = r
	m.groups[r.Group] = true
	m.lastGroup = max(m.lastGroup, r.Group)
}

// firstSHA256 - фото с минимальным id среди фото с этим sha256. Вызывается под m.mu.
func (m *Memory) firstSHA256(sha string) (PhotoRef, bool) {
	var (
		ref   PhotoRef
		found bool
	)
	for _, r := range m.recs {
		if r.SHA256 == sha && (!found || bytes.Compare(r.ID[:], ref.ID[:]) < 0) {
			ref, found = PhotoRef{ID: r.ID, Group: r.Group}, true
		}
	}
	return ref, found
}

func (m *Memory) FindSHA256(_ context.Context, sha string) (PhotoRef, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ref, ok := m.firstSHA256(sha); ok {
		return ref, nil
	}
	return PhotoRef{}, ErrNotFound
}

func (m *Memory) Duplicates(context.Context) ([]Duplicate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	bySHA := map[string][]PhotoRef{}
	fileOf := map[uuid.UUID]string{}
	for _, r := range m.recs {
		bySHA[r.SHA256] = append(bySHA[r.SHA256], PhotoRef{ID: r.ID, Group: r.Group})
		fileOf[r.ID] = r.File
	}
	out := []Duplicate{}
	for sha, refs := range bySHA {
		if len(refs) < 2 {
			continue
		}
		sortRefs(refs)
		d := Duplicate{SHA256: sha, Keep: refs[0], Drop: refs[1:]}
		for _, ref := range d.Drop {
			d.DropFiles = append(d.DropFiles, fileOf[ref.ID])
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i].Keep.ID[:], out[j].Keep.ID[:]) < 0 })
	return out, nil
}

func (m *Memory) DeleteDuplicate(_ context.Context, id uuid.UUID) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.recs[id]
	if !ok {
		return "", ErrNotFound
	}
	if first, _ := m.firstSHA256(r.SHA256); first.ID == id {
		return "", ErrNotDuplicate
	}
	delete(m.recs, id)
	return r.File, nil
}

// sortRefs упорядочивает по id так же, как PostgreSQL сравнивает uuid (побайтно).
func sortRefs(refs []PhotoRef) {
	sort.Slice(refs, func(i, j int) bool { return bytes.Compare(refs[i].ID[:], refs[j].ID[:]) < 0 })
}

func (m *Memory) Get(_ context.Context, id uuid.UUID) (*Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.recs[id]
	if !ok {
		return nil, ErrNotFound
	}
	return &r, nil
}

func (m *Memory) ListGroup(_ context.Context, group int64, withFaceSearch bool) ([]Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Record
	for _, r := range m.recs {
		if r.Group == group {
			if !withFaceSearch {
				r.FaceSearch = nil
			}
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID.String() < out[j].ID.String() })
	return out, nil
}

func (m *Memory) Ping(context.Context) error { return nil }
