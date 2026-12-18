package applog

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeClock подменяет часы журнала; возвращает функцию "сдвинуть время".
func fakeClock(t *testing.T) func(time.Duration) {
	t.Helper()
	cur := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	now = func() time.Time { return cur }
	t.Cleanup(func() { now = time.Now; rename = os.Rename })
	return func(d time.Duration) { cur = cur.Add(d) }
}

func size(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func TestRotation(t *testing.T) {
	fakeClock(t)
	dir := t.TempDir()
	w := newRotatingFile(dir, 100)
	if w == nil {
		t.Fatal("не открылся")
	}
	defer w.Close()

	line := []byte(strings.Repeat("a", 39) + "\n") // 40 байт
	for i := 0; i < 2; i++ {
		w.Write(line)
	}
	w.Write([]byte(strings.Repeat("b", 39) + "\n")) // 120 > 100 — ротация

	path := filepath.Join(dir, fileName)
	old, err := os.ReadFile(path + ".old")
	if err != nil || len(old) != 80 {
		t.Fatalf(".old: %d байт, %v", len(old), err)
	}
	cur, _ := os.ReadFile(path)
	if string(cur) != strings.Repeat("b", 39)+"\n" {
		t.Fatalf("текущий файл: %q", cur)
	}
}

func TestRotateOnOpenWhenTooBig(t *testing.T) {
	fakeClock(t)
	dir := t.TempDir()
	path := filepath.Join(dir, fileName)
	os.WriteFile(path, make([]byte, 150), 0644)

	w := newRotatingFile(dir, 100)
	if w == nil {
		t.Fatal("не открылся")
	}
	defer w.Close()
	if size(t, path) != 0 || size(t, path+".old") != 150 {
		t.Fatal("большой файл должен смениться уже при открытии")
	}
}

// Сменить файл не удаётся (его держит антивирус): журнал не повторяет
// ротацию на каждой записи, не теряет прежний .old и не растёт без предела.
func TestFailedRotation(t *testing.T) {
	advance := fakeClock(t)
	dir := t.TempDir()
	path := filepath.Join(dir, fileName)
	os.WriteFile(path+".old", []byte("прежний журнал"), 0644)

	renames := 0
	busy := true
	rename = func(from, to string) error {
		renames++
		if busy {
			return errors.New("файл занят")
		}
		return os.Rename(from, to)
	}

	w := newRotatingFile(dir, 100)
	if w == nil {
		t.Fatal("не открылся")
	}
	defer w.Close()

	line := []byte(strings.Repeat("x", 9) + "\n") // 10 байт
	for i := 0; i < 100; i++ {
		w.Write(line)
	}

	if renames != 1 {
		t.Fatalf("попыток ротации: %d, ожидали одну до истечения паузы", renames)
	}
	if got, _ := os.ReadFile(path + ".old"); string(got) != "прежний журнал" {
		t.Fatalf("неудачная ротация не должна трогать .old: %q", got)
	}
	data, _ := os.ReadFile(path)
	if limit := 100*overflowFactor + len(overflowNote); len(data) > limit {
		t.Fatalf("журнал вырос до %d байт, предел %d", len(data), limit)
	}
	if strings.Count(string(data), overflowNote) != 1 {
		t.Fatalf("пометка о переполнении должна быть ровно одна:\n%s", data)
	}

	// Через минуту файл отпустили — ротация проходит, записи снова идут.
	busy = false
	advance(rotateRetry)
	w.Write([]byte("после\n"))

	if renames != 2 {
		t.Fatalf("после паузы должна быть вторая попытка, всего %d", renames)
	}
	if got, _ := os.ReadFile(path); string(got) != "после\n" {
		t.Fatalf("после ротации: %q", got)
	}
	if got, _ := os.ReadFile(path + ".old"); !strings.Contains(string(got), overflowNote) {
		t.Fatal(".old должен содержать переполненный журнал")
	}
}

func TestWriteAfterCloseIsDropped(t *testing.T) {
	fakeClock(t)
	dir := t.TempDir()
	w := newRotatingFile(dir, 100)
	w.Close()
	if n, err := w.Write([]byte("x")); n != 1 || err != nil {
		t.Fatalf("Write после Close: %d, %v", n, err)
	}
	if size(t, filepath.Join(dir, fileName)) != 0 {
		t.Fatal("после Close в файл писать нельзя")
	}
}
