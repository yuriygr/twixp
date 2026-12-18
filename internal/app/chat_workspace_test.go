package app

import (
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"twixp/internal/domain"
)

func TestAddSavesAndRemoveSaves(t *testing.T) {
	tr, store := newFakeTransport(), &fakeStore{}
	w := newTestWorkspace(tr, store)

	for _, id := range []string{"1", "2", "3"} {
		if _, err := w.Add(ch(id)); err != nil {
			t.Fatal(err)
		}
	}
	if got := store.savedIDs(); !reflect.DeepEqual(got, []string{"1", "2", "3"}) {
		t.Fatalf("сохранено %v", got)
	}
	if err := w.Remove("2"); err != nil {
		t.Fatal(err)
	}
	if got := store.savedIDs(); !reflect.DeepEqual(got, []string{"1", "3"}) {
		t.Fatalf("после Remove сохранено %v", got)
	}
	if err := w.Remove("2"); err != ErrNotOpen {
		t.Fatalf("повторный Remove: %v, ожидали ErrNotOpen", err)
	}
	if err := w.SetActive("2"); err != ErrNotOpen {
		t.Fatalf("SetActive закрытого: %v, ожидали ErrNotOpen", err)
	}
}

func TestAddReturnsExistingSession(t *testing.T) {
	tr, store := newFakeTransport(), &fakeStore{}
	w := newTestWorkspace(tr, store)

	first, err := w.Add(ch("1"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := w.Add(ch("1"))
	if err != nil || second != first {
		t.Fatalf("повторный Add: %v, тот же сервис: %v", err, second == first)
	}
	if n := tr.connectCount("1"); n != 1 {
		t.Fatalf("подключений %d, ожидали 1", n)
	}
	if _, err := w.Add(domain.Channel{}); err == nil {
		t.Fatal("Add без ID должен вернуть ошибку")
	}
}

func TestAddFailureClosesReaderAndKeepsTemporary(t *testing.T) {
	tr, store := newFakeTransport(), &fakeStore{}
	w := newTestWorkspace(tr, store)

	tr.setErr("1", tempError{"таймаут"})
	_, err := w.Add(ch("1"))
	if err == nil || !isTemporary(err) {
		t.Fatalf("ошибка %v должна остаться временной после обёрток", err)
	}
	if !strings.Contains(err.Error(), "таймаут") {
		t.Fatalf("текст исходной ошибки потерян: %v", err)
	}
	for _, r := range tr.readersFor("1") {
		if !r.isClosed() {
			t.Fatal("читатель после неудачного Connect должен быть закрыт")
		}
	}

	tr.setErr("2", errPermanent)
	if _, err := w.Add(ch("2")); err == nil || isTemporary(err) {
		t.Fatalf("постоянная ошибка стала временной: %v", err)
	}
	if store.saveCount() != 0 || len(w.List()) != 0 {
		t.Fatal("неудачный Add не должен ничего добавлять и сохранять")
	}
}

// Гонка записей: снимок, снятый раньше, не должен записаться позже более
// нового. Обновление профилей снимает [1', 2], затем пользователь убирает
// канал 1 и его снимок [2] записывается первым — старый [1', 2] после
// этого писать нельзя, иначе удалённый канал вернётся после перезапуска.
func TestSaveOrderOlderSnapshotIsDropped(t *testing.T) {
	tr, store := newFakeTransport(), &fakeStore{}
	w := newTestWorkspace(tr, store)
	w.Add(ch("1"))
	w.Add(ch("2"))

	refreshSnapshotTaken := make(chan struct{})
	releaseRefresh := make(chan struct{})
	var hookOnce sync.Once
	w.beforeSave = func() {
		// Срабатывает только для первого сохранения после установки —
		// сохранения из RefreshProfiles.
		first := false
		hookOnce.Do(func() { first = true })
		if first {
			close(refreshSnapshotTaken)
			<-releaseRefresh
		}
	}

	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		w.RefreshProfiles(func(ids []string) ([]domain.Channel, error) {
			return []domain.Channel{{ID: "1", AvatarURL: "new.png"}}, nil
		})
	}()
	<-refreshSnapshotTaken

	if err := w.Remove("1"); err != nil {
		t.Fatal(err)
	}
	close(releaseRefresh)
	<-refreshDone

	if got := channelIDs(w.List()); !reflect.DeepEqual(got, []string{"2"}) {
		t.Fatalf("в памяти %v", got)
	}
	if got := store.savedIDs(); !reflect.DeepEqual(got, []string{"2"}) {
		t.Fatalf("на диске %v, в памяти [2]", got)
	}
}

// Сохранения из разных горутин не перекрываются и не путают порядок:
// после всех операций на диске то же, что в памяти.
func TestConcurrentChangesEndWithConsistentSave(t *testing.T) {
	tr, store := newFakeTransport(), &fakeStore{}
	w := newTestWorkspace(tr, store)
	for i := 0; i < 10; i++ {
		w.Add(ch(string(rune('a' + i))))
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		id := string(rune('a' + i))
		wg.Add(2)
		go func() { defer wg.Done(); w.Remove(id) }()
		go func() {
			defer wg.Done()
			w.RefreshProfiles(func(ids []string) ([]domain.Channel, error) {
				out := make([]domain.Channel, len(ids))
				for j, x := range ids {
					out[j] = domain.Channel{ID: x, AvatarURL: id}
				}
				return out, nil
			})
		}()
	}
	wg.Wait()

	if got := store.savedIDs(); len(got) != 0 {
		t.Fatalf("всё удалено, а на диске %v", got)
	}
}

func TestRemoveDoesNotWaitForNetworkClose(t *testing.T) {
	tr, store := newFakeTransport(), &fakeStore{}
	w := newTestWorkspace(tr, store)
	w.Add(ch("1"))

	gate := make(chan struct{})
	tr.mu.Lock()
	tr.closeGate = gate
	tr.mu.Unlock()
	defer close(gate)

	done := make(chan error, 1)
	go func() { done <- w.Remove("1") }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Remove ждёт сетевого закрытия читателя")
	}
	if len(w.List()) != 0 || len(store.savedIDs()) != 0 {
		t.Fatal("канал должен исчезнуть и из памяти, и из сохранённого списка сразу")
	}
}

func TestCloseDuringAddClosesNewSession(t *testing.T) {
	tr, store := newFakeTransport(), &fakeStore{}
	w := newTestWorkspace(tr, store)

	started, release := tr.gate("1")
	addErr := make(chan error, 1)
	go func() {
		_, err := w.Add(ch("1"))
		addErr <- err
	}()
	<-started

	closeDone := make(chan struct{})
	go func() {
		w.Close()
		close(closeDone)
	}()

	// Close дожидается идущего подключения.
	select {
	case <-closeDone:
		t.Fatal("Close вернулся, пока Add ещё подключается")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	<-closeDone

	if err := <-addErr; err != ErrWorkspaceClosed {
		t.Fatalf("Add после Close: %v, ожидали ErrWorkspaceClosed", err)
	}
	for _, r := range tr.readersFor("1") {
		if !r.isClosed() {
			t.Fatal("сессия, подключившаяся после Close, должна быть закрыта")
		}
	}
	if len(w.List()) != 0 {
		t.Fatalf("после Close открыты %v", w.List())
	}
	if _, err := w.Add(ch("2")); err != ErrWorkspaceClosed {
		t.Fatalf("Add после Close: %v", err)
	}
	if store.saveCount() != 0 {
		t.Fatal("ни Close, ни отменённый Add не должны сохранять")
	}
	if err := w.Close(); err != nil {
		t.Fatal("повторный Close:", err)
	}
}

func TestCloseClosesAllWithoutSaving(t *testing.T) {
	tr, store := newFakeTransport(), &fakeStore{}
	w := newTestWorkspace(tr, store)
	w.Add(ch("1"))
	w.Add(ch("2"))
	saves := store.saveCount()

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"1", "2"} {
		for _, r := range tr.readersFor(id) {
			if !r.isClosed() {
				t.Fatalf("канал %s не закрыт", id)
			}
		}
	}
	if store.saveCount() != saves {
		t.Fatal("Close не должен сохранять список")
	}
	if got := store.savedIDs(); !reflect.DeepEqual(got, []string{"1", "2"}) {
		t.Fatalf("сохранённый список после Close: %v", got)
	}
}

func TestChatServiceSendDoesNotWaitForConnect(t *testing.T) {
	tr := newFakeTransport()
	started, release := tr.gate("1")
	defer release()

	s := NewChatService(tr.newReader(), fakeSender{})
	go s.Connect(ch("1"))
	<-started

	done := make(chan error, 1)
	go func() { done <- s.Send("привет", "") }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Send до завершения Connect должен вернуть «не подключён»")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Send ждёт сетевого Connect")
	}

	if err := s.Connect(ch("1")); err == nil {
		t.Fatal("параллельный второй Connect должен вернуть ошибку")
	}
}

func TestRefreshProfilesUpdatesHeldAndOpen(t *testing.T) {
	tr, store := newFakeTransport(), &fakeStore{}
	w := newTestWorkspace(tr, store)
	w.Add(ch("1"))
	w.hold([]domain.Channel{ch("2")})

	changed, err := w.RefreshProfiles(func(ids []string) ([]domain.Channel, error) {
		if !reflect.DeepEqual(ids, []string{"1", "2"}) {
			t.Errorf("запрошены %v", ids)
		}
		return []domain.Channel{{ID: "1", AvatarURL: "a"}, {ID: "2", DisplayName: "Два"}, {ID: "9", Name: "чужой"}}, nil
	})
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	store.mu.Lock()
	saved := append([]domain.Channel(nil), store.saved...)
	store.mu.Unlock()
	if len(saved) != 2 || saved[0].AvatarURL != "a" || saved[1].DisplayName != "Два" {
		t.Fatalf("сохранено %+v", saved)
	}

	n := store.saveCount()
	changed, _ = w.RefreshProfiles(func(ids []string) ([]domain.Channel, error) {
		return []domain.Channel{{ID: "1", AvatarURL: "a"}}, nil
	})
	if changed || store.saveCount() != n {
		t.Fatal("без изменений ничего не сохраняется")
	}
}

// Канал убрали и сразу добавили снова: новое подключение ждёт, пока
// закончится сетевое закрытие старого, иначе старая подписка в транспорте
// ещё жива.
func TestReAddWaitsForPendingClose(t *testing.T) {
	tr, store := newFakeTransport(), &fakeStore{}
	w := newTestWorkspace(tr, store)
	if _, err := w.Add(ch("1")); err != nil {
		t.Fatal(err)
	}

	gate := make(chan struct{})
	tr.mu.Lock()
	tr.closeGate = gate
	tr.mu.Unlock()
	if err := w.Remove("1"); err != nil {
		t.Fatal(err)
	}

	added := make(chan error, 1)
	go func() {
		_, err := w.Add(ch("1"))
		added <- err
	}()

	// Другой канал при этом подключается без ожидания.
	if _, err := w.Add(ch("2")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	if n := tr.connectCount("1"); n != 1 {
		t.Fatalf("повторный Connect начат до конца закрытия (подключений %d)", n)
	}

	tr.mu.Lock()
	tr.closeGate = nil
	tr.mu.Unlock()
	close(gate)
	select {
	case err := <-added:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Add не продолжился после закрытия")
	}
	if n := tr.connectCount("1"); n != 2 {
		t.Fatalf("подключений %d, ждали 2", n)
	}
	readers := tr.readersFor("1")
	if !readers[0].isClosed() || readers[1].isClosed() {
		t.Fatal("закрыт не тот читатель")
	}
	if got := channelIDs(w.List()); !reflect.DeepEqual(got, []string{"2", "1"}) {
		t.Fatalf("открыты %v", got)
	}
}

// Закрытие, которое не заканчивается, задерживает повторное подключение
// только до предела.
func TestReAddPendingCloseIsBounded(t *testing.T) {
	tr, store := newFakeTransport(), &fakeStore{}
	w := newTestWorkspace(tr, store)
	w.closingWait = 30 * time.Millisecond
	w.Add(ch("1"))

	gate := make(chan struct{})
	defer close(gate)
	tr.mu.Lock()
	tr.closeGate = gate
	tr.mu.Unlock()
	w.Remove("1")

	done := make(chan error, 1)
	go func() {
		_, err := w.Add(ch("1"))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Add ждёт зависшее закрытие без предела")
	}
}

func TestChannelsReturnsOpenAndHeldTogether(t *testing.T) {
	tr, store := newFakeTransport(), &fakeStore{}
	w := newTestWorkspace(tr, store)
	w.Add(ch("1"))
	w.hold([]domain.Channel{ch("2"), ch("3")})
	w.Add(ch("4"))
	w.Add(ch("3")) // удерживаемый открылся на своём месте

	open, held := w.Channels()
	if got := channelIDs(open); !reflect.DeepEqual(got, []string{"1", "3", "4"}) {
		t.Fatalf("открыты %v", got)
	}
	if got := channelIDs(held); !reflect.DeepEqual(got, []string{"2"}) {
		t.Fatalf("удерживаются %v", got)
	}
}
