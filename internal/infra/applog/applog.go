// Package applog настраивает журнал приложения: стандартный log пишет в
// файл в каталоге данных, а не в никуда (у GUI-приложения нет консоли).
package applog

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
)

const (
	fileName = "twixp.log"

	// maxLogBytes — при каком размере файл журнала сменяется новым.
	// Прежний уходит в twixp.log.old (один, предыдущий замещается), так что
	// журнал занимает на диске не больше удвоенного лимита. Без этого файл
	// рос бы вечно, а приложение неделями висит в трее на машине, где диск
	// считается единицами гигабайт, и при повторяющейся ошибке (обрыв сети,
	// отозванный токен) пишет заметно быстрее обычного.
	maxLogBytes = 1 << 20
)

// Open направляет стандартный log в файл twixp.log в каталоге dir
// (создаётся при необходимости) с ограничением размера. Возвращает объект
// для Close — вызывающий код закрывает его при выходе; nil, если открыть
// файл не удалось (приложение тогда просто работает без журнала).
func Open(dir string) io.Closer {
	w := newRotatingFile(dir, maxLogBytes)
	if w == nil {
		return nil
	}

	log.SetOutput(w)
	log.SetFlags(log.LstdFlags)
	return w
}

// rotatingFile — io.WriteCloser поверх файла журнала, сменяющий файл по
// достижении лимита. Безопасен для параллельной записи (log вызывает
// Write из любых горутин).
type rotatingFile struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
}

// newRotatingFile открывает (дописывая в конец) файл журнала в dir. Если он
// уже больше лимита — сначала ротирует: так перезапуск приложения сам по
// себе тоже не даёт файлу вырасти. nil — открыть не удалось.
func newRotatingFile(dir string, max int64) *rotatingFile {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil
	}

	w := &rotatingFile{path: filepath.Join(dir, fileName), max: max}
	if err := w.open(); err != nil {
		return nil
	}

	if w.size >= w.max {
		if err := w.rotate(); err != nil {
			w.f.Close()
			return nil
		}
	}
	return w
}

// open открывает файл на дозапись и запоминает его текущий размер.
func (w *rotatingFile) open() error {
	f, err := os.OpenFile(w.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	w.f, w.size = f, info.Size()
	return nil
}

// rotate закрывает текущий файл, делает его twixp.log.old (заменяя
// прежний) и открывает пустой. Вызывать под w.mu (или до публикации w).
func (w *rotatingFile) rotate() error {
	if w.f != nil {
		w.f.Close()
		w.f = nil
	}

	// Remove перед Rename: так не зависим от того, замещает ли Rename
	// существующий файл на конкретной файловой системе.
	old := w.path + ".old"
	os.Remove(old)
	if err := os.Rename(w.path, old); err != nil {
		// Не получилось переименовать (файл занят другой программой,
		// скажем антивирусом) — хуже, чем ничего, не делаем: продолжим
		// писать в тот же файл, а на следующей записи попробуем снова.
		return w.open()
	}
	return w.open()
}

// Write реализует io.Writer. Ошибки журнала не должны ронять
// приложение и не должны порождать новых записей в журнал (это был бы
// рекурсивный вызов log → Write), поэтому при проблемах с файлом
// запись молча отбрасывается, а Write сообщает об успехе.
func (w *rotatingFile) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.f == nil {
		return len(p), nil
	}

	if w.size+int64(len(p)) > w.max {
		if err := w.rotate(); err != nil || w.f == nil {
			return len(p), nil
		}
	}

	n, err := w.f.Write(p)
	w.size += int64(n)
	if err != nil {
		return len(p), nil
	}
	return n, nil
}

// Close реализует io.Closer.
func (w *rotatingFile) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}
