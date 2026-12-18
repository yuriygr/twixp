// Package badgecache — дисковый кэш каталогов бейджей Twitch (какой URL
// картинки у каждой пары set_id/id). Каталоги меняются редко, а без кэша
// каждый запуск начинался с запросов к Helix на каждый открытый канал.
package badgecache

import (
	"encoding/json"
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"twixp/internal/app"
	"twixp/internal/domain"
	"twixp/internal/infra/atomicfile"
)

const (
	// formatVersion — версия формата файла; файл другой версии
	// считается отсутствующим.
	formatVersion = 1
	// maxAge — сколько каталог считается свежим и берётся без сети.
	maxAge = 24 * time.Hour
	// maxFileBytes — больше этого файл кэша не читаем (считаем битым).
	maxFileBytes = 1 << 20
	// staleTempAge — остатки прерванных записей старше этого удаляются.
	staleTempAge = time.Hour
)

// now — подменяется в тестах.
var now = time.Now

// file — содержимое файла кэша. Бейджи списком: ключ карты
// domain.Badge — структура, ключом JSON-объекта она быть не может.
type file struct {
	Version   int       `json:"version"`
	FetchedAt time.Time `json:"fetched_at"`
	Badges    []badge   `json:"badges"`
}

type badge struct {
	SetID string `json:"set_id"`
	ID    string `json:"id"`
	URL   string `json:"url"`
}

// entry — каталог в памяти и время его загрузки из сети.
type entry struct {
	badges    map[domain.Badge]string
	fetchedAt time.Time
}

func (e entry) fresh() bool {
	age := now().Sub(e.fetchedAt)
	return age >= 0 && age < maxAge
}

// API — app.TwitchAPI, у которого GlobalBadges/ChannelBadges идут через
// кэш (память → диск → сеть); остальные методы — напрямую. Безопасен для
// вызова из нескольких горутин. Возвращаемые карты общие — только чтение.
type API struct {
	app.TwitchAPI

	dir string

	mu  sync.Mutex
	mem map[string]entry // по имени файла
}

// New оборачивает api. dir — каталог файлов кэша (создаётся при первой
// записи); пустой dir — без кэша, все вызовы идут в api.
func New(api app.TwitchAPI, dir string) *API {
	return &API{TwitchAPI: api, dir: dir, mem: make(map[string]entry)}
}

// GlobalBadges — глобальный каталог через кэш.
func (a *API) GlobalBadges() (map[domain.Badge]string, error) {
	return a.get("global.json", a.TwitchAPI.GlobalBadges)
}

// ChannelBadges — каталог канала через кэш, файл на канал.
func (a *API) ChannelBadges(channel domain.Channel) (map[domain.Badge]string, error) {
	fetch := func() (map[domain.Badge]string, error) { return a.TwitchAPI.ChannelBadges(channel) }
	if !safeID(channel.ID) {
		return fetch()
	}
	return a.get("channel-"+channel.ID+".json", fetch)
}

// get: свежий каталог — из памяти или с диска; иначе сеть. Сеть не
// ответила, а устаревший каталог есть — отдаём его.
func (a *API) get(name string, fetch func() (map[domain.Badge]string, error)) (map[domain.Badge]string, error) {
	if a.dir == "" {
		return fetch()
	}
	path := filepath.Join(a.dir, name)

	a.mu.Lock()
	e, ok := a.mem[name]
	a.mu.Unlock()
	if !ok {
		e, ok = readFile(path)
		if ok {
			a.remember(name, e)
		}
	}
	if ok && e.fresh() {
		return e.badges, nil
	}

	badges, err := fetch()
	if err != nil {
		if ok {
			log.Printf("badgecache: %s: сеть недоступна (%v), берём устаревший каталог", name, err)
			return e.badges, nil
		}
		return nil, err
	}

	fresh := entry{badges: badges, fetchedAt: now()}
	a.remember(name, fresh)
	if err := writeFile(a.dir, path, fresh); err != nil {
		log.Printf("badgecache: записать %s: %v", name, err)
	}
	return badges, nil
}

func (a *API) remember(name string, e entry) {
	a.mu.Lock()
	a.mem[name] = e
	a.mu.Unlock()
}

// readFile читает каталог с диска; false — файла нет, он битый или
// другой версии (тогда идём в сеть).
func readFile(path string) (entry, bool) {
	f, err := os.Open(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("badgecache: открыть %s: %v", filepath.Base(path), err)
		}
		return entry{}, false
	}
	defer f.Close()

	data, err := ioutil.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		log.Printf("badgecache: прочитать %s: %v", filepath.Base(path), err)
		return entry{}, false
	}
	e, err := decode(data)
	if err != nil {
		log.Printf("badgecache: %s: %v, загружаем заново", filepath.Base(path), err)
		return entry{}, false
	}
	return e, true
}

func decode(data []byte) (entry, error) {
	if len(data) > maxFileBytes {
		return entry{}, fmt.Errorf("файл больше %d байт", maxFileBytes)
	}
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return entry{}, err
	}
	if f.Version != formatVersion {
		return entry{}, fmt.Errorf("версия формата %d", f.Version)
	}
	if f.FetchedAt.IsZero() {
		return entry{}, fmt.Errorf("нет времени загрузки")
	}
	badges := make(map[domain.Badge]string, len(f.Badges))
	for _, b := range f.Badges {
		badges[domain.Badge{Name: b.SetID, Version: b.ID}] = b.URL
	}
	return entry{badges: badges, fetchedAt: f.FetchedAt}, nil
}

func writeFile(dir, path string, e entry) error {
	f := file{Version: formatVersion, FetchedAt: e.fetchedAt, Badges: make([]badge, 0, len(e.badges))}
	for k, v := range e.badges {
		f.Badges = append(f.Badges, badge{SetID: k.Name, ID: k.Version, URL: v})
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	atomicfile.RemoveStale(path, staleTempAge)
	return atomicfile.Write(path, data)
}

// safeID — ID канала годится в имя файла (Twitch выдаёт числовые ID).
func safeID(id string) bool {
	if id == "" || len(id) > 32 {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}
