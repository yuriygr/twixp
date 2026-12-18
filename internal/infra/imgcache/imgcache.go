// Package imgcache — дисковый кэш картинок (аватарки каналов, иконки
// бейджей) поверх любого способа их скачать.
//
// Ключ кэша — сам URL. Twitch отдаёт такие картинки по неизменяемым
// адресам (новая аватарка получает новое имя файла, у бейджа свой
// UUID), поэтому устаревшего содержимого под тем же URL не бывает, и
// проверять свежесть или перекачивать не нужно: устаревший файл
// просто перестаёт запрашиваться. Ограничивать приходится только
// размер кэша на диске — самые давно не использованные файлы
// вытесняются (см. Cache.prune).
package imgcache

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"image"
	_ "image/jpeg" // регистрация декодеров для image.Decode ниже
	_ "image/png"
	"io"
	"io/ioutil"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"twixp/internal/infra/atomicfile"
)

const (
	fileExt = ".img"
	// staleTempAge — через сколько подвисший временный файл (остаток
	// от падения посреди записи) считается мусором и удаляется.
	staleTempAge = time.Hour

	// maxPixels — потолок размера картинки в пикселях, проверяемый по
	// заголовку ДО декодирования. Размер файла тут ничего не говорит:
	// PNG 12000×12000 из одного цвета весит сотни килобайт, а в памяти
	// занимает больше 500 МиБ — на 386 это фатальный OOM, который не
	// перехватить. Настоящие аватарки Twitch — 300×300, бейджи — 72×72.
	maxPixels = 1024 * 1024
)

// Downloader скачивает сырые байты картинки по URL.
type Downloader func(url string) ([]byte, error)

// NewHTTPDownloader возвращает Downloader поверх HTTP-клиента: GET по
// адресу, успехом считается только статус 200. Размер ответа ограничен
// maxBytes — чтобы неожиданно огромный ответ не съел память на слабой
// машине (настоящие аватарки и иконки на порядки меньше).
func NewHTTPDownloader(client *http.Client, maxBytes int64) Downloader {
	return func(url string) ([]byte, error) {
		resp, err := client.Get(url)
		if err != nil {
			return nil, fmt.Errorf("скачать: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("скачать: статус %d", resp.StatusCode)
		}

		// Читаем на байт больше лимита: так отличаем "ровно лимит" от
		// "обрезано лимитом".
		data, err := ioutil.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		if err != nil {
			return nil, fmt.Errorf("скачать: %v", err)
		}
		if int64(len(data)) > maxBytes {
			return nil, fmt.Errorf("скачать: картинка больше %d байт", maxBytes)
		}
		return data, nil
	}
}

// Cache — дисковый кэш. Безопасен для параллельного использования.
type Cache struct {
	dir      string
	maxBytes int64
	download Downloader

	// mu охраняет учёт размера: total — суммарный размер файлов кэша,
	// известный без обхода каталога; scanned — total уже посчитан полным
	// обходом (делается один раз, при первой записи). Каталог обходится
	// снова, только когда total превысил лимит.
	mu      sync.Mutex
	total   int64
	scanned bool
	scans   int // сколько раз обходили каталог (для тестов)
}

// New создаёт кэш в каталоге dir (создаётся при первой записи) с
// ограничением maxBytes на суммарный размер файлов. download зовётся
// только при промахе.
func New(dir string, maxBytes int64, download Downloader) *Cache {
	return &Cache{dir: dir, maxBytes: maxBytes, download: download}
}

func (c *Cache) path(url string) string {
	sum := sha1.Sum([]byte(url))
	return filepath.Join(c.dir, hex.EncodeToString(sum[:])+fileExt)
}

// Fetch возвращает декодированную картинку: с диска, если она там
// есть, иначе скачивает, сохраняет и возвращает. Подходит под
// ui.ImageFetcher (метод-значение c.Fetch).
//
// Сбой кэша (нельзя прочитать, записать, повреждён файл) никогда не
// превращается в ошибку для вызывающего кода — кэш лишь оптимизация,
// в худшем случае просто идём в сеть, как и без него. Ошибкой
// возвращается только то, что не удалось получить саму картинку.
func (c *Cache) Fetch(url string) (image.Image, error) {
	p := c.path(url)

	if data, err := ioutil.ReadFile(p); err == nil {
		if img, derr := decode(data); derr == nil {
			// Отметка "использовалось сейчас" — по ней вытесняем самое
			// давно не нужное.
			now := time.Now()
			os.Chtimes(p, now, now)
			return img, nil
		}
		log.Printf("imgcache: повреждённый файл кэша, перекачиваем: %s", filepath.Base(p))
		if os.Remove(p) == nil {
			c.account(-int64(len(data)))
		}
	}

	data, err := c.download(url)
	if err != nil {
		return nil, err
	}

	// Декодируем ДО записи: в кэш попадает только то, что реально
	// картинка (а не, скажем, HTML-страница с ошибкой от прокси).
	img, err := decode(data)
	if err != nil {
		return nil, fmt.Errorf("декодировать: %v", err)
	}

	if err := os.MkdirAll(c.dir, 0700); err != nil {
		log.Println("imgcache: создать каталог:", err)
		return img, nil
	}
	if err := atomicfile.Write(p, data); err != nil {
		log.Println("imgcache: записать:", err)
		return img, nil
	}

	c.account(int64(len(data)))
	return img, nil
}

// decode декодирует картинку, предварительно проверив по заголовку её
// размер в пикселях (см. maxPixels).
func decode(data []byte) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("пустая картинка %d×%d", cfg.Width, cfg.Height)
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return nil, fmt.Errorf("картинка %d×%d больше допустимого", cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, err
}

// account учитывает изменение суммарного размера кэша на delta байт и,
// если лимит превышен, вытесняет давние файлы. Первый вызов считает
// размер полным обходом каталога (там могут лежать файлы прошлых
// запусков); дальше обход нужен, только когда лимит превышен.
func (c *Cache) account(delta int64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.scanned {
		c.pruneLocked()
		return
	}
	c.total += delta
	if c.total > c.maxBytes {
		c.pruneLocked()
	}
}

// pruneLocked обходит каталог, пересчитывает c.total и держит
// суммарный размер кэша в пределах maxBytes: удаляет самые давно
// использованные файлы (по времени изменения, которое Fetch обновляет
// при каждом чтении). Заодно убирает давно оставшиеся временные файлы
// от прерванных записей. Вызывать под c.mu.
func (c *Cache) pruneLocked() {
	c.scans++
	entries, err := ioutil.ReadDir(c.dir)
	if err != nil {
		return
	}
	c.scanned = true
	c.total = 0

	var files []os.FileInfo
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if !strings.HasSuffix(e.Name(), fileExt) {
			if time.Since(e.ModTime()) > staleTempAge {
				os.Remove(filepath.Join(c.dir, e.Name()))
			}
			continue
		}
		files = append(files, e)
		total += e.Size()
	}

	c.total = total
	if total <= c.maxBytes {
		return
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].ModTime().Before(files[j].ModTime())
	})
	for _, f := range files {
		if total <= c.maxBytes {
			break
		}
		if err := os.Remove(filepath.Join(c.dir, f.Name())); err == nil {
			total -= f.Size()
		}
	}
	c.total = total
}
