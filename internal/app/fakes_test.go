package app

import (
	"errors"
	"sync"
	"testing"
	"time"

	"twixp/internal/domain"
)

// tempError — ошибка транспорта, помеченная как временная.
type tempError struct{ msg string }

func (e tempError) Error() string   { return e.msg }
func (e tempError) Temporary() bool { return true }

var errPermanent = errors.New("канал не найден")

// authError — ошибка транспорта «Twitch не принимает токен».
type authError struct{}

func (authError) Error() string      { return "токен отозван" }
func (authError) Temporary() bool    { return false }
func (authError) AuthRequired() bool { return true }

// fakeTransport — заглушка ChatReader на все каналы сразу: что вернёт
// Connect, можно ли его задержать, сколько читателей закрыто.
type fakeTransport struct {
	mu sync.Mutex
	// connectErr — ошибка Connect по ID канала (nil — успех).
	connectErr map[string]error
	// connectGate — если задан для канала, Connect ждёт его закрытия.
	connectGate map[string]chan struct{}
	// connectStarted — сигнал «Connect начат» по ID канала.
	connectStarted map[string]chan struct{}
	// closeGate — если задан, Close каждого читателя ждёт его закрытия.
	closeGate chan struct{}

	connects map[string]int
	readers  []*fakeReader
}

func newFakeTransport() *fakeTransport {
	return &fakeTransport{
		connectErr:     make(map[string]error),
		connectGate:    make(map[string]chan struct{}),
		connectStarted: make(map[string]chan struct{}),
		connects:       make(map[string]int),
	}
}

func (t *fakeTransport) setErr(id string, err error) {
	t.mu.Lock()
	t.connectErr[id] = err
	t.mu.Unlock()
}

// gate задерживает Connect канала id; возвращает «начат» и «отпустить».
func (t *fakeTransport) gate(id string) (started <-chan struct{}, release func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	g := make(chan struct{})
	s := make(chan struct{})
	t.connectGate[id] = g
	t.connectStarted[id] = s
	var once sync.Once
	return s, func() { once.Do(func() { close(g) }) }
}

func (t *fakeTransport) connectCount(id string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connects[id]
}

func (t *fakeTransport) newReader() ChatReader {
	r := &fakeReader{t: t, closed: make(chan struct{})}
	t.mu.Lock()
	t.readers = append(t.readers, r)
	t.mu.Unlock()
	return r
}

// readersFor — читатели, которые подключались (или пытались) к каналу id.
func (t *fakeTransport) readersFor(id string) []*fakeReader {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []*fakeReader
	for _, r := range t.readers {
		if r.channelID() == id {
			out = append(out, r)
		}
	}
	return out
}

type fakeReader struct {
	t *fakeTransport

	mu        sync.Mutex
	channel   string
	closeOnce sync.Once
	closed    chan struct{}
}

func (r *fakeReader) channelID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.channel
}

func (r *fakeReader) isClosed() bool {
	select {
	case <-r.closed:
		return true
	default:
		return false
	}
}

func (r *fakeReader) Connect(ch domain.Channel) error {
	r.mu.Lock()
	r.channel = ch.ID
	r.mu.Unlock()

	r.t.mu.Lock()
	r.t.connects[ch.ID]++
	gate := r.t.connectGate[ch.ID]
	started := r.t.connectStarted[ch.ID]
	delete(r.t.connectGate, ch.ID)
	delete(r.t.connectStarted, ch.ID)
	err := r.t.connectErr[ch.ID]
	r.t.mu.Unlock()

	if started != nil {
		close(started)
	}
	if gate != nil {
		<-gate
	}
	return err
}

func (r *fakeReader) Messages() <-chan domain.ChatMessage      { return nil }
func (r *fakeReader) Deletions() <-chan domain.MessageDeletion { return nil }
func (r *fakeReader) ChatModes() <-chan domain.ChatModes       { return nil }

func (r *fakeReader) Close() error {
	r.t.mu.Lock()
	gate := r.t.closeGate
	r.t.mu.Unlock()
	if gate != nil {
		<-gate
	}
	r.closeOnce.Do(func() { close(r.closed) })
	return nil
}

// fakeSender — ChatSender, который ничего не делает.
type fakeSender struct{}

func (fakeSender) Send(domain.Channel, string, string) error { return nil }

// fakeStore — ChannelStore в памяти с историей записей.
type fakeStore struct {
	mu    sync.Mutex
	saved []domain.Channel
	saves [][]domain.Channel
}

func (s *fakeStore) Load() ([]domain.Channel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.Channel(nil), s.saved...), nil
}

func (s *fakeStore) Save(channels []domain.Channel) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saved = append([]domain.Channel(nil), channels...)
	s.saves = append(s.saves, s.saved)
	return nil
}

func (s *fakeStore) savedIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return channelIDs(s.saved)
}

func (s *fakeStore) saveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.saves)
}

// fakeEvents — SessionEvents с журналом событий.
type fakeEvents struct {
	mu      sync.Mutex
	closed  []string
	changed int
	auth    int
}

func (e *fakeEvents) ChannelClosed(ch domain.Channel, reason string) {
	e.mu.Lock()
	e.closed = append(e.closed, ch.ID)
	e.mu.Unlock()
}

func (e *fakeEvents) ChannelsChanged() {
	e.mu.Lock()
	e.changed++
	e.mu.Unlock()
}

func (e *fakeEvents) ConnectionChanged(bool) {}

func (e *fakeEvents) AuthRequired() {
	e.mu.Lock()
	e.auth++
	e.mu.Unlock()
}

func (e *fakeEvents) authCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.auth
}

func (e *fakeEvents) closedIDs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.closed...)
}

func (e *fakeEvents) changedCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.changed
}

func channelIDs(channels []domain.Channel) []string {
	ids := make([]string, 0, len(channels))
	for _, ch := range channels {
		ids = append(ids, ch.ID)
	}
	return ids
}

func ch(id string) domain.Channel {
	return domain.Channel{ID: id, Name: "ch" + id}
}

// waitFor ждёт выполнения cond (фоновые задачи супервизора асинхронны).
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("не дождались: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// newTestWorkspace — workspace поверх заглушек, сохраняющий в store.
func newTestWorkspace(tr *fakeTransport, store *fakeStore) *ChatWorkspace {
	return NewChatWorkspace(tr.newReader, fakeSender{}, func(channels []domain.Channel) {
		store.Save(channels)
	})
}
