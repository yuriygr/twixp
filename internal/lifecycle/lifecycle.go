// Package lifecycle — стек очистки: ресурсы, созданные при запуске
// приложения, освобождаются в порядке, обратном порядку создания.
//
// Каждый ресурс регистрирует свою очистку сразу после успешного
// создания, а Close вызывает их все в обратном порядке и собирает ошибки.
// Это заменяет каскад вида `if c.X != nil { c.X.Close() }`, где порядок
// держится только на внимательности автора, а новый ресурс легко забыть
// добавить (или добавить не туда).
package lifecycle

import (
	"fmt"
	"strings"
	"sync"
)

type entry struct {
	name string
	fn   func() error
}

// Stack — стек очистки. Нулевое значение готово к работе; безопасен для
// параллельного использования.
type Stack struct {
	// OnError, если задан, вызывается сразу в момент сбоя очистки, а не
	// только в итоговой ошибке Close. Это нужно, чтобы сообщение попало в
	// журнал: очистки выполняются в обратном порядке, и сам журнал (создан
	// рано) закрывается почти последним, то есть пока он открыт, ошибки
	// более поздних ресурсов ещё можно записать, а после Close уже нет.
	OnError func(name string, err error)

	mu      sync.Mutex
	entries []entry
	closed  bool
}

// Add регистрирует очистку ресурса. name попадает в сообщение об ошибке,
// чтобы по нему было видно, какой именно ресурс не закрылся.
func (s *Stack) Add(name string, fn func() error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.entries = append(s.entries, entry{name: name, fn: fn})
}

// Close выполняет все зарегистрированные очистки в обратном порядке. Сбой
// одной не мешает остальным: ресурс, который не закрылся, не должен
// оставлять открытыми те, что были созданы раньше (паника в очистке тоже
// считается сбоем этой очистки). Все ошибки собираются в одну (тип
// Errors); если их не было — nil. Повторный Close ничего не делает.
func (s *Stack) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	entries := s.entries
	s.entries = nil
	s.mu.Unlock()

	var errs Errors
	for i := len(entries) - 1; i >= 0; i-- {
		if err := run(entries[i].fn); err != nil {
			if s.OnError != nil {
				s.OnError(entries[i].name, err)
			}
			errs = append(errs, fmt.Errorf("%s: %v", entries[i].name, err))
		}
	}

	if len(errs) == 0 {
		return nil
	}
	return errs
}

// run вызывает fn, превращая панику в ошибку.
func run(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("паника: %v", r)
		}
	}()
	return fn()
}

// Errors — несколько ошибок как одна. (errors.Join появился только в Go
// 1.20, а проект собирается Go 1.10.8.)
type Errors []error

func (e Errors) Error() string {
	parts := make([]string, len(e))
	for i, err := range e {
		parts[i] = err.Error()
	}
	return strings.Join(parts, "; ")
}
