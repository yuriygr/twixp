package eventsub

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"twixp/internal/domain"
)

// Тесты Hub гоняют настоящий WebSocket-код поверх net.Pipe: fakeTwitch
// подменяет h.dial и играет роль сервера EventSub, fakeHelix — роль
// SubscriptionManager.

// trackedConn — клиентская сторона соединения, запоминает Close.
type trackedConn struct {
	net.Conn
	mu     sync.Mutex
	closed bool
}

func (c *trackedConn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return c.Conn.Close()
}

func (c *trackedConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// fakeConn — одно подключение к fakeTwitch.
type fakeConn struct {
	n          int
	host, port string
	sessionID  string
	server     net.Conn
	client     *trackedConn
	// request — upgrade-запрос клиента (после хендшейка).
	request chan *http.Request
	writeMu sync.Mutex
}

// send шлёт клиенту текстовое сообщение. net.Pipe синхронный, так что
// возврат без ошибки значит, что клиент прочитал кадр.
func (c *fakeConn) send(msg string) error {
	return c.sendFrame(serverFrame(opText, true, []byte(msg)))
}

func (c *fakeConn) sendFrame(frame []byte) error {
	return c.sendFrameWithin(frame, 2*time.Second)
}

// sendFrameWithin — то же с заданным сроком: клиент обязан прочитать
// кадр за d.
func (c *fakeConn) sendFrameWithin(frame []byte, d time.Duration) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.server.SetWriteDeadline(time.Now().Add(d))
	_, err := c.server.Write(frame)
	return err
}

func (c *fakeConn) sendClose(code int, reason string) error {
	payload := append([]byte{byte(code >> 8), byte(code)}, reason...)
	return c.sendFrame(serverFrame(opClose, true, payload))
}

type fakeTwitch struct {
	t  *testing.T
	mu sync.Mutex
	// conns — все подключения по порядку.
	conns []*fakeConn
	// dialErr — если вернёт ошибку, подключение n не устанавливается.
	dialErr func(n int) error
	// beforeWelcome — вызывается перед отправкой welcome (может ждать).
	beforeWelcome func(c *fakeConn)
	// afterWelcome — сценарий сервера после welcome (в своей горутине).
	afterWelcome func(c *fakeConn)
}

func (f *fakeTwitch) dial(host, port string) (net.Conn, error) {
	f.mu.Lock()
	n := len(f.conns) + 1
	if f.dialErr != nil {
		if err := f.dialErr(n); err != nil {
			f.conns = append(f.conns, &fakeConn{n: n, host: host, port: port})
			f.mu.Unlock()
			return nil, err
		}
	}
	c, s := net.Pipe()
	fc := &fakeConn{
		n:         n,
		host:      host,
		port:      port,
		sessionID: fmt.Sprintf("s%d", n),
		server:    s,
		client:    &trackedConn{Conn: c},
		request:   make(chan *http.Request, 1),
	}
	f.conns = append(f.conns, fc)
	before, after := f.beforeWelcome, f.afterWelcome
	f.mu.Unlock()

	go fc.serve(before, after)
	return fc.client, nil
}

func (c *fakeConn) serve(before, after func(*fakeConn)) {
	br := bufio.NewReader(c.server)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	c.request <- req
	accept := computeAcceptKey(req.Header.Get("Sec-WebSocket-Key"))
	fmt.Fprintf(c.server, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
	if before != nil {
		before(c)
	}
	welcome := `{"metadata":{"message_type":"session_welcome"},"payload":{"session":{"id":"` + c.sessionID + `","keepalive_timeout_seconds":10}}}`
	if c.send(welcome) != nil {
		return
	}
	// Ответы клиента (pong, close) вычитываем, чтобы он не блокировался
	// на записи в синхронный pipe.
	go func() {
		buf := make([]byte, 512)
		for {
			if _, err := br.Read(buf); err != nil {
				return
			}
		}
	}()
	if after != nil {
		after(c)
	}
}

func (f *fakeTwitch) conn(n int) *fakeConn {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n < 1 || n > len(f.conns) {
		return nil
	}
	return f.conns[n-1]
}

func (f *fakeTwitch) dials() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns)
}

// shutdown закрывает серверные стороны всех подключений.
func (f *fakeTwitch) shutdown() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		if c.server != nil {
			c.server.Close()
		}
	}
}

type createdSub struct {
	id, kind, session, channel string
}

// fakeHelix — SubscriptionManager в памяти.
type fakeHelix struct {
	mu      sync.Mutex
	n       int
	created []createdSub
	deleted []string
	calls   int
	// createErr — ошибка для конкретного создания (nil — успех).
	createErr func(kind, session, channel string) error
	// gate — вызывается перед созданием (может блокировать).
	gate func(kind, session, channel string)
}

func (f *fakeHelix) create(kind, session string, ch domain.Channel) (string, error) {
	f.mu.Lock()
	f.calls++
	gate, createErr := f.gate, f.createErr
	f.mu.Unlock()

	if gate != nil {
		gate(kind, session, ch.ID)
	}
	if createErr != nil {
		if err := createErr(kind, session, ch.ID); err != nil {
			return "", err
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	id := fmt.Sprintf("%s/%s/%s#%d", session, ch.ID, kind, f.n)
	f.created = append(f.created, createdSub{id: id, kind: kind, session: session, channel: ch.ID})
	return id, nil
}

func (f *fakeHelix) CreateChatSubscription(s string, b domain.Channel, v domain.User) (string, error) {
	return f.create("chat", s, b)
}

func (f *fakeHelix) CreateChatNotificationSubscription(s string, b domain.Channel, v domain.User) (string, error) {
	return f.create("notification", s, b)
}

func (f *fakeHelix) CreateChatMessageDeleteSubscription(s string, b domain.Channel, v domain.User) (string, error) {
	return f.create("delete", s, b)
}

func (f *fakeHelix) CreateChatSettingsSubscription(s string, b domain.Channel, v domain.User) (string, error) {
	return f.create("modes", s, b)
}

func (f *fakeHelix) GetChatModes(domain.Channel) (domain.ChatModes, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return domain.ChatModes{}, fmt.Errorf("недоступно в тесте")
}

func (f *fakeHelix) DeleteSubscription(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.deleted = append(f.deleted, id)
	return nil
}

// count — сколько подписок вида kind создано для канала на сессии.
func (f *fakeHelix) count(kind, session, channel string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.created {
		if c.kind == kind && c.session == session && c.channel == channel {
			n++
		}
	}
	return n
}

func (f *fakeHelix) subID(kind, session, channel string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.created {
		if c.kind == kind && c.session == session && c.channel == channel {
			return c.id
		}
	}
	return ""
}

func (f *fakeHelix) wasDeleted(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.deleted {
		if d == id {
			return true
		}
	}
	return false
}

func (f *fakeHelix) deletedList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

func (f *fakeHelix) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// statusErr — ошибка Helix с HTTP-статусом.
type statusErr int

func (e statusErr) Error() string   { return fmt.Sprintf("helix: статус %d", int(e)) }
func (e statusErr) HTTPStatus() int { return int(e) }

// tempErr — временная ошибка без статуса (сеть).
type tempErr struct{}

func (tempErr) Error() string   { return "сеть недоступна" }
func (tempErr) Temporary() bool { return true }

// callbacks собирает вызовы коллбэков хаба.
type callbacks struct {
	mu           sync.Mutex
	connected    int
	disconnected int
	revoked      []string
	failed       []string
	onConnected  func()
}

func (c *callbacks) attach(h *Hub) {
	h.OnConnected = func() {
		c.mu.Lock()
		c.connected++
		hook := c.onConnected
		c.mu.Unlock()
		if hook != nil {
			hook()
		}
	}
	h.OnDisconnected = func() {
		c.mu.Lock()
		c.disconnected++
		c.mu.Unlock()
	}
	h.OnRevoked = func(ch domain.Channel, status string) {
		c.mu.Lock()
		c.revoked = append(c.revoked, ch.ID+":"+status)
		c.mu.Unlock()
	}
	h.OnResubscribeFailed = func(ch domain.Channel, err error) {
		c.mu.Lock()
		c.failed = append(c.failed, ch.ID)
		c.mu.Unlock()
	}
}

// cbState — снимок счётчиков callbacks.
type cbState struct {
	connected    int
	disconnected int
	revoked      []string
	failed       []string
}

func (c *callbacks) snapshot() cbState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return cbState{
		connected:    c.connected,
		disconnected: c.disconnected,
		revoked:      append([]string(nil), c.revoked...),
		failed:       append([]string(nil), c.failed...),
	}
}

// newPipeHub — хаб на fakeTwitch с короткими паузами. По окончании
// теста хаб закрывается и проверяется, что все его горутины вышли.
func newPipeHub(t *testing.T, tw *fakeTwitch, hx *fakeHelix) (*Hub, *callbacks) {
	t.Helper()
	h := NewHub(hx, domain.User{ID: "viewer"})
	h.dial = tw.dial
	h.retryDelay = func(int) time.Duration { return 5 * time.Millisecond }
	h.stableAfter = time.Hour
	h.drainTimeout = 300 * time.Millisecond
	h.migrationRetry = 5 * time.Millisecond
	cb := &callbacks{}
	cb.attach(h)
	t.Cleanup(func() {
		h.Close()
		waitHubStopped(t, h)
		tw.shutdown()
	})
	return h, cb
}

func waitHubStopped(t *testing.T, h *Hub) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("горутины хаба не завершились после Close")
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("не дождались: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func connect(t *testing.T, h *Hub, id string) *hubReader {
	t.Helper()
	r := h.NewReader().(*hubReader)
	if err := r.Connect(domain.Channel{ID: id, Name: "ch" + id}); err != nil {
		t.Fatalf("Connect(%s): %v", id, err)
	}
	return r
}

func notificationJSON(messageID, broadcaster, text string) string {
	return `{"metadata":{"message_id":"` + messageID + `","message_type":"notification"},"payload":{"subscription":{"type":"channel.chat.message"},"event":{"broadcaster_user_id":"` + broadcaster + `","message_id":"m-` + messageID + `","message":{"text":"` + text + `"}}}}`
}

func revocationJSON(subType, subID, broadcaster string) string {
	return `{"metadata":{"message_id":"rev-` + subID + `","message_type":"revocation"},"payload":{"subscription":{"id":"` + subID + `","type":"` + subType + `","status":"version_removed","condition":{"broadcaster_user_id":"` + broadcaster + `"}}}}`
}

func recvText(t *testing.T, ch <-chan domain.ChatMessage) string {
	t.Helper()
	select {
	case m, ok := <-ch:
		if !ok {
			t.Fatal("поток сообщений закрыт")
		}
		return m.Text
	case <-time.After(2 * time.Second):
		t.Fatal("сообщение не пришло")
	}
	return ""
}

func isClosedStream(ch <-chan domain.ChatMessage) bool {
	select {
	case _, ok := <-ch:
		return !ok
	default:
		return false
	}
}

func channelSession(h *Hub, id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s, ok := h.channels[id]; ok {
		return s.sessionID
	}
	return ""
}

func TestHubLastChannelClosesConnection(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	h, cb := newPipeHub(t, tw, hx)

	r := connect(t, h, "A")
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	eventually(t, "закрытие соединения без каналов", tw.conn(1).client.isClosed)
	if d := hx.deletedList(); len(d) != 0 {
		t.Fatalf("при закрытии соединения DELETE не нужны, а были: %v", d)
	}
	time.Sleep(50 * time.Millisecond)
	if n := tw.dials(); n != 1 {
		t.Fatalf("без каналов хаб переподключился: %d подключений", n)
	}
	if s := cb.snapshot(); s.disconnected != 0 {
		t.Fatalf("OnDisconnected при намеренном закрытии: %d", s.disconnected)
	}

	// Следующий канал снова поднимает соединение.
	connect(t, h, "B")
	if n := tw.dials(); n != 2 {
		t.Fatalf("подключений %d, ожидали 2", n)
	}
}

func TestHubNoReconnectWhenServerClosesIdleConnection(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	h, cb := newPipeHub(t, tw, hx)

	if _, _, err := h.ensureConnected(); err != nil {
		t.Fatal(err)
	}
	// Twitch закрывает соединение без подписок кодом 4003.
	if err := tw.conn(1).sendClose(4003, "connection unused"); err != nil {
		t.Fatal(err)
	}

	eventually(t, "закрытие сокета", tw.conn(1).client.isClosed)
	time.Sleep(50 * time.Millisecond)
	if n := tw.dials(); n != 1 {
		t.Fatalf("без каналов хаб переподключился: %d подключений", n)
	}
	if s := cb.snapshot(); s.disconnected != 0 || s.connected != 0 {
		t.Fatalf("коллбэки без каналов: %+v", s)
	}
	if id := h.currentSessionID(); id != "" {
		t.Fatalf("sessionID не сброшен: %q", id)
	}
}

func TestHubClosesConnOnProtocolError(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	h, cb := newPipeHub(t, tw, hx)

	r := connect(t, h, "A")
	// Бинарный кадр — неизвестный нам opcode, ошибка протокола.
	if err := tw.conn(1).sendFrame(serverFrame(0x2, true, []byte("bin"))); err != nil {
		t.Fatal(err)
	}

	eventually(t, "переподписка на s2", func() bool { return channelSession(h, "A") == "s2" })
	if !tw.conn(1).client.isClosed() {
		t.Fatal("старое соединение после ошибки протокола не закрыто")
	}
	if hx.count("chat", "s2", "A") != 1 {
		t.Fatal("канал не переподписан ровно один раз")
	}
	eventually(t, "OnConnected после переподписки", func() bool { return cb.snapshot().connected == 2 })
	if s := cb.snapshot(); s.disconnected != 1 {
		t.Fatalf("OnDisconnected: %d", s.disconnected)
	}
	if isClosedStream(r.Messages()) {
		t.Fatal("поток канала закрыт после переподключения")
	}
}

func TestHubCloseStopsEverything(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	h, _ := newPipeHub(t, tw, hx)

	ra := connect(t, h, "A")
	rb := connect(t, h, "B")
	eventually(t, "начальные режимы", func() bool { return hx.callCount() >= 10 })
	calls := hx.callCount()

	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal("повторный Close:", err)
	}
	waitHubStopped(t, h)

	if !tw.conn(1).client.isClosed() {
		t.Fatal("соединение не закрыто")
	}
	if !isClosedStream(ra.Messages()) || !isClosedStream(rb.Messages()) {
		t.Fatal("потоки читателей не закрыты")
	}
	if err := ra.Close(); err != nil {
		t.Fatal(err)
	}
	rb.Close()
	if _, err := h.subscribe(domain.Channel{ID: "C"}); err == nil {
		t.Fatal("subscribe после Close удался")
	}
	if n := hx.callCount(); n != calls {
		t.Fatalf("после Close были запросы к Helix: %d → %d", calls, n)
	}
	if n := tw.dials(); n != 1 {
		t.Fatalf("после Close были подключения: %d", n)
	}
}

func TestHubCloseInterruptsReconnectPause(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	h, cb := newPipeHub(t, tw, hx)
	h.retryDelay = func(int) time.Duration { return time.Hour }

	connect(t, h, "A")
	tw.conn(1).server.Close()
	eventually(t, "обрыв", func() bool { return cb.snapshot().disconnected == 1 })

	h.Close()
	waitHubStopped(t, h)
}

func TestHubCloseInterruptsHandshake(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	tw := &fakeTwitch{t: t, beforeWelcome: func(*fakeConn) { <-block }}
	hx := &fakeHelix{}
	h, _ := newPipeHub(t, tw, hx)

	errc := make(chan error, 1)
	go func() {
		_, err := h.subscribe(domain.Channel{ID: "A"})
		errc <- err
	}()
	eventually(t, "начало хендшейка", func() bool { return tw.dials() == 1 })

	h.Close()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("subscribe удался после Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close не прервал хендшейк")
	}
}

func TestHubNoDoubleSubscribeDuringPause(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	h, cb := newPipeHub(t, tw, hx)
	h.retryDelay = func(int) time.Duration { return time.Hour }

	var connectedOK []bool
	cb.onConnected = func() {
		cb.mu.Lock()
		connectedOK = append(connectedOK, hx.count("chat", h.currentSessionID(), "A") == 1)
		cb.mu.Unlock()
	}

	connect(t, h, "A")
	tw.conn(1).server.Close()
	eventually(t, "обрыв", func() bool { return cb.snapshot().disconnected == 1 })

	// Пауза переподключения длинная; /add поднимает соединение сам и
	// будит переподписку A.
	connect(t, h, "B")
	eventually(t, "переподписка A на s2", func() bool { return channelSession(h, "A") == "s2" })
	eventually(t, "OnConnected после переподписки", func() bool { return cb.snapshot().connected >= 2 })

	if n := hx.count("chat", "s2", "B"); n != 1 {
		t.Fatalf("B подписан на s2 %d раз", n)
	}
	if n := hx.count("chat", "s2", "A"); n != 1 {
		t.Fatalf("A подписан на s2 %d раз", n)
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	// Первый OnConnected — после подписки A на s1; все следующие — только
	// когда A уже переподписан на s2 (пока идёт переподписка, subscribe
	// B его не вызывает).
	for i, ok := range connectedOK[1:] {
		if !ok {
			t.Fatalf("OnConnected №%d до переподписки A: %v", i+2, connectedOK)
		}
	}
}

func TestHubUnsubscribeDuringResubscribe(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	h, cb := newPipeHub(t, tw, hx)

	ra := connect(t, h, "A")
	connect(t, h, "B")

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	hx.mu.Lock()
	hx.gate = func(kind, session, channel string) {
		if kind == "chat" && session == "s2" && channel == "A" {
			once.Do(func() { close(entered) })
			<-release
		}
	}
	hx.mu.Unlock()

	tw.conn(1).server.Close()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("переподписка A не началась")
	}

	// Пользователь закрыл A, пока для него идёт запрос.
	if err := ra.Close(); err != nil {
		t.Fatal(err)
	}
	close(release)

	eventually(t, "переподписка B", func() bool { return cb.snapshot().connected == 2 })
	newA := hx.subID("chat", "s2", "A")
	if newA == "" {
		t.Fatal("подписка A на s2 не создавалась")
	}
	eventually(t, "удаление подписки закрытого канала", func() bool { return hx.wasDeleted(newA) })
	for _, id := range hx.deletedList() {
		if strings.HasPrefix(id, "s1/") {
			t.Fatalf("удаление подписки мёртвой сессии: %s", id)
		}
	}
	if n := hx.count("notification", "s2", "A"); n != 0 {
		t.Fatalf("закрытому каналу создавались необязательные подписки: %d", n)
	}
	if channelSession(h, "B") != "s2" {
		t.Fatal("B не переподписан")
	}
}

func TestHubRevocation(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	h, cb := newPipeHub(t, tw, hx)

	ra := connect(t, h, "A")
	connect(t, h, "B")
	c := tw.conn(1)

	notifID := hx.subID("notification", "s1", "A")
	if err := c.send(revocationJSON("channel.chat.notification", notifID, "A")); err != nil {
		t.Fatal(err)
	}
	// Следующее сообщение гарантирует, что отзыв уже обработан.
	c.send(notificationJSON("x1", "A", "после отзыва"))
	if got := recvText(t, ra.Messages()); got != "после отзыва" {
		t.Fatalf("got %q", got)
	}
	h.mu.Lock()
	cleared := h.channels["A"] != nil && h.channels["A"].notificationSubscriptionID == ""
	h.mu.Unlock()
	if !cleared {
		t.Fatal("отзыв необязательной подписки закрыл канал или не обнулил её ID")
	}
	if s := cb.snapshot(); len(s.revoked) != 0 {
		t.Fatalf("OnRevoked на отзыв необязательной подписки: %v", s.revoked)
	}

	// Отзыв основной подписки закрывает канал и удаляет остальные.
	chatID := hx.subID("chat", "s1", "A")
	if err := c.send(revocationJSON("channel.chat.message", chatID, "A")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "OnRevoked", func() bool { return len(cb.snapshot().revoked) == 1 })
	if s := cb.snapshot(); s.revoked[0] != "A:version_removed" {
		t.Fatalf("OnRevoked: %v", s.revoked)
	}
	if !isClosedStream(ra.Messages()) {
		t.Fatal("поток отозванного канала не закрыт")
	}
	for _, kind := range []string{"delete", "modes"} {
		id := hx.subID(kind, "s1", "A")
		eventually(t, "удаление "+kind, func() bool { return hx.wasDeleted(id) })
	}
	if hx.wasDeleted(chatID) || hx.wasDeleted(notifID) {
		t.Fatal("удалялась уже отозванная подписка")
	}
	if channelSession(h, "B") != "s1" {
		t.Fatal("отзыв канала A задел B")
	}
}

func TestHubDeduplicatesByMessageID(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	h, _ := newPipeHub(t, tw, hx)

	r := connect(t, h, "A")
	c := tw.conn(1)
	for _, m := range [][2]string{{"1", "один"}, {"1", "один"}, {"2", "два"}, {"1", "один"}, {"3", "три"}} {
		if err := c.send(notificationJSON(m[0], "A", m[1])); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for i := 0; i < 3; i++ {
		got = append(got, recvText(t, r.Messages()))
	}
	if strings.Join(got, ",") != "один,два,три" {
		t.Fatalf("got %v", got)
	}
	select {
	case m := <-r.Messages():
		t.Fatalf("лишнее сообщение: %q", m.Text)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestRecentIDsEvictsOldest(t *testing.T) {
	r := newRecentIDs(2)
	if !r.add("a") || !r.add("b") || r.add("a") {
		t.Fatal("повтор в окне не распознан")
	}
	r.add("c") // вытесняет a
	if !r.add("a") {
		t.Fatal("вытесненный ID всё ещё считается повтором")
	}
	if !r.add("") || !r.add("") {
		t.Fatal("пустой ID должен проходить всегда")
	}
}

func TestHubMigrationKeepsMessages(t *testing.T) {
	for _, closeOld := range []bool{true, false} {
		t.Run(fmt.Sprintf("closeOld=%v", closeOld), func(t *testing.T) {
			oldDelivered := make(chan struct{})
			tw := &fakeTwitch{t: t}
			tw.beforeWelcome = func(c *fakeConn) {
				if c.n == 2 {
					// Новое соединение отвечает только после того, как
					// старое доставило своё сообщение.
					select {
					case <-oldDelivered:
					case <-time.After(2 * time.Second):
					}
				}
			}
			hx := &fakeHelix{}
			h, cb := newPipeHub(t, tw, hx)

			r := connect(t, h, "A")
			old := tw.conn(1)
			if err := old.send(`{"metadata":{"message_type":"session_reconnect"},"payload":{"session":{"id":"s1","reconnect_url":"wss://migrate.example:8443/ws?x=1"}}}`); err != nil {
				t.Fatal(err)
			}
			// Пока новое соединение ждёт welcome, старое обязано читаться.
			if err := old.sendFrameWithin(serverFrame(opText, true, []byte(notificationJSON("o1", "A", "старое"))), 500*time.Millisecond); err != nil {
				t.Fatalf("старое соединение не читается во время миграции: %v", err)
			}
			close(oldDelivered)

			eventually(t, "welcome нового соединения", func() bool { return channelSession(h, "A") == "s2" })
			if closeOld {
				old.sendClose(4004, "")
			}
			eventually(t, "закрытие старого соединения", old.client.isClosed)

			c2 := tw.conn(2)
			if c2.host != "migrate.example" || c2.port != "8443" {
				t.Fatalf("dial %s:%s", c2.host, c2.port)
			}
			req := <-c2.request
			if req.Host != "migrate.example:8443" || req.URL.RequestURI() != "/ws?x=1" {
				t.Fatalf("запрос %s %s", req.Host, req.URL.RequestURI())
			}
			if err := c2.send(notificationJSON("n1", "A", "новое")); err != nil {
				t.Fatal(err)
			}

			if a, b := recvText(t, r.Messages()), recvText(t, r.Messages()); a != "старое" || b != "новое" {
				t.Fatalf("сообщения %q, %q", a, b)
			}
			if n := hx.count("chat", "s2", "A"); n != 0 {
				t.Fatal("при миграции подписки пересоздавались")
			}
			if s := cb.snapshot(); s.disconnected != 0 {
				t.Fatal("OnDisconnected при штатной миграции")
			}
		})
	}
}

func TestHubMigrationRetriesDial(t *testing.T) {
	tw := &fakeTwitch{t: t}
	tw.dialErr = func(n int) error {
		if n >= 2 && n <= 3 {
			return fmt.Errorf("нет сети")
		}
		return nil
	}
	hx := &fakeHelix{}
	h, cb := newPipeHub(t, tw, hx)
	connect(t, h, "A")

	old := tw.conn(1)
	old.send(`{"metadata":{"message_type":"session_reconnect"},"payload":{"session":{"reconnect_url":"wss://migrate.example/ws"}}}`)
	// Миграция: попытки 2 и 3 неудачны, 4 — успех.
	eventually(t, "миграция после повторов", func() bool { return channelSession(h, "A") == "s4" })
	if tw.conn(4).port != "443" {
		t.Fatalf("порт по умолчанию: %q", tw.conn(4).port)
	}
	old.sendClose(4004, "")
	eventually(t, "закрытие старого", old.client.isClosed)
	if s := cb.snapshot(); s.disconnected != 0 {
		t.Fatal("OnDisconnected при удавшейся миграции")
	}
}

func TestParseReconnectURL(t *testing.T) {
	cases := []struct {
		in               string
		host, port, path string
		ok               bool
	}{
		{"wss://h.example/ws?id=1", "h.example", "443", "/ws?id=1", true},
		{"wss://h.example:8443/ws", "h.example", "8443", "/ws", true},
		{"ws://h.example/ws", "", "", "", false},
		{"https://h.example/ws", "", "", "", false},
		{"wss:///ws", "", "", "", false},
		{"", "", "", "", false},
	}
	for _, c := range cases {
		host, port, path, err := parseReconnectURL(c.in)
		if (err == nil) != c.ok || host != c.host || port != c.port || path != c.path {
			t.Errorf("%q: %q %q %q %v", c.in, host, port, path, err)
		}
	}
}

func TestHubResubscribeTemporaryErrorRetries(t *testing.T) {
	for _, terr := range []error{tempErr{}, statusErr(503), statusErr(429)} {
		t.Run(terr.Error(), func(t *testing.T) {
			tw := &fakeTwitch{t: t}
			hx := &fakeHelix{}
			failures := 2
			hx.createErr = func(kind, session, channel string) error {
				if kind == "chat" && session == "s2" && failures > 0 {
					failures--
					return terr
				}
				return nil
			}
			h, cb := newPipeHub(t, tw, hx)

			r := connect(t, h, "A")
			tw.conn(1).server.Close()

			eventually(t, "переподписка после временных сбоев", func() bool { return channelSession(h, "A") == "s2" })
			eventually(t, "OnConnected", func() bool { return cb.snapshot().connected == 2 })
			if s := cb.snapshot(); len(s.failed) != 0 {
				t.Fatalf("OnResubscribeFailed на временный сбой: %v", s.failed)
			}
			if isClosedStream(r.Messages()) {
				t.Fatal("канал закрыт из-за временного сбоя")
			}
			if n := tw.dials(); n != 2 {
				t.Fatalf("повтор переподписки не должен переподключаться: %d", n)
			}
		})
	}
}

func TestHubResubscribePermanentErrorDropsChannel(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	hx.createErr = func(kind, session, channel string) error {
		if kind == "chat" && session == "s2" && channel == "A" {
			return statusErr(403)
		}
		return nil
	}
	h, cb := newPipeHub(t, tw, hx)

	ra := connect(t, h, "A")
	connect(t, h, "B")
	tw.conn(1).server.Close()

	eventually(t, "OnResubscribeFailed", func() bool { return len(cb.snapshot().failed) == 1 })
	if s := cb.snapshot(); s.failed[0] != "A" {
		t.Fatalf("failed: %v", s.failed)
	}
	if !isClosedStream(ra.Messages()) {
		t.Fatal("поток канала не закрыт")
	}
	eventually(t, "B переподписан", func() bool { return channelSession(h, "B") == "s2" })
	eventually(t, "OnConnected", func() bool { return cb.snapshot().connected == 2 })
}

func TestHubResubscribeConflictIsSuccess(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	hx.createErr = func(kind, session, channel string) error {
		if kind == "chat" && session == "s2" {
			return statusErr(409)
		}
		return nil
	}
	h, cb := newPipeHub(t, tw, hx)

	connect(t, h, "A")
	tw.conn(1).server.Close()

	eventually(t, "переподписка", func() bool { return channelSession(h, "A") == "s2" })
	if s := cb.snapshot(); len(s.failed) != 0 {
		t.Fatalf("409 закрыл канал: %v", s.failed)
	}
}

func TestSubscribeErrorKeepsTemporary(t *testing.T) {
	cases := []struct {
		err       error
		temporary bool
	}{
		{tempErr{}, true},
		{statusErr(503), true},
		{statusErr(429), true},
		{statusErr(400), false},
		{statusErr(403), false},
	}
	for _, c := range cases {
		tw := &fakeTwitch{t: t}
		hx := &fakeHelix{createErr: func(kind, session, channel string) error {
			if kind == "chat" {
				return c.err
			}
			return nil
		}}
		h, _ := newPipeHub(t, tw, hx)

		err := h.NewReader().Connect(domain.Channel{ID: "A"})
		te, ok := err.(interface{ Temporary() bool })
		if !ok {
			t.Fatalf("%v: ошибка %T без Temporary()", c.err, err)
		}
		if te.Temporary() != c.temporary {
			t.Errorf("%v: Temporary()=%v", c.err, te.Temporary())
		}
		if !strings.Contains(err.Error(), c.err.Error()) {
			t.Errorf("текст исходной ошибки потерян: %v", err)
		}
	}

	tw := &fakeTwitch{t: t, dialErr: func(int) error { return fmt.Errorf("нет сети") }}
	h, _ := newPipeHub(t, tw, &fakeHelix{})
	err := h.NewReader().Connect(domain.Channel{ID: "A"})
	if te, ok := err.(interface{ Temporary() bool }); !ok || !te.Temporary() {
		t.Fatalf("сбой подключения должен быть временным: %v", err)
	}
}

func TestHubBackoffNotResetForShortConnections(t *testing.T) {
	tw := &fakeTwitch{t: t}
	tw.afterWelcome = func(c *fakeConn) {
		if c.n >= 2 {
			// Соединение рвётся вскоре после подключения.
			time.Sleep(10 * time.Millisecond)
			c.server.Close()
		}
	}
	hx := &fakeHelix{}
	h, _ := newPipeHub(t, tw, hx)

	var mu sync.Mutex
	var attempts []int
	h.retryDelay = func(a int) time.Duration {
		mu.Lock()
		attempts = append(attempts, a)
		mu.Unlock()
		return time.Millisecond
	}

	connect(t, h, "A")
	tw.conn(1).server.Close()
	eventually(t, "несколько переподключений", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(attempts) >= 4
	})
	h.Close()
	waitHubStopped(t, h)

	mu.Lock()
	defer mu.Unlock()
	for i, a := range attempts[:4] {
		if a != i {
			t.Fatalf("backoff сбрасывается на коротких соединениях: %v", attempts)
		}
	}
}

func TestHubReconnectsImmediatelyAfterStableConnection(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	h, cb := newPipeHub(t, tw, hx)
	h.stableAfter = 0
	h.retryDelay = func(int) time.Duration { return time.Hour }

	connect(t, h, "A")
	tw.conn(1).server.Close()
	eventually(t, "переподключение без паузы", func() bool { return cb.snapshot().connected == 2 })
}

func TestHubUnsubscribeDeletesWhileOthersRemain(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	h, _ := newPipeHub(t, tw, hx)

	ra := connect(t, h, "A")
	connect(t, h, "B")
	if err := ra.Close(); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"chat", "notification", "delete", "modes"} {
		if id := hx.subID(kind, "s1", "A"); !hx.wasDeleted(id) {
			t.Fatalf("подписка %s канала A не удалена", kind)
		}
	}
	if tw.conn(1).client.isClosed() {
		t.Fatal("соединение закрыто, хотя канал B ещё открыт")
	}
}

func TestHubMigrationFailureFallsBackToReconnect(t *testing.T) {
	tw := &fakeTwitch{t: t}
	tw.dialErr = func(n int) error {
		if n >= 2 && n < 2+migrationAttempts {
			return fmt.Errorf("нет сети")
		}
		return nil
	}
	hx := &fakeHelix{}
	h, cb := newPipeHub(t, tw, hx)
	r := connect(t, h, "A")

	old := tw.conn(1)
	old.send(`{"metadata":{"message_type":"session_reconnect"},"payload":{"session":{"reconnect_url":"wss://migrate.example/ws"}}}`)
	eventually(t, "все попытки миграции", func() bool { return tw.dials() == 1+migrationAttempts })
	time.Sleep(20 * time.Millisecond)
	if n := tw.dials(); n != 1+migrationAttempts {
		t.Fatalf("лишние попытки миграции: %d", n)
	}

	// Twitch закрывает старое соединение — обычное переподключение.
	old.sendClose(4004, "")
	want := fmt.Sprintf("s%d", 2+migrationAttempts)
	eventually(t, "переподписка после неудачной миграции", func() bool { return channelSession(h, "A") == want })
	if hx.count("chat", want, "A") != 1 {
		t.Fatal("канал не переподписан")
	}
	if s := cb.snapshot(); s.disconnected != 1 {
		t.Fatalf("OnDisconnected: %d", s.disconnected)
	}
	if isClosedStream(r.Messages()) {
		t.Fatal("канал закрыт")
	}
}

func TestHubConcurrentUnsubscribeAndResubscribe(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	h, _ := newPipeHub(t, tw, hx)

	var readers []*hubReader
	for i := 0; i < 8; i++ {
		readers = append(readers, connect(t, h, fmt.Sprintf("c%d", i)))
	}
	hx.mu.Lock()
	hx.gate = func(kind, session, channel string) {
		if session == "s2" {
			time.Sleep(time.Millisecond)
		}
	}
	hx.mu.Unlock()

	tw.conn(1).server.Close()
	eventually(t, "начало переподписки", func() bool {
		return hx.count("chat", "s2", "c0")+hx.count("chat", "s2", "c1")+hx.count("chat", "s2", "c2") > 0
	})

	var wg sync.WaitGroup
	for _, r := range readers[1:] {
		wg.Add(1)
		go func(r *hubReader) {
			defer wg.Done()
			r.Close()
		}(r)
	}
	wg.Wait()

	eventually(t, "c0 переподписан", func() bool { return channelSession(h, "c0") == "s2" })
	// Всё, что создано на s2 для закрытых каналов, удалено.
	eventually(t, "удаление подписок закрытых каналов", func() bool {
		hx.mu.Lock()
		created := append([]createdSub(nil), hx.created...)
		hx.mu.Unlock()
		for _, c := range created {
			if c.session == "s2" && c.channel != "c0" && !hx.wasDeleted(c.id) {
				return false
			}
		}
		return true
	})
}

// authErr — Twitch не принимает токен (как helix при отозванном
// refresh-токене или 401 после повтора).
type authErr struct{}

func (authErr) Error() string      { return "helix: status 401" }
func (authErr) HTTPStatus() int    { return 401 }
func (authErr) AuthRequired() bool { return true }

// Ошибка авторизации при переподписке канал не убирает: он остаётся в
// хабе и повторяется с обычным backoff, OnAuthRequired — один раз за
// серию, снова — только после успешной подписки.
func TestHubResubscribeAuthErrorKeepsChannel(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	var mu sync.Mutex
	authFail := true
	authCalls := 0
	hx.createErr = func(kind, session, channel string) error {
		mu.Lock()
		defer mu.Unlock()
		if kind == "chat" && session != "s1" && authFail {
			authCalls++
			return authErr{}
		}
		return nil
	}
	h, cb := newPipeHub(t, tw, hx)
	var attempts []int
	h.retryDelay = func(attempt int) time.Duration {
		mu.Lock()
		attempts = append(attempts, attempt)
		mu.Unlock()
		return 5 * time.Millisecond
	}
	notified := 0
	h.OnAuthRequired = func() {
		mu.Lock()
		notified++
		mu.Unlock()
	}
	get := func() (calls, notes int, att []int) {
		mu.Lock()
		defer mu.Unlock()
		return authCalls, notified, append([]int(nil), attempts...)
	}

	r := connect(t, h, "A")
	tw.conn(1).server.Close()

	eventually(t, "несколько попыток переподписки", func() bool { c, _, _ := get(); return c >= 4 })
	if _, n, _ := get(); n != 1 {
		t.Fatalf("OnAuthRequired вызван %d раз за одну серию", n)
	}
	if s := cb.snapshot(); len(s.failed) != 0 {
		t.Fatalf("OnResubscribeFailed на ошибку авторизации: %v", s.failed)
	}
	if isClosedStream(r.Messages()) {
		t.Fatal("канал закрыт из-за ошибки авторизации")
	}
	h.mu.Lock()
	_, kept := h.channels["A"]
	h.mu.Unlock()
	if !kept {
		t.Fatal("канал убран из реестра")
	}
	// Повторы идут по backoff, а не подряд.
	_, _, att := get()
	for i := 1; i < len(att); i++ {
		if att[i] <= att[i-1] {
			t.Fatalf("backoff не растёт: %v", att)
		}
	}

	mu.Lock()
	authFail = false
	mu.Unlock()
	eventually(t, "переподписка после входа", func() bool { return channelSession(h, "A") != "" && channelSession(h, "A") != "s1" })
	eventually(t, "OnConnected", func() bool { return cb.snapshot().connected == 2 })

	// Новая серия — новое уведомление.
	mu.Lock()
	authFail = true
	mu.Unlock()
	tw.conn(tw.dials()).server.Close()
	eventually(t, "второе уведомление", func() bool { _, n, _ := get(); return n == 2 })
}

func TestSubscribeErrorKeepsAuthRequired(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{createErr: func(kind, session, channel string) error {
		if kind == "chat" {
			return authErr{}
		}
		return nil
	}}
	h, _ := newPipeHub(t, tw, hx)

	err := h.NewReader().Connect(domain.Channel{ID: "A"})
	a, ok := err.(interface{ AuthRequired() bool })
	if !ok || !a.AuthRequired() {
		t.Fatalf("признак авторизации потерян: %T %v", err, err)
	}
	if te, ok := err.(interface{ Temporary() bool }); !ok || te.Temporary() {
		t.Fatalf("ошибка авторизации не временная: %v", err)
	}

	hx.mu.Lock()
	hx.createErr = func(kind, session, channel string) error { return statusErr(403) }
	hx.mu.Unlock()
	err = h.NewReader().Connect(domain.Channel{ID: "A"})
	if a, ok := err.(interface{ AuthRequired() bool }); !ok || a.AuthRequired() {
		t.Fatalf("403 — не ошибка авторизации: %v", err)
	}
}

// Подписка, запрос на которую ушёл на старую сессию, пока шла штатная
// миграция, перенесена Twitch'ем: канал подключается и числится на новой
// сессии с теми же ID подписок.
func TestSubscribeDuringMigrationKeepsSubscription(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{}
	h, _ := newPipeHub(t, tw, hx)
	connect(t, h, "A")

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	hx.mu.Lock()
	hx.gate = func(kind, session, channel string) {
		if channel == "B" && session == "s1" {
			once.Do(func() { close(started) })
			<-release
		}
	}
	hx.mu.Unlock()

	r := h.NewReader().(*hubReader)
	done := make(chan error, 1)
	go func() { done <- r.Connect(domain.Channel{ID: "B", Name: "chB"}) }()
	<-started

	tw.conn(1).send(`{"metadata":{"message_type":"session_reconnect"},"payload":{"session":{"reconnect_url":"wss://migrate.example/ws"}}}`)
	eventually(t, "миграция A", func() bool { return channelSession(h, "A") == "s2" })
	close(release)

	if err := <-done; err != nil {
		t.Fatalf("подписка во время миграции отвергнута: %v", err)
	}
	if got := channelSession(h, "B"); got != "s2" {
		t.Fatalf("B на сессии %q", got)
	}
	h.mu.Lock()
	st := h.channels["B"]
	subID, notifID := st.subscriptionID, st.notificationSubscriptionID
	h.mu.Unlock()
	if subID == "" || subID != hx.subID("chat", "s1", "B") {
		t.Fatalf("ID подписки потерян: %q", subID)
	}
	if notifID == "" || notifID != hx.subID("notification", "s1", "B") {
		t.Fatalf("ID необязательной подписки потерян: %q", notifID)
	}
	if len(hx.deletedList()) != 0 {
		t.Fatalf("перенесённые подписки удалены: %v", hx.deletedList())
	}
	if hx.count("chat", "s2", "B") != 0 {
		t.Fatal("подписка создана повторно")
	}
}

// Закрыть читатель, который так и не подключился, — не ошибка.
func TestReaderCloseUnconnectedIsNil(t *testing.T) {
	tw := &fakeTwitch{t: t}
	hx := &fakeHelix{createErr: func(kind, session, channel string) error { return statusErr(403) }}
	h, _ := newPipeHub(t, tw, hx)

	if err := h.NewReader().Close(); err != nil {
		t.Fatalf("Close без Connect: %v", err)
	}
	r := h.NewReader()
	if r.Connect(domain.Channel{ID: "A"}) == nil {
		t.Fatal("ожидали ошибку Connect")
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close после неудачного Connect: %v", err)
	}
}
