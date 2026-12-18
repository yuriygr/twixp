// Package atomicfile — запись файла целиком "или старая версия, или
// новая, но никогда не половина".
package atomicfile

import (
	"io/ioutil"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// renameAttempts/renamePause — сколько раз пробовать заменить файл и
	// сколько ждать между попытками. На Windows антивирус или индексатор
	// открывает только что записанный файл на доли секунды, и MoveFileEx
	// в это время отказывает "доступ запрещён" — обычно хватает короткой
	// паузы, чтобы файл отпустили.
	renameAttempts = 3
	renamePause    = 75 * time.Millisecond
)

// rename/sleep — переменные ради тестов (имитация занятого файла без
// настоящего антивируса).
var (
	rename = os.Rename
	sleep  = time.Sleep
)

// Write пишет data во временный файл рядом с path и переименовывает
// его поверх целевого: обрыв питания или падение посередине записи не
// оставит наполовину записанный (а значит нечитаемый) файл.
//
// Имя временного файла — "<имя>.<число>" (ioutil.TempFile), уникальное,
// поэтому две параллельные записи в один и тот же path не наступают
// друг другу на ноги. Права у файла — 0600 (так создаёт TempFile).
// Каталог должен уже существовать. Остатки временных файлов после
// падения убирает RemoveStale.
//
// Замечание для Windows: Rename поверх файла, который в этот момент
// открыт другим читателем, может не удаться. Write повторяет замену
// несколько раз с паузой; если файл так и не отпустили, возвращается
// ошибка, а вызывающий код, для которого запись необязательна (кэш),
// просто игнорирует её.
func Write(path string, data []byte) error {
	f, err := ioutil.TempFile(filepath.Dir(path), filepath.Base(path)+".")
	if err != nil {
		return err
	}
	tmp := f.Name()

	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}

	for attempt := 1; ; attempt++ {
		err = rename(tmp, path)
		if err == nil {
			return nil
		}
		if attempt >= renameAttempts {
			break
		}
		sleep(renamePause)
	}
	os.Remove(tmp)
	return err
}

// RemoveStale удаляет оставшиеся от прерванных Write временные файлы
// для path — только своего шаблона "<имя>.<цифры>" и только старше
// olderThan (более свежий может принадлежать записи, которая идёт прямо
// сейчас). Ошибки игнорируются: это уборка, а не часть работы.
func RemoveStale(path string, olderThan time.Duration) {
	dir := filepath.Dir(path)
	prefix := filepath.Base(path) + "."

	entries, err := ioutil.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !isTempName(e.Name(), prefix) {
			continue
		}
		if time.Since(e.ModTime()) < olderThan {
			continue
		}
		os.Remove(filepath.Join(dir, e.Name()))
	}
}

// isTempName сообщает, похоже ли name на временный файл Write с
// префиксом prefix ("state.json." → "state.json.123456").
func isTempName(name, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	rest := name[len(prefix):]
	if rest == "" {
		return false
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}
