package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func noSleep(t *testing.T) *int {
	t.Helper()
	var slept int
	sleep = func(time.Duration) { slept++ }
	t.Cleanup(func() { sleep = time.Sleep; rename = os.Rename })
	return &slept
}

func TestWriteReplacesFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "state.json")

	if err := Write(p, []byte("один")); err != nil {
		t.Fatal(err)
	}
	if err := Write(p, []byte("два")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(p)
	if err != nil || string(data) != "два" {
		t.Fatalf("содержимое %q, %v", data, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("после записи должен остаться один файл, есть %d", len(entries))
	}
}

func TestWriteRetriesBusyRename(t *testing.T) {
	slept := noSleep(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "state.json")

	fails := 2
	rename = func(from, to string) error {
		if fails > 0 {
			fails--
			return errors.New("доступ запрещён")
		}
		return os.Rename(from, to)
	}

	if err := Write(p, []byte("x")); err != nil {
		t.Fatalf("две неудачи из трёх попыток — запись должна пройти: %v", err)
	}
	if *slept != 2 {
		t.Fatalf("пауз между попытками: %d, ожидали 2", *slept)
	}
	if data, _ := os.ReadFile(p); string(data) != "x" {
		t.Fatalf("содержимое %q", data)
	}
}

func TestWriteGivesUpAndCleansTemp(t *testing.T) {
	noSleep(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "state.json")

	calls := 0
	rename = func(from, to string) error {
		calls++
		return errors.New("доступ запрещён")
	}

	if err := Write(p, []byte("x")); err == nil {
		t.Fatal("ожидали ошибку")
	}
	if calls != renameAttempts {
		t.Fatalf("попыток %d, ожидали %d", calls, renameAttempts)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("временный файл должен быть удалён, осталось %d", len(entries))
	}
}

func TestRemoveStale(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "state.json")
	old := time.Now().Add(-time.Hour)

	files := map[string]bool{ // имя → должно остаться
		"state.json":           true,
		"state.json.123456":    false,
		"state.json.bad":       true,
		"state.json.12a":       true,
		"state.json.":          true,
		"token.bin.987":        true,
		"state.json.fresh.555": true,
	}
	for name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(filepath.Join(dir, name), old, old)
	}
	fresh := filepath.Join(dir, "state.json.42")
	os.WriteFile(fresh, []byte("x"), 0600)
	files["state.json.42"] = true

	RemoveStale(p, time.Minute)

	for name, keep := range files {
		_, err := os.Stat(filepath.Join(dir, name))
		if keep && err != nil {
			t.Errorf("%s не должен удаляться: %v", name, err)
		}
		if !keep && err == nil {
			t.Errorf("%s должен быть удалён", name)
		}
	}
}
