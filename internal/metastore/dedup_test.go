package metastore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func randomSHA() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// newRec - запись с новым uuid7 (id растут в порядке создания).
func newRec(sha string, group int64) *Record {
	id, _ := uuid.NewV7()
	return &Record{
		ID: id, File: "2026/10/" + id.String() + ".jpg", FaceSearch: []byte(`{}`),
		SHA256: sha, SizeBytes: 10, Width: 3, Height: 4, Group: group,
		CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
}

// checkDedup - защита от дублей, общая для Memory и Postgres. seed кладёт запись в обход проверок (так в базе
// появляются дубли, вставленные мимо API); track регистрирует id для удаления в конце теста.
// В базе могут быть и чужие строки, поэтому Duplicates проверяется только по sha256 этого теста.
func checkDedup(t *testing.T, s Store, seed func(r *Record), track func(id uuid.UUID)) {
	t.Helper()
	ctx := context.Background()
	shaA, shaB, shaC := randomSHA(), randomSHA(), randomSHA()
	insert := func(r *Record) *Record {
		t.Helper()
		track(r.ID)
		if err := s.Insert(ctx, r); err != nil {
			t.Fatalf("Insert %s: %v", r.ID, err)
		}
		return r
	}
	mine := func() []Duplicate {
		t.Helper()
		all, err := s.Duplicates(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []Duplicate
		for _, d := range all {
			if d.SHA256 == shaA || d.SHA256 == shaB || d.SHA256 == shaC {
				out = append(out, d)
			}
		}
		return out
	}

	a1 := insert(newRec(shaA, 0))
	c1 := insert(newRec(shaC, 0))
	if a1.Group == c1.Group {
		t.Fatal("фото без group должны получить разные группы")
	}

	// повторная вставка того же sha256 - DuplicateError с самым ранним фото; проверка дубля раньше
	// проверки группы (несуществующая группа тоже даёт дубль, а не ErrGroupNotFound)
	for _, group := range []int64{0, a1.Group, c1.Group, c1.Group + 1_000_000} {
		r := newRec(shaA, group)
		track(r.ID)
		err := s.Insert(ctx, r)
		dup, ok := errors.AsType[*DuplicateError](err)
		if !ok || !errors.Is(err, ErrDuplicate) || dup.SHA256 != shaA || dup.Existing != (PhotoRef{a1.ID, a1.Group}) {
			t.Fatalf("дубль в группу %d: %v", group, err)
		}
		if _, err := s.Get(ctx, r.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("отклонённый дубль сохранён: %v", err)
		}
	}
	if ref, err := s.FindSHA256(ctx, shaA); err != nil || ref != (PhotoRef{a1.ID, a1.Group}) {
		t.Fatalf("FindSHA256(A): %+v, %v", ref, err)
	}
	if _, err := s.FindSHA256(ctx, shaB); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FindSHA256 неизвестного sha256: ожидалась ErrNotFound, получено %v", err)
	}
	if d := mine(); len(d) != 0 {
		t.Fatalf("дублей ещё нет, получено %+v", d)
	}

	// старые дубли: у B копии в группах A и C, у A - копия в группе C
	b1 := insert(newRec(shaB, c1.Group))
	b2, b3, a2 := newRec(shaB, a1.Group), newRec(shaB, c1.Group), newRec(shaA, c1.Group)
	for _, r := range []*Record{b2, b3, a2} {
		track(r.ID)
		seed(r)
	}
	got := mine()
	want := []Duplicate{
		{SHA256: shaA, Keep: PhotoRef{a1.ID, a1.Group}, Drop: []PhotoRef{{a2.ID, a2.Group}}},
		{SHA256: shaB, Keep: PhotoRef{b1.ID, b1.Group}, Drop: []PhotoRef{{b2.ID, b2.Group}, {b3.ID, b3.Group}}},
	}
	if len(got) != len(want) {
		t.Fatalf("Duplicates: %+v, ожидалось %+v", got, want)
	}
	for i := range want {
		if got[i].SHA256 != want[i].SHA256 || got[i].Keep != want[i].Keep || len(got[i].Drop) != len(want[i].Drop) {
			t.Fatalf("Duplicates[%d]: %+v, ожидалось %+v", i, got[i], want[i])
		}
		for j := range want[i].Drop {
			if got[i].Drop[j] != want[i].Drop[j] {
				t.Fatalf("Duplicates[%d].Drop[%d]: %+v, ожидалось %+v", i, j, got[i].Drop[j], want[i].Drop[j])
			}
		}
	}

	// DeleteDuplicate: оставляемую копию и одиночное фото не удаляет, лишние - удаляет и отдаёт путь к файлу
	for _, keep := range []uuid.UUID{a1.ID, b1.ID, c1.ID} {
		if _, err := s.DeleteDuplicate(ctx, keep); !errors.Is(err, ErrNotDuplicate) {
			t.Fatalf("DeleteDuplicate(%s): ожидалась ErrNotDuplicate, получено %v", keep, err)
		}
	}
	if _, err := s.DeleteDuplicate(ctx, uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteDuplicate несуществующего: ожидалась ErrNotFound, получено %v", err)
	}
	for _, r := range []*Record{a2, b3, b2} {
		file, err := s.DeleteDuplicate(ctx, r.ID)
		if err != nil || file != r.File {
			t.Fatalf("DeleteDuplicate(%s): %q, %v", r.ID, file, err)
		}
		if _, err := s.Get(ctx, r.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("после DeleteDuplicate фото %s осталось: %v", r.ID, err)
		}
		if _, err := s.DeleteDuplicate(ctx, r.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("повторный DeleteDuplicate: ожидалась ErrNotFound, получено %v", err)
		}
	}
	if d := mine(); len(d) != 0 {
		t.Fatalf("после удаления остались дубли: %+v", d)
	}
	for _, r := range []*Record{a1, b1, c1} {
		if _, err := s.Get(ctx, r.ID); err != nil {
			t.Fatalf("оставляемое фото %s пропало: %v", r.ID, err)
		}
	}
}

func TestMemoryDedup(t *testing.T) {
	m := NewMemory()
	checkDedup(t, m, func(r *Record) { m.Put(*r) }, func(uuid.UUID) {})

	// пустое хранилище - пустой (не nil) список
	if d, err := NewMemory().Duplicates(context.Background()); err != nil || d == nil || len(d) != 0 {
		t.Fatalf("Duplicates пустого хранилища: %#v, %v", d, err)
	}
}
