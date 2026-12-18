package app

import (
	"bytes"
	"log"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"twixp/internal/domain"
)

func newTestSupervisor(w *ChatWorkspace, ev *fakeEvents) *ChatSupervisor {
	s := NewChatSupervisor(w, ev)
	s.retryDelays = []time.Duration{time.Millisecond, 2 * time.Millisecond}
	return s
}

// Временный сбой при восстановлении не стирает канал из сохранённого
// списка: он ждёт и открывается повторной попыткой на своём месте.
func TestRestoreTemporaryErrorKeepsChannel(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	store.saved = []domain.Channel{ch("A"), ch("B"), ch("C")}
	tr.setErr("A", tempError{"нет сети"})
	tr.setErr("C", tempError{"таймаут"})

	w := newTestWorkspace(tr, store)
	s := NewChatSupervisor(w, ev)
	s.retryDelays = []time.Duration{time.Hour} // повторов в этой части нет
	s.Restore(store)

	waitFor(t, "открытие B", func() bool { return len(w.List()) == 1 })
	waitFor(t, "попытки A и C", func() bool { return tr.connectCount("A") == 1 && tr.connectCount("C") == 1 })

	if store.saveCount() != 0 {
		t.Fatalf("Restore сохранил промежуточный список: %v", store.saves)
	}
	if got := channelIDs(w.Held()); !reflect.DeepEqual(got, []string{"A", "C"}) {
		t.Fatalf("удерживаются %v", got)
	}

	// Пользователь добавил канал — в сохранённом списке и удерживаемые, на
	// своих местах.
	if _, err := w.Add(ch("D")); err != nil {
		t.Fatal(err)
	}
	if got := store.savedIDs(); !reflect.DeepEqual(got, []string{"A", "B", "C", "D"}) {
		t.Fatalf("сохранено %v", got)
	}

	// Явный Add удерживаемого канала открывает его сразу, место то же.
	tr.setErr("C", nil)
	if _, err := w.Add(ch("C")); err != nil {
		t.Fatal(err)
	}
	if got := channelIDs(w.List()); !reflect.DeepEqual(got, []string{"B", "C", "D"}) {
		t.Fatalf("открыты %v", got)
	}

	s.Close()
	if len(ev.closedIDs()) != 0 {
		t.Fatalf("временный сбой не должен закрывать чаты: %v", ev.closedIDs())
	}
}

func TestRestoreRetriesUntilSuccess(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	store.saved = []domain.Channel{ch("A"), ch("B")}
	tr.setErr("A", tempError{"нет сети"})

	w := newTestWorkspace(tr, store)
	s := newTestSupervisor(w, ev)
	defer s.Close()
	s.Restore(store)

	waitFor(t, "несколько попыток A", func() bool { return tr.connectCount("A") >= 3 })
	tr.setErr("A", nil)
	waitFor(t, "A открылся", func() bool { return len(w.List()) == 2 })

	if got := channelIDs(w.List()); !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Fatalf("порядок %v, ожидали сохранённый [A B]", got)
	}
	if len(w.Held()) != 0 {
		t.Fatalf("удерживаются %v", w.Held())
	}
	if store.saveCount() != 0 {
		t.Fatal("открытие сохранённых каналов не меняет список и не сохраняет")
	}
	if ev.changedCount() < 2 {
		t.Fatalf("на каждый открытый канал ChannelsChanged, было %d", ev.changedCount())
	}

	// Повторы закончились.
	n := tr.connectCount("A")
	time.Sleep(20 * time.Millisecond)
	if tr.connectCount("A") != n {
		t.Fatal("после успеха попытки продолжаются")
	}
}

func TestRestorePermanentErrorDropsAndNotifies(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	store.saved = []domain.Channel{ch("A"), ch("B"), ch("C")}
	tr.setErr("B", errPermanent)

	w := newTestWorkspace(tr, store)
	s := newTestSupervisor(w, ev)
	defer s.Close()
	s.Restore(store)

	waitFor(t, "B закрыт", func() bool { return len(ev.closedIDs()) == 1 })
	waitFor(t, "A и C открыты", func() bool { return len(w.List()) == 2 })

	if got := ev.closedIDs(); !reflect.DeepEqual(got, []string{"B"}) {
		t.Fatalf("ChannelClosed для %v", got)
	}
	if got := store.savedIDs(); !reflect.DeepEqual(got, []string{"A", "C"}) {
		t.Fatalf("сохранено %v", got)
	}
	if tr.connectCount("B") != 1 {
		t.Fatal("постоянную ошибку повторять незачем")
	}
}

func TestCloseStopsRetries(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	store.saved = []domain.Channel{ch("A")}
	tr.setErr("A", tempError{"нет сети"})

	w := newTestWorkspace(tr, store)
	s := newTestSupervisor(w, ev)
	s.Restore(store)
	waitFor(t, "повторы идут", func() bool { return tr.connectCount("A") >= 2 })

	done := make(chan struct{})
	go func() { s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close не остановил повторы")
	}
	n := tr.connectCount("A")
	time.Sleep(20 * time.Millisecond)
	if tr.connectCount("A") != n {
		t.Fatal("после Close попытки продолжаются")
	}
	if got := store.savedIDs(); !reflect.DeepEqual(got, []string{"A"}) {
		t.Fatalf("сохранённый список %v", got)
	}
}

// Пользователь убрал канал, пока шло его восстановление: открыть его
// обратно нельзя.
func TestRemoveDuringRestoreConnect(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	store.saved = []domain.Channel{ch("A"), ch("B")}
	started, release := tr.gate("A")

	w := newTestWorkspace(tr, store)
	s := newTestSupervisor(w, ev)
	defer s.Close()
	s.Restore(store)
	<-started

	if err := w.Remove("A"); err != nil {
		t.Fatal(err)
	}
	if got := store.savedIDs(); !reflect.DeepEqual(got, []string{"B"}) {
		t.Fatalf("сохранено %v", got)
	}
	release()

	waitFor(t, "B открыт", func() bool { return len(w.List()) == 1 })
	if got := channelIDs(w.List()); !reflect.DeepEqual(got, []string{"B"}) {
		t.Fatalf("открыты %v", got)
	}
	waitFor(t, "читатель A закрыт", func() bool {
		rs := tr.readersFor("A")
		return len(rs) == 1 && rs[0].isClosed()
	})
}

func TestResubscribeFailedRemovesSavesAndNotifies(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	w := newTestWorkspace(tr, store)
	s := newTestSupervisor(w, ev)
	defer s.Close()
	w.Add(ch("1"))
	w.Add(ch("2"))

	s.ResubscribeFailed(ch("1"), errPermanent)
	if got := channelIDs(w.List()); !reflect.DeepEqual(got, []string{"2"}) {
		t.Fatalf("открыты %v", got)
	}
	if got := store.savedIDs(); !reflect.DeepEqual(got, []string{"2"}) {
		t.Fatalf("сохранено %v", got)
	}
	if got := ev.closedIDs(); !reflect.DeepEqual(got, []string{"1"}) {
		t.Fatalf("ChannelClosed для %v", got)
	}

	// Канал уже убран — в журнал не шумим, событие всё равно уходит.
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	s.ChannelRevoked(ch("1"), "user_removed")
	log.SetOutput(prev)
	if strings.Contains(buf.String(), "убрать канал") {
		t.Fatalf("лишняя запись в журнал: %q", buf.String())
	}
	if got := ev.closedIDs(); len(got) != 2 {
		t.Fatalf("события %v", got)
	}
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

func TestKeepProfilesFreshStopWaitsAndSilences(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	w := newTestWorkspace(tr, store)
	s := newTestSupervisor(w, ev)
	defer s.Close()
	w.Add(ch("1"))

	inLookup := make(chan struct{})
	releaseLookup := make(chan struct{})
	var once, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseLookup) }) }
	defer release() // иначе при провале теста s.Close ждал бы lookup вечно
	stop := s.KeepProfilesFresh(time.Hour, func(ids []string) ([]domain.Channel, error) {
		once.Do(func() { close(inLookup) })
		<-releaseLookup
		return []domain.Channel{{ID: "1", AvatarURL: "new.png"}}, nil
	})
	<-inLookup

	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("stop вернулся, пока идёт запрос")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("stop не дождался горутины")
	}

	if ev.changedCount() != 0 {
		t.Fatal("после stop не должно быть уведомлений")
	}
	stop() // повторный вызов безопасен
}

func TestKeepProfilesFreshMinimumInterval(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	w := newTestWorkspace(tr, store)
	s := newTestSupervisor(w, ev)
	defer s.Close()
	w.Add(ch("1"))

	for _, interval := range []time.Duration{0, -time.Second} {
		var calls int32
		stop := s.KeepProfilesFresh(interval, func(ids []string) ([]domain.Channel, error) {
			atomic.AddInt32(&calls, 1)
			return nil, nil
		})
		time.Sleep(30 * time.Millisecond)
		stop()
		if n := atomic.LoadInt32(&calls); n != 1 {
			t.Fatalf("interval=%v: %d запросов за 30 мс, ожидали 1", interval, n)
		}
	}
}

func TestKeepProfilesFreshSurvivesPanicAndCloseStopsIt(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	w := newTestWorkspace(tr, store)
	s := newTestSupervisor(w, ev)
	w.Add(ch("1"))

	prev := log.Writer()
	log.SetOutput(nopWriter{})
	defer log.SetOutput(prev)

	var calls int32
	stop := s.KeepProfilesFresh(time.Hour, func(ids []string) ([]domain.Channel, error) {
		atomic.AddInt32(&calls, 1)
		panic("сломался разбор ответа")
	})
	waitFor(t, "первый запрос", func() bool { return atomic.LoadInt32(&calls) == 1 })

	done := make(chan struct{})
	go func() { s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close супервизора не остановил обновление профилей")
	}
	stop()

	// Паника одного шага не выходит за его пределы: цикл продолжает работу.
	for i := 0; i < 2; i++ {
		s.refreshProfilesOnce(func(ids []string) ([]domain.Channel, error) {
			panic("снова")
		}, make(chan struct{}))
	}

	// После Close новые фоновые задачи не запускаются.
	stop = s.KeepProfilesFresh(time.Hour, func(ids []string) ([]domain.Channel, error) {
		t.Error("обновление после Close")
		return nil, nil
	})
	stop()
}

// Ошибка подключения, пришедшая уже после Close супервизора (транспорт
// закрывается при выходе), не вычёркивает канал из сохранённого списка.
func TestErrorAfterCloseDoesNotDropChannel(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	store.saved = []domain.Channel{ch("A")}
	started, release := tr.gate("A")
	tr.setErr("A", errPermanent)

	w := newTestWorkspace(tr, store)
	s := newTestSupervisor(w, ev)
	s.Restore(store)
	<-started

	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	waitFor(t, "супервизор закрывается", s.stopped)
	release()
	<-closed

	if store.saveCount() != 0 || len(ev.closedIDs()) != 0 {
		t.Fatalf("после Close канал вычеркнут: сохранения %v, события %v", store.saves, ev.closedIDs())
	}
}

// Stop не ждёт задачу, повисшую в сети; Wait ждёт её не дольше таймаута, а
// когда транспорт её отпускает (при выходе — Hub.Close), дожидается. Ошибка
// после Stop ничего не вычёркивает и не сохраняет.
func TestStopDoesNotWaitAndWaitIsBounded(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	store.saved = []domain.Channel{ch("A")}
	started, release := tr.gate("A")
	defer release()
	tr.setErr("A", errPermanent)

	w := newTestWorkspace(tr, store)
	s := newTestSupervisor(w, ev)
	s.Restore(store)
	<-started

	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop ждёт фоновую задачу")
	}
	if s.Wait(20 * time.Millisecond) {
		t.Fatal("Wait дождался задачи, которая ещё висит в сети")
	}

	release() // транспорт закрыт — подключение прервано
	if !s.Wait(2 * time.Second) {
		t.Fatal("Wait не дождался завершения после закрытия транспорта")
	}
	if store.saveCount() != 0 || len(ev.closedIDs()) != 0 || ev.changedCount() != 0 {
		t.Fatalf("после Stop: сохранения %v, закрытия %v, изменения %d", store.saves, ev.closedIDs(), ev.changedCount())
	}
	s.Close() // повторно безопасно
}

// Успешное подключение, закончившееся после Stop, окну не сообщается.
func TestSuccessAfterStopIsSilent(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	store.saved = []domain.Channel{ch("A")}
	started, release := tr.gate("A")

	w := newTestWorkspace(tr, store)
	s := newTestSupervisor(w, ev)
	s.Restore(store)
	<-started
	s.Stop()
	release()
	if !s.Wait(2 * time.Second) {
		t.Fatal("Wait не дождался")
	}
	if ev.changedCount() != 0 {
		t.Fatal("ChannelsChanged после Stop")
	}
}

// Twitch не принимает токен: канал не вычёркивается, а ждёт как при
// временном сбое; окно узнаёт, что нужна повторная авторизация.
func TestRestoreAuthErrorKeepsChannelAndNotifies(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	store.saved = []domain.Channel{ch("A"), ch("B")}
	tr.setErr("A", wrapError(authError{}, "подписка"))

	w := newTestWorkspace(tr, store)
	s := newTestSupervisor(w, ev)
	defer s.Close()
	s.Restore(store)

	waitFor(t, "повторы A", func() bool { return tr.connectCount("A") >= 2 })
	if ev.authCount() == 0 {
		t.Fatal("AuthRequired не вызван")
	}
	if got := ev.closedIDs(); len(got) != 0 {
		t.Fatalf("канал закрыт из-за авторизации: %v", got)
	}
	if store.saveCount() != 0 {
		t.Fatalf("список переписан: %v", store.saves)
	}
	if got := channelIDs(w.Held()); !reflect.DeepEqual(got, []string{"A"}) {
		t.Fatalf("удерживаются %v", got)
	}

	tr.setErr("A", nil) // пользователь снова вошёл
	waitFor(t, "A открыт", func() bool { return len(w.List()) == 2 })
	if got := channelIDs(w.List()); !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Fatalf("открыты %v", got)
	}
}

func TestAuthRequiredForwardsUntilStop(t *testing.T) {
	ev := &fakeEvents{}
	s := NewChatSupervisor(newTestWorkspace(newFakeTransport(), &fakeStore{}), ev)
	s.AuthRequired()
	s.Stop()
	s.AuthRequired()
	if ev.authCount() != 1 {
		t.Fatalf("AuthRequired передан %d раз", ev.authCount())
	}
}

// Ответ на запрос профилей, пришедший после Stop супервизора, ничего не
// меняет и не сохраняет.
func TestProfilesAfterStopNotSaved(t *testing.T) {
	tr, store, ev := newFakeTransport(), &fakeStore{}, &fakeEvents{}
	w := newTestWorkspace(tr, store)
	s := newTestSupervisor(w, ev)
	w.Add(ch("1"))
	saves := store.saveCount()

	inLookup := make(chan struct{})
	releaseLookup := make(chan struct{})
	s.KeepProfilesFresh(time.Hour, func(ids []string) ([]domain.Channel, error) {
		close(inLookup)
		<-releaseLookup
		return []domain.Channel{{ID: "1", AvatarURL: "new.png"}}, nil
	})
	<-inLookup
	s.Stop()
	close(releaseLookup)
	if !s.Wait(2 * time.Second) {
		t.Fatal("Wait не дождался")
	}
	if store.saveCount() != saves || ev.changedCount() != 0 {
		t.Fatal("после Stop профиль сохранён")
	}
	if c, _, _ := w.Get("1"); c.AvatarURL != "" {
		t.Fatalf("после Stop профиль изменён: %+v", c)
	}
}
