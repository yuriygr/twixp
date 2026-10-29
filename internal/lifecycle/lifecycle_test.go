package lifecycle

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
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
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.Add("r", func() error { return nil })
		}()
	}
	wg.Wait()
	if err := s.Close(); err != nil {
		t.Fatal(err)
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
