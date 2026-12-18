package lifecycle

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCloseRunsInReverseOrder(t *testing.T) {
	var s Stack
	var order []string
	for _, name := range []string{"первый", "второй", "третий"} {
		name := name
		s.Add(name, func() error { order = append(order, name); return nil })
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"третий", "второй", "первый"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("порядок %v, ожидали %v", order, want)
	}
}

func TestCloseContinuesAfterErrorAndAggregates(t *testing.T) {
	var s Stack
	var closed []string
	s.Add("a", func() error { closed = append(closed, "a"); return nil })
	s.Add("b", func() error { closed = append(closed, "b"); return errors.New("сломалось b") })
	s.Add("c", func() error { closed = append(closed, "c"); return errors.New("сломалось c") })

	err := s.Close()
	if err == nil {
		t.Fatal("ожидали ошибку")
	}

	// Сбой "c" и "b" не помешал закрыть более ранний "a".
	if want := []string{"c", "b", "a"}; !reflect.DeepEqual(closed, want) {
		t.Fatalf("закрыто %v, ожидали %v", closed, want)
	}

	msg := err.Error()
	if !strings.Contains(msg, "b: сломалось b") || !strings.Contains(msg, "c: сломалось c") {
		t.Errorf("в ошибке должны быть имена ресурсов: %q", msg)
	}
	if errs, ok := err.(Errors); !ok || len(errs) != 2 {
		t.Errorf("ожидали Errors из двух ошибок, получили %#v", err)
	}
}

func TestCloseRecoversFromPanic(t *testing.T) {
	var s Stack
	closed := false
	s.Add("ранний", func() error { closed = true; return nil })
	s.Add("паникёр", func() error { panic("бум") })

	err := s.Close()
	if err == nil || !strings.Contains(err.Error(), "паникёр: паника: бум") {
		t.Fatalf("err = %v", err)
	}
	if !closed {
		t.Fatal("паника в одной очистке не должна мешать остальным")
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	var s Stack
	calls := 0
	s.Add("x", func() error { calls++; return nil })

	s.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("очистка вызвана %d раз, ожидали 1", calls)
	}
}

func TestEmptyStack(t *testing.T) {
	var s Stack
	if err := s.Close(); err != nil {
		t.Fatalf("пустой стек: %v", err)
	}
}

func TestConcurrentAddAndClose(t *testing.T) {
	var s Stack
	var calls int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	const n = 50
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			s.Add("r", func() error { atomic.AddInt32(&calls, 1); return nil })
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	close(start)
	wg.Wait()

	// Каждая очистка выполнена ровно один раз: либо стеком в Close, либо
	// сразу в Add, если тот пришёл после Close.
	if got := atomic.LoadInt32(&calls); got != n {
		t.Fatalf("выполнено %d очисток из %d", got, n)
	}
}

func TestAddAfterCloseRunsImmediately(t *testing.T) {
	var s Stack
	var reported []string
	s.OnError = func(name string, err error) { reported = append(reported, name+": "+err.Error()) }
	s.Close()

	ran := false
	s.Add("поздний", func() error { ran = true; return nil })
	if !ran {
		t.Fatal("очистка, добавленная после Close, должна выполниться сразу")
	}

	s.Add("сбойный", func() error { return errors.New("не закрылся") })
	s.Add("паникёр", func() error { panic("бум") })
	want := []string{"сбойный: не закрылся", "паникёр: паника: бум"}
	if !reflect.DeepEqual(reported, want) {
		t.Fatalf("OnError получил %v, ожидали %v", reported, want)
	}

	// Повторный Close не выполняет их ещё раз.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSecondCloseWaitsForFirst(t *testing.T) {
	var s Stack
	release := make(chan struct{})
	started := make(chan struct{})
	finished := make(chan struct{})
	s.Add("медленный", func() error {
		close(started)
		<-release
		close(finished)
		return nil
	})

	go s.Close()
	<-started

	second := make(chan struct{})
	go func() {
		s.Close()
		close(second)
	}()

	select {
	case <-second:
		t.Fatal("второй Close вернулся, пока первый ещё закрывает")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("второй Close не дождался первого")
	}
	select {
	case <-finished:
	default:
		t.Fatal("второй Close вернулся раньше, чем закончилась очистка")
	}
}

func TestOnErrorReportsAtTheMomentOfFailure(t *testing.T) {
	var s Stack
	var events []string

	s.OnError = func(name string, err error) { events = append(events, "ошибка "+name+": "+err.Error()) }
	s.Add("журнал", func() error { events = append(events, "закрыт журнал"); return nil })
	s.Add("хранилище", func() error { return errors.New("не сбросился буфер") })

	s.Close()

	// Сбой хранилища (создано позже) обработан, пока журнал ещё открыт — его
	// закрытие идёт после.
	want := []string{"ошибка хранилище: не сбросился буфер", "закрыт журнал"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("события %v, ожидали %v", events, want)
	}
}
