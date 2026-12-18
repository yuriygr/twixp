package badgecache

import (
	"errors"
	"io/ioutil"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"twixp/internal/app"
	"twixp/internal/domain"
)

// fakeAPI — app.TwitchAPI, считающий запросы каталогов. Прочие методы не
// нужны: встроенный nil-интерфейс уронит тест, если до них дойдёт.
type fakeAPI struct {
	app.TwitchAPI

	mu       sync.Mutex
	global   int
	channels map[string]int
	err      error
	url      string // URL, который отдаёт «сеть»
}

func newFake(url string) *fakeAPI { return &fakeAPI{channels: make(map[string]int), url: url} }

func (f *fakeAPI) GlobalBadges() (map[domain.Badge]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.global++
	if f.err != nil {
		return nil, f.err
	}
	return map[domain.Badge]string{{Name: "moderator", Version: "1"}: f.url}, nil
}

func (f *fakeAPI) ChannelBadges(ch domain.Channel) (map[domain.Badge]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.channels[ch.ID]++
	if f.err != nil {
		return nil, f.err
	}
	return map[domain.Badge]string{{Name: "subscriber", Version: "0"}: f.url + "/" + ch.ID}, nil
}

func (f *fakeAPI) calls() (int, map[string]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := make(map[string]int)
	for k, v := range f.channels {
		c[k] = v
	}
	return f.global, c
}

// setNow подменяет часы.
func setNow(t *testing.T, at time.Time) {
	t.Helper()
	now = func() time.Time { return at }
	t.Cleanup(func() { now = time.Now })
}

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func globalURL(t *testing.T, a *API) string {
	t.Helper()
	b, err := a.GlobalBadges()
	if err != nil {
		t.Fatal(err)
	}
	return b[domain.Badge{Name: "moderator", Version: "1"}]
}

// Свежий файл с прошлого запуска — без сети; повторный вызов не читает диск.
func TestFreshFromDiskNoNetwork(t *testing.T) {
	dir := t.TempDir()
	setNow(t, t0)
	if got := globalURL(t, New(newFake("u1"), dir)); got != "u1" {
		t.Fatalf("первый запуск: %q", got)
	}

	setNow(t, t0.Add(23*time.Hour))
	fake := newFake("u2")
	a := New(fake, dir)
	if got := globalURL(t, a); got != "u1" {
		t.Fatalf("свежий кэш: %q", got)
	}
	os.Remove(filepath.Join(dir, "global.json"))
	if got := globalURL(t, a); got != "u1" {
		t.Fatalf("повтор из памяти: %q", got)
	}
	if g, _ := fake.calls(); g != 0 {
		t.Fatalf("сеть дёрнута %d раз", g)
	}
}

// Устаревший — сеть, файл перезаписан.
func TestStaleRefetchesAndRewrites(t *testing.T) {
	dir := t.TempDir()
	setNow(t, t0)
	globalURL(t, New(newFake("u1"), dir))

	setNow(t, t0.Add(25*time.Hour))
	fake := newFake("u2")
	if got := globalURL(t, New(fake, dir)); got != "u2" {
		t.Fatalf("устаревший кэш: %q", got)
	}
	if g, _ := fake.calls(); g != 1 {
		t.Fatalf("запросов %d", g)
	}

	// Новый процесс через час видит перезаписанный файл.
	setNow(t, t0.Add(26*time.Hour))
	fake = newFake("u3")
	if got := globalURL(t, New(fake, dir)); got != "u2" {
		t.Fatalf("после перезаписи: %q", got)
	}
	if g, _ := fake.calls(); g != 0 {
		t.Fatalf("запросов %d", g)
	}
}

// Устаревший в памяти долгоживущего процесса тоже обновляется.
func TestStaleInMemoryRefetches(t *testing.T) {
	setNow(t, t0)
	fake := newFake("u1")
	a := New(fake, t.TempDir())
	globalURL(t, a)
	setNow(t, t0.Add(25*time.Hour))
	fake.url = "u2"
	if got := globalURL(t, a); got != "u2" {
		t.Fatalf("%q", got)
	}
}

// Сеть недоступна — отдаём устаревший; без кэша — ошибка.
func TestStaleOnNetworkError(t *testing.T) {
	dir := t.TempDir()
	setNow(t, t0)
	globalURL(t, New(newFake("u1"), dir))

	setNow(t, t0.Add(48*time.Hour))
	fake := newFake("u2")
	fake.err = errors.New("нет сети")
	if got := globalURL(t, New(fake, dir)); got != "u1" {
		t.Fatalf("устаревший при ошибке: %q", got)
	}
	if _, err := New(fake, t.TempDir()).GlobalBadges(); err == nil {
		t.Fatal("без кэша ошибка сети должна дойти до вызывающего")
	}
}

// Битый файл, чужая версия, слишком большой — идём в сеть и перезаписываем.
func TestBadFileRefetches(t *testing.T) {
	big := make([]byte, maxFileBytes+10)
	for i := range big {
		big[i] = ' '
	}
	for name, data := range map[string][]byte{
		"битый":    []byte("{не json"),
		"версия":   []byte(`{"version":99,"fetched_at":"2026-12-01T12:00:00Z","badges":[]}`),
		"без даты": []byte(`{"version":1,"badges":[]}`),
		"большой":  big,
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, "global.json")
		if err := ioutil.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		setNow(t, t0)
		fake := newFake("u1")
		if got := globalURL(t, New(fake, dir)); got != "u1" {
			t.Fatalf("%s: %q", name, got)
		}
		if g, _ := fake.calls(); g != 1 {
			t.Fatalf("%s: запросов %d", name, g)
		}
		if _, ok := readFile(path); !ok {
			t.Fatalf("%s: файл не перезаписан", name)
		}
	}
}

// У каждого канала свой файл; ID, негодный для имени файла, — мимо кэша.
func TestChannelsSeparateFiles(t *testing.T) {
	dir := t.TempDir()
	setNow(t, t0)
	fake := newFake("u")
	a := New(fake, dir)
	for _, id := range []string{"1", "2", "1"} {
		b, err := a.ChannelBadges(domain.Channel{ID: id})
		if err != nil {
			t.Fatal(err)
		}
		if got := b[domain.Badge{Name: "subscriber", Version: "0"}]; got != "u/"+id {
			t.Fatalf("канал %s: %q", id, got)
		}
	}
	if _, c := fake.calls(); c["1"] != 1 || c["2"] != 1 {
		t.Fatalf("запросы %v", c)
	}
	for _, name := range []string{"channel-1.json", "channel-2.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}

	a.ChannelBadges(domain.Channel{ID: "../x"})
	a.ChannelBadges(domain.Channel{ID: "../x"})
	if _, c := fake.calls(); c["../x"] != 2 {
		t.Fatalf("негодный ID: %v", c)
	}
}

// Пустой каталог кэша — всё напрямую в api, на диск ничего.
func TestNoDirPassThrough(t *testing.T) {
	fake := newFake("u")
	a := New(fake, "")
	a.GlobalBadges()
	a.GlobalBadges()
	if g, _ := fake.calls(); g != 2 {
		t.Fatalf("запросов %d", g)
	}
}

// Параллельные вызовы (под -race).
func TestConcurrent(t *testing.T) {
	a := New(newFake("u"), t.TempDir())
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := a.GlobalBadges(); err != nil {
					t.Error(err)
				}
				if _, err := a.ChannelBadges(domain.Channel{ID: string(rune('a' + i%3))}); err != nil {
					t.Error(err)
				}
			}
		}(i)
	}
	wg.Wait()
}
