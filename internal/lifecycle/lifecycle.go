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
	// Для очисток, добавленных после Close (см. Add), это единственный
	// способ узнать об их сбое.
	OnError func(name string, err error)

	mu      sync.Mutex
	entries []entry
	closed  bool
	// done закрывается, когда первый Close выполнил все очистки.
	done chan struct{}
}

// Add регистрирует очистку ресурса. name попадает в сообщение об ошибке,
// чтобы по нему было видно, какой именно ресурс не закрылся.
//
// Если Close уже вызван, очистка выполняется сразу, в вызывающей
// горутине: ресурс создан, когда закрывать его по общему порядку уже
// поздно (например, вход завершился, когда приложение уже выходит), и
// без этого он остался бы открытым. Ошибка (и паника) такой очистки
// уходит в OnError.
func (s *Stack) Add(name string, fn func() error) {
	s.mu.Lock()
	if !s.closed {
		s.entries = append(s.entries, entry{name: name, fn: fn})
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	if err := run(fn); err != nil && s.OnError != nil {
		s.OnError(name, err)
	}
}

// Close выполняет все зарегистрированные очистки в обратном порядке. Сбой
// одной не мешает остальным: ресурс, который не закрылся, не должен
// оставлять открытыми те, что были созданы раньше (паника в очистке тоже
// считается сбоем этой очистки). Все ошибки собираются в одну (тип
// Errors); если их не было — nil.
//
// Повторный Close очисток не повторяет и возвращает nil, но сначала ждёт,
// пока закончится первый: вызывающий второй Close вправе считать, что
// после возврата всё уже закрыто. Поэтому сама очистка не должна вызывать
// Close того же стека — она ждала бы сама себя.
func (s *Stack) Close() error {
	s.mu.Lock()
	if s.done == nil {
		s.done = make(chan struct{})
	}
	done := s.done
	if s.closed {
		s.mu.Unlock()
		<-done
		return nil
	}
	s.closed = true
	entries := s.entries
	s.entries = nil
	s.mu.Unlock()

	defer close(done)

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
