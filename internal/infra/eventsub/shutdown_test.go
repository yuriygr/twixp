package eventsub

import (
	"sync"
	"testing"
	"time"

	"twixp/internal/app"
	"twixp/internal/domain"
)

// memStore — app.ChannelStore в памяти.
type memStore struct {
	mu    sync.Mutex
	saved []domain.Channel
	saves int
}

func (s *memStore) Load() ([]domain.Channel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.Channel(nil), s.saved...), nil
}

func (s *memStore) Save(channels []domain.Channel) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saved = append([]domain.Channel(nil), channels...)
	s.saves++
	return nil
}

// countEvents — app.SessionEvents, считающий события.
type countEvents struct {
	mu sync.Mutex
	n  int
}

func (e *countEvents) inc() {
	e.mu.Lock()
	e.n++
	e.mu.Unlock()
}

func (e *countEvents) ChannelClosed(domain.Channel, string) { e.inc() }
func (e *countEvents) ChannelsChanged()                     { e.inc() }
func (e *countEvents) ConnectionChanged(bool)               {}
func (e *countEvents) AuthRequired()                        { e.inc() }

// Порядок выхода из bootstrap (chatSession.Close): Stop супервизора не
// ждёт восстановление канала, повисшее на подключении к EventSub;
// Hub.Close это подключение прерывает, и Wait дожидается фоновых задач
// быстро. Сохранённый список при этом не трогается.
func TestSupervisorStopThenHubCloseInterruptsConnect(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	tw := &fakeTwitch{t: t, beforeWelcome: func(*fakeConn) { <-block }}
	h, _ := newPipeHub(t, tw, &fakeHelix{})

	store := &memStore{saved: []domain.Channel{{ID: "A", Name: "chA"}}}
	ev := &countEvents{}
	w := app.NewChatWorkspace(h.NewReader, nil, func(ch []domain.Channel) { store.Save(ch) })
	s := app.NewChatSupervisor(w, ev)
	s.Restore(store)
	eventually(t, "подключение повисло на хендшейке", func() bool { return tw.dials() == 1 })

	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop ждёт повисшее подключение")
	}
	if s.Wait(50 * time.Millisecond) {
		t.Fatal("подключение не должно было закончиться само")
	}

	h.Close()
	if !s.Wait(2 * time.Second) {
		t.Fatal("Hub.Close не прервал подключение")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if store.saves != 0 || ev.n != 0 {
		t.Fatalf("при выходе: сохранений %d, событий %d", store.saves, ev.n)
	}
}
