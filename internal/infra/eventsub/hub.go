package eventsub

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"sync"
	"time"

	"twixp/internal/app"
	"twixp/internal/domain"
	"twixp/internal/infra/nettls"
)

const (
	defaultHost = "eventsub.wss.twitch.tv"
	defaultPort = "443"
	defaultPath = "/ws"
)

const messageBufferSize = 50

// handshakeTimeout ограничивает TCP-dial + TLS + WS-хендшейк + ожидание
// session_welcome одним разумным сроком: без этого зависший на этом
// этапе dial никогда не даст ensureConnected ни успеха, ни ошибки.
const handshakeTimeout = 15 * time.Second

// defaultKeepaliveTimeout используется, только если Twitch почему-то
// не прислал keepalive_timeout_seconds в session_welcome — на практике
// не должно случаться, это подстраховка.
const defaultKeepaliveTimeout = 10 * time.Second

// keepaliveGrace — запас поверх заявленного Twitch'ом
// keepalive_timeout_seconds на дрожание сети и локальных часов, прежде
// чем считать соединение мёртвым и разрывать его самим (см. readLoop).
const keepaliveGrace = 5 * time.Second

// stableConnection — сколько должно прожить соединение, чтобы его обрыв
// считался случайным и backoff начинался заново. Соединение, которое
// рвётся быстрее (например, Twitch закрывает его кодом 4003), не должно
// приводить к переподключению без паузы.
const stableConnection = 30 * time.Second

// migrationDrainTimeout — сколько после welcome на новом соединении
// дочитывается старое при штатной миграции (session_reconnect). Обычно
// Twitch закрывает его сам раньше; это потолок на случай, если нет.
const migrationDrainTimeout = 3 * time.Second

// Повтор подключения к reconnect_url, пока старое соединение живо.
// Twitch держит старое соединение 30 с, дальше закрывает его кодом
// 4004, и хаб уходит в обычное переподключение.
const (
	migrationRetryDelay = 2 * time.Second
	migrationAttempts   = 5
)

// dedupWindow — сколько последних metadata.message_id помнит readLoop
// для отбрасывания повторных доставок.
const dedupWindow = 200

// errHubClosed — хаб остановлен вызовом Close.
var errHubClosed = errors.New("EventSub-хаб закрыт")

// SubscriptionManager — то, что Hub требует от Helix для управления
// подписками. Узкий контракт вместо прямой зависимости от
// конкретного *helix.Client — helix реализует его структурно, ничего
// не зная про этот пакет.
//
// Ошибки Create*Subscription хаб классифицирует (см. classifySubError):
// ошибка с AuthRequired() == true — «нужна повторная авторизация» (канал
// остаётся, см. OnAuthRequired); если ошибка реализует HTTPStatus() int,
// 409 считается успехом
// (подписка уже есть), 429 и 5xx — временным сбоем, прочие 4xx —
// постоянным; иначе временной считается ошибка с Temporary() == true
// (в том числе сетевые net.Error) или с Timeout() == true.
type SubscriptionManager interface {
	CreateChatSubscription(sessionID string, broadcaster domain.Channel, viewer domain.User) (subscriptionID string, err error)
	// CreateChatNotificationSubscription — отдельная подписка на
	// системные уведомления чата (подписки, рейды, объявления и т.п.,
	// см. eventsub/message.go decodeChatNotification). Тот же scope,
	// что и у CreateChatSubscription — реализация (helix.Client)
	// отвечает за то, чтобы это было именно так.
	CreateChatNotificationSubscription(sessionID string, broadcaster domain.Channel, viewer domain.User) (subscriptionID string, err error)
	// CreateChatMessageDeleteSubscription — отдельная подписка на
	// удаление сообщений (модератор/бот стёр конкретное сообщение, см.
	// eventsub/message.go decodeMessageDelete). Тот же scope, что и у
	// CreateChatSubscription.
	CreateChatMessageDeleteSubscription(sessionID string, broadcaster domain.Channel, viewer domain.User) (subscriptionID string, err error)
	// CreateChatSettingsSubscription — отдельная подписка на изменения
	// режимов чата (только смайлики, только подписчики, медленный
	// режим и т.п., см. eventsub/message.go decodeChatSettingsUpdate).
	// Тот же scope, что и у остальных.
	CreateChatSettingsSubscription(sessionID string, broadcaster domain.Channel, viewer domain.User) (subscriptionID string, err error)
	// GetChatModes — текущие режимы чата: начальное состояние, от
	// которого дальше отсчитываются изменения по подписке выше.
	GetChatModes(broadcaster domain.Channel) (domain.ChatModes, error)
	DeleteSubscription(subscriptionID string) error
}

// Hub держит одно WebSocket-соединение к Twitch EventSub и раздаёт
// входящие сообщения чата по подписанным каналам. Одно соединение
// обслуживает произвольное число одновременно открытых чатов.
//
// Соединение ленивое: поднимается первым subscribe и закрывается, когда
// уходит последний канал. Без каналов хаб не переподключается.
// Close останавливает хаб насовсем.
type Hub struct {
	subs   SubscriptionManager
	viewer domain.User

	// OnRevoked вызывается, когда Twitch отзывает подписку
	// channel.chat.message не по нашей инициативе (например, протух
	// токен). Может быть nil. Hub сознательно не печатает и не логирует
	// это сам — решение, как показать это пользователю, остаётся за
	// composition root.
	OnRevoked func(channel domain.Channel, status string)

	// OnResubscribeFailed вызывается, когда после аварийного
	// реконнекта не удалось пересоздать подписку на канал по постоянной
	// причине (Helix отказал); временные сбои хаб повторяет сам. Канал
	// в этом случае убирается из хаба точно так же, как при отзыве — что
	// делать дальше, решает composition root. Может быть nil.
	OnResubscribeFailed func(channel domain.Channel, err error)

	// OnAuthRequired вызывается, когда Twitch не принял токен при
	// переподписке каналов после обрыва (refresh-токен отозван или
	// протух). Каналы при этом остаются в хабе, и переподписка
	// повторяется с обычным backoff — без повторного входа она не
	// пройдёт, поэтому composition root просит пользователя войти
	// заново. Вызывается не чаще одного раза за серию: снова — только
	// после успешной подписки. Может быть nil.
	OnAuthRequired func()

	// OnConnected вызывается, когда соединение установлено и подписки
	// на нём созданы: после первого подключения (см. subscribe) и после
	// переподписки всех каналов при аварийном реконнекте (см.
	// reconnectLoop). Может быть nil. Composition root вешает на это
	// обновление статус-бара ("Подключено").
	OnConnected func()

	// OnDisconnected вызывается сразу при обнаружении аварийного
	// разрыва, если есть каналы и хаб будет переподключаться — то есть
	// "переподключаемся прямо сейчас". Не вызывается на штатной
	// миграции по session_reconnect, при закрытии соединения без
	// каналов и после Close. Может быть nil.
	OnDisconnected func()

	// dial открывает транспортное соединение (TLS) к host:port. Шов для
	// тестов; по умолчанию dialTLS.
	dial func(host, port string) (net.Conn, error)
	// retryDelay — пауза перед попыткой переподключения номер attempt
	// (с нуля). По умолчанию reconnectDelay.
	retryDelay func(attempt int) time.Duration
	// stableAfter, drainTimeout, migrationRetry — см. одноимённые
	// константы; поля, чтобы тесты могли их укоротить.
	stableAfter    time.Duration
	drainTimeout   time.Duration
	migrationRetry time.Duration

	// done закрывается в Close; будит все ожидания хаба.
	done chan struct{}
	// wake будит паузу reconnectLoop, когда соединение поднял кто-то
	// другой (subscribe нового канала).
	wake chan struct{}
	// wg считает фоновые горутины хаба (для тестов: дождаться полной
	// остановки после Close). Add — только под mu и только пока хаб не
	// закрыт.
	wg sync.WaitGroup

	mu     sync.Mutex
	closed bool
	// session — соединение, которое сейчас читает readLoop; nil, если
	// соединения нет.
	session *wsSession
	// next — новое соединение при штатной миграции: welcome уже получен,
	// подписки Twitch перенёс на него, readLoop дочитывает старое
	// session и затем переключается. Пока next != nil, актуальный
	// sessionID — у next.
	next *wsSession
	// prevSessionID — сессия, с которой текущую штатно перенесли
	// (session_reconnect); "" — переноса не было или соединение с тех пор
	// рвалось. Подписка, созданная запросом на prevSessionID, Twitch'ем
	// перенесена и принадлежит текущей сессии (см. liveSessionLocked).
	prevSessionID string
	// drainUntil — до какого момента дочитывается старое соединение.
	drainUntil time.Time
	// migration — идущая попытка подключиться к reconnect_url.
	migration *migration
	// connecting — идущая попытка подключения (ensureConnected), чтобы
	// конкурентные вызовы ждали её, а не набирали второе соединение.
	connecting *connectAttempt
	// inflight — соединения в процессе хендшейка; Close закрывает и их.
	inflight map[net.Conn]struct{}
	// reconnecting — работает reconnectLoop.
	reconnecting bool
	// failures — неудачи подряд для backoff. Сбрасывается только когда
	// соединение прожило stableAfter.
	failures int
	// authNotified — OnAuthRequired уже вызван в этой серии ошибок
	// авторизации (см. notifyAuthRequired).
	authNotified bool

	channels map[string]*channelState
}

// wsSession — одно установленное WebSocket-соединение с полученным
// session_welcome.
type wsSession struct {
	conn      net.Conn
	br        *bufio.Reader
	id        string
	keepalive time.Duration
	since     time.Time
}

// connectAttempt — результат идущего подключения; err записывается до
// закрытия done.
type connectAttempt struct {
	done chan struct{}
	err  error
}

// migration — попытка штатной миграции; stop закрывается, когда старое
// соединение умерло и миграция больше не нужна.
type migration struct {
	stop chan struct{}
}

type channelState struct {
	channel domain.Channel
	// sessionID — сессия, на которой созданы подписки канала. Не равен
	// текущему — подписок у канала сейчас нет, их пересоздаст
	// resubscribeAll. Защищён h.mu, как и ID подписок ниже.
	sessionID      string
	subscriptionID string
	// notificationSubscriptionID — подписка на channel.chat.notification
	// для этого канала (см. subscribe). Пусто, если её не удалось
	// создать — необязательная часть, канал при этом всё равно рабочий,
	// просто без системных уведомлений (см. комментарий в subscribe).
	notificationSubscriptionID string
	// deleteSubscriptionID — подписка на channel.chat.message_delete
	// (см. subscribe). Та же логика необязательности, что и у
	// notificationSubscriptionID: пусто — просто без пометки удалённых
	// сообщений для этого канала.
	deleteSubscriptionID string
	// modesSubscriptionID — подписка на channel.chat_settings.update.
	// Та же необязательность: пусто — просто без плашек режимов чата.
	modesSubscriptionID string
	messages            chan domain.ChatMessage
	// deletions — отдельный поток "это сообщение удалено" (см.
	// app.ChatReader.Deletions). Закрывается вместе с messages в
	// removeChannelLocked.
	deletions chan domain.MessageDeletion
	// modes — поток "режимы чата изменились" (см. app.ChatReader.
	// ChatModes). Закрывается вместе с messages в removeChannelLocked.
	modes chan domain.ChatModes
	// modesSeen — уже ли пришло хоть одно значение режимов (из
	// подписки или начального запроса). Начальный запрос идёт
	// параллельно подписке, и его ответ мог бы затереть более свежее
	// событие, обогнавшее его; флаг это исключает. Защищён h.mu.
	modesSeen bool
}

// subscriptionIDs — все непустые ID подписок канала. Вызывать под h.mu.
func (s *channelState) subscriptionIDs() []string {
	var ids []string
	for _, id := range []string{s.subscriptionID, s.notificationSubscriptionID, s.deleteSubscriptionID, s.modesSubscriptionID} {
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// NewHub создаёт Hub. viewer — авторизованный пользователь, от чьего
// имени создаются подписки (тот же аккаунт, что отправляет сообщения
// через Helix).
func NewHub(subs SubscriptionManager, viewer domain.User) *Hub {
	return &Hub{
		subs:           subs,
		viewer:         viewer,
		dial:           dialTLS,
		retryDelay:     reconnectDelay,
		stableAfter:    stableConnection,
		drainTimeout:   migrationDrainTimeout,
		migrationRetry: migrationRetryDelay,
		done:           make(chan struct{}),
		wake:           make(chan struct{}, 1),
		inflight:       make(map[net.Conn]struct{}),
		channels:       make(map[string]*channelState),
	}
}

// NewReader создаёт несвязанный ChatReader поверх этого хаба. Канал
// привязывается позже вызовом Connect — соответствует фабрике,
// которую ожидает app.ChatWorkspace.
func (h *Hub) NewReader() app.ChatReader {
	return &hubReader{hub: h}
}

// Close останавливает хаб: закрывает соединение (Twitch при этом сам
// удаляет все websocket-подписки, поэтому HTTP-запросов нет), будит и
// завершает readLoop и переподключение, закрывает потоки всех
// читателей. После Close subscribe возвращает ошибку, а закрытие
// читателей не делает запросов к Helix. Идемпотентен, безопасен из любой
// горутины и не ждёт фоновые горутины (их коллбэки могут ждать
// вызывающего, например UI-поток).
func (h *Hub) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	close(h.done)

	conns := h.detachLocked()
	for c := range h.inflight {
		conns = append(conns, c)
	}
	for _, s := range h.channels {
		closeStreams(s)
	}
	h.channels = make(map[string]*channelState)
	h.mu.Unlock()

	for _, c := range conns {
		c.Close()
	}
	return nil
}

// detachLocked отвязывает от хаба текущее соединение (и новое, если
// идёт миграция) и останавливает миграцию. Возвращает соединения,
// которые вызывающий закроет уже вне h.mu. readLoop, увидев, что его
// соединение больше не h.session, завершится молча.
func (h *Hub) detachLocked() []net.Conn {
	var conns []net.Conn
	if h.session != nil {
		conns = append(conns, h.session.conn)
		h.session = nil
	}
	h.prevSessionID = ""
	if h.next != nil {
		conns = append(conns, h.next.conn)
		h.next = nil
	}
	if h.migration != nil {
		close(h.migration.stop)
		h.migration = nil
	}
	return conns
}

// currentSessionIDLocked — sessionID, на котором сейчас надо создавать
// подписки; "" — соединения нет.
func (h *Hub) currentSessionIDLocked() string {
	switch {
	case h.next != nil:
		return h.next.id
	case h.session != nil:
		return h.session.id
	}
	return ""
}

// liveSessionLocked — актуальный ID сессии, если подписки, созданные на
// sessionID, живы: sessionID — текущая сессия или та, с которой её
// штатно перенесли (запрос мог уйти на старый ID, пока шла миграция, —
// Twitch переносит и такие подписки). "" — подписки умерли вместе с
// соединением. Вызывать под h.mu.
func (h *Hub) liveSessionLocked(sessionID string) string {
	cur := h.currentSessionIDLocked()
	if cur == "" || sessionID == "" {
		return ""
	}
	if sessionID == cur || sessionID == h.prevSessionID {
		return cur
	}
	return ""
}

// currentSessionID — то же под локом.
func (h *Hub) currentSessionID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.currentSessionIDLocked()
}

// ensureConnected возвращает sessionID живого соединения, при
// необходимости поднимая его. Конкурентные вызовы ждут одну попытку;
// её неудача не кэшируется — следующий вызов наберёт заново. fresh —
// соединение поднял именно этот вызов.
func (h *Hub) ensureConnected() (sessionID string, fresh bool, err error) {
	h.mu.Lock()
	for {
		if h.closed {
			h.mu.Unlock()
			return "", false, errHubClosed
		}
		if id := h.currentSessionIDLocked(); id != "" {
			h.mu.Unlock()
			return id, false, nil
		}
		a := h.connecting
		if a == nil {
			break
		}
		h.mu.Unlock()
		select {
		case <-a.done:
		case <-h.done:
		}
		h.mu.Lock()
		if a.err != nil && !h.closed {
			h.mu.Unlock()
			return "", false, a.err
		}
	}

	a := &connectAttempt{done: make(chan struct{})}
	h.connecting = a
	h.mu.Unlock()

	sess, err := h.dialSession(defaultHost, defaultPort, defaultPath)

	h.mu.Lock()
	h.connecting = nil
	if err == nil && h.closed {
		sess.conn.Close()
		err = errHubClosed
	}
	if err == nil {
		h.session = sess
		h.wg.Add(1)
		go h.readLoop(sess)
		select {
		case h.wake <- struct{}{}:
		default:
		}
	}
	a.err = err
	close(a.done)
	h.mu.Unlock()

	if err != nil {
		return "", false, err
	}
	return sess.id, true, nil
}

// dialTLS — настоящий транспорт: TLS поверх TCP с корневыми
// сертификатами nettls. Таймаут dialer'а покрывает и TLS-хендшейк.
func dialTLS(host, port string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: handshakeTimeout}
	return tls.DialWithDialer(dialer, "tcp", net.JoinHostPort(host, port), nettls.DialTLSConfig(host))
}

// dialSession открывает соединение, проходит WebSocket-хендшейк и
// дожидается первого сообщения, которое обязано быть session_welcome.
// Общий код для начального подключения и для миграции на
// reconnect_url.
//
// Весь путь после dial (WS upgrade + ожидание welcome) укладывается в
// один дедлайн handshakeTimeout. Перед возвратом дедлайн снимается:
// дальше лимит на каждое чтение выставляет readLoop, исходя из
// keepalive_timeout_seconds этой сессии. Пока идёт хендшейк,
// соединение числится в h.inflight, чтобы Close мог его прервать.
func (h *Hub) dialSession(host, port, path string) (*wsSession, error) {
	conn, err := h.dial(host, port)
	if err != nil {
		return nil, fmt.Errorf("dial: %v", err)
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		conn.Close()
		return nil, errHubClosed
	}
	h.inflight[conn] = struct{}{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.inflight, conn)
		h.mu.Unlock()
	}()

	sess, err := handshakeSession(conn, host, port, path)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return sess, nil
}

func handshakeSession(conn net.Conn, host, port, path string) (*wsSession, error) {
	if err := conn.SetDeadline(time.Now().Add(handshakeTimeout)); err != nil {
		return nil, fmt.Errorf("set handshake deadline: %v", err)
	}

	hostHeader := host
	if port != defaultPort {
		hostHeader = net.JoinHostPort(host, port)
	}

	br := bufio.NewReader(conn)
	if err := performHandshake(conn, br, hostHeader, path); err != nil {
		return nil, fmt.Errorf("handshake: %v", err)
	}

	msg, err := readMessage(br, conn)
	if err != nil {
		return nil, fmt.Errorf("read welcome: %v", err)
	}

	var welcome eventSubEnvelope
	if err := json.Unmarshal(msg, &welcome); err != nil {
		return nil, fmt.Errorf("decode welcome: %v", err)
	}
	if welcome.Metadata.MessageType != "session_welcome" {
		return nil, fmt.Errorf("unexpected first message type: %s", welcome.Metadata.MessageType)
	}
	if welcome.Payload.Session.ID == "" {
		return nil, errors.New("session_welcome без id сессии")
	}

	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, fmt.Errorf("clear handshake deadline: %v", err)
	}

	keepalive := time.Duration(welcome.Payload.Session.KeepaliveTimeoutSeconds) * time.Second
	if keepalive <= 0 {
		keepalive = defaultKeepaliveTimeout
	}

	return &wsSession{
		conn:      conn,
		br:        br,
		id:        welcome.Payload.Session.ID,
		keepalive: keepalive,
		since:     time.Now(),
	}, nil
}

// readLoop работает в отдельной горутине на весь срок жизни
// соединения (включая штатные миграции): разбирает входящие сообщения
// по message_type и раздаёт notification'ы подписанным каналам. При
// аварийном обрыве в этой же горутине идёт переподключение.
func (h *Hub) readLoop(cur *wsSession) {
	defer h.wg.Done()

	seen := newRecentIDs(dedupWindow)

	for {
		// Если за keepalive-интервал этой сессии (плюс запас) не
		// пришло вообще ничего, даже штатный session_keepalive —
		// соединение мертво. Без этого дедлайна тихо оборвавшееся
		// (без RST/FIN) TCP-соединение висело бы в чтении навсегда.
		// Во время миграции старое соединение дочитывается только до
		// drainUntil. Дедлайн ставится под h.mu, чтобы не разойтись с
		// migrate, который ставит drainUntil из другой горутины.
		h.mu.Lock()
		if h.session != cur {
			// Соединение отвязали намеренно: Close или ушёл последний
			// канал.
			h.mu.Unlock()
			cur.conn.Close()
			return
		}
		deadline := time.Now().Add(cur.keepalive + keepaliveGrace)
		if h.next != nil {
			deadline = h.drainUntil
		}
		err := cur.conn.SetReadDeadline(deadline)
		h.mu.Unlock()

		var msg []byte
		if err == nil {
			msg, err = readMessage(cur.br, cur.conn)
		}
		if err != nil {
			if next := h.finishMigration(cur); next != nil {
				cur = next
				continue
			}
			h.connectionLost(cur, err)
			return
		}

		var env eventSubEnvelope
		if err := json.Unmarshal(msg, &env); err != nil {
			continue // повреждённое сообщение — пропускаем, не роняем всё соединение
		}

		switch env.Metadata.MessageType {
		case "session_keepalive":
			// соединение живо, действий не требуется
		case "notification":
			if seen.add(env.Metadata.MessageID) {
				h.dispatch(env)
			}
		case "session_reconnect":
			h.startMigration(cur, env.Payload.Session.ReconnectURL)
		case "revocation":
			if seen.add(env.Metadata.MessageID) {
				h.handleRevocation(env)
			}
		}
	}
}

// recentIDs — последние n ID доставок: кольцевой буфер + множество.
// Используется только горутиной readLoop, лок не нужен.
type recentIDs struct {
	ring []string
	pos  int
	set  map[string]struct{}
}

func newRecentIDs(n int) *recentIDs {
	return &recentIDs{ring: make([]string, n), set: make(map[string]struct{}, n)}
}

// add запоминает id и сообщает, новый ли он. Пустой id всегда новый.
func (r *recentIDs) add(id string) bool {
	if id == "" {
		return true
	}
	if _, dup := r.set[id]; dup {
		return false
	}
	if old := r.ring[r.pos]; old != "" {
		delete(r.set, old)
	}
	r.ring[r.pos] = id
	r.pos = (r.pos + 1) % len(r.ring)
	r.set[id] = struct{}{}
	return true
}

// parseReconnectURL проверяет reconnect_url из session_reconnect и
// разбирает его на host, port (по умолчанию 443) и путь.
func parseReconnectURL(raw string) (host, port, path string, err error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", "", fmt.Errorf("reconnect_url %q: %v", raw, err)
	}
	if u.Scheme != "wss" {
		return "", "", "", fmt.Errorf("reconnect_url %q: схема не wss", raw)
	}
	host = u.Hostname()
	if host == "" {
		return "", "", "", fmt.Errorf("reconnect_url %q: пустой host", raw)
	}
	port = u.Port()
	if port == "" {
		port = defaultPort
	}
	return host, port, u.RequestURI(), nil
}

// startMigration запускает штатную миграцию по session_reconnect: новое
// соединение набирается в отдельной горутине, а readLoop тем временем
// продолжает читать старое — Twitch шлёт туда события, пока новое не
// получит welcome. Подписки не трогаются: Twitch сам переносит их.
func (h *Hub) startMigration(cur *wsSession, reconnectURL string) {
	host, port, path, err := parseReconnectURL(reconnectURL)
	if err != nil {
		// Мигрировать некуда. Старое соединение Twitch закроет сам
		// (4004), дальше — обычное переподключение.
		log.Printf("EventSub: миграция невозможна: %v", err)
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.session != cur || h.migration != nil || h.next != nil {
		return
	}
	m := &migration{stop: make(chan struct{})}
	h.migration = m
	h.wg.Add(1)
	go h.migrate(cur, m, host, port, path)
}

// migrate подключается к reconnect_url, повторяя попытки, пока старое
// соединение живо. После welcome на новом соединении подписки каналов
// переходят на новую сессию, а старому соединению ставится короткий
// дедлайн дочитывания (см. readLoop, finishMigration).
func (h *Hub) migrate(old *wsSession, m *migration, host, port, path string) {
	defer h.wg.Done()

	for attempt := 1; ; attempt++ {
		next, err := h.dialSession(host, port, path)

		h.mu.Lock()
		if h.migration != m {
			h.mu.Unlock()
			if next != nil {
				next.conn.Close()
			}
			return
		}
		if err == nil {
			h.migration = nil
			h.next = next
			h.prevSessionID = old.id
			h.drainUntil = time.Now().Add(h.drainTimeout)
			for _, s := range h.channels {
				if s.sessionID == old.id {
					s.sessionID = next.id
				}
			}
			_ = old.conn.SetReadDeadline(h.drainUntil)
			h.mu.Unlock()
			log.Printf("EventSub: сессия перенесена на новое соединение")
			return
		}
		if attempt >= migrationAttempts {
			h.migration = nil
			h.mu.Unlock()
			log.Printf("EventSub: миграция не удалась (%d попыток): %v; ждём закрытия старого соединения", attempt, err)
			return
		}
		h.mu.Unlock()

		log.Printf("EventSub: миграция, попытка %d: %v", attempt, err)
		if !h.sleep(h.migrationRetry, m.stop) {
			return
		}
	}
}

// finishMigration вызывается readLoop, когда чтение старого соединения
// закончилось. Если новое соединение уже готово, делает его текущим,
// закрывает старое и отдаёт новое для чтения; иначе nil.
func (h *Hub) finishMigration(cur *wsSession) *wsSession {
	h.mu.Lock()
	if h.session != cur || h.next == nil {
		h.mu.Unlock()
		return nil
	}
	next := h.next
	h.session = next
	h.next = nil
	h.mu.Unlock()

	cur.conn.Close()
	return next
}

// connectionLost — аварийный обрыв соединения cur (ошибка чтения,
// протокола, close-фрейм, keepalive). Закрывает сокет, сбрасывает
// сессию и, если есть каналы, переподключается в этой же горутине.
func (h *Hub) connectionLost(cur *wsSession, reason error) {
	h.mu.Lock()
	if h.session != cur {
		// Отвязали намеренно (Close, ушёл последний канал) — это не
		// авария.
		h.mu.Unlock()
		cur.conn.Close()
		return
	}
	h.session = nil
	h.prevSessionID = ""
	if h.migration != nil {
		close(h.migration.stop)
		h.migration = nil
	}
	lived := time.Since(cur.since)
	if lived >= h.stableAfter {
		h.failures = 0
	}
	hasChannels := len(h.channels) > 0
	startLoop := hasChannels && !h.reconnecting
	if startLoop {
		h.reconnecting = true
	}
	h.mu.Unlock()

	cur.conn.Close()
	log.Printf("EventSub: соединение оборвалось (прожило %v): %v", lived.Round(time.Second), reason)

	if !hasChannels {
		// Без каналов соединение не нужно: следующее поднимет subscribe.
		return
	}
	if h.OnDisconnected != nil {
		h.OnDisconnected()
	}
	if startLoop {
		h.reconnectLoop(lived < h.stableAfter)
	}
}

// sleep ждёт d; false — если раньше закрылся хаб или stop.
func (h *Hub) sleep(d time.Duration, stop <-chan struct{}) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-h.done:
		return false
	case <-stop:
		return false
	}
}

// dispatch маршрутизирует уведомление по известным типам подписки
// (channel.chat.message/notification — как раньше, единым путём через
// dispatchMessage с разными декодерами; channel.chat.message_delete и
// channel.chat_settings.update — отдельно, каждый в свой канал
// состояния, см. dispatchDeletion и dispatchModes) —
// неизвестный/пустой тип подписки идёт на прежний путь
// (channel.chat.message), а не отбрасывается: так было и до появления
// notification/message_delete, лишняя строгость тут не нужна.
func (h *Hub) dispatch(env eventSubEnvelope) {
	switch env.Payload.Subscription.Type {
	case "channel.chat.message_delete":
		h.dispatchDeletion(env)
	case "channel.chat_settings.update":
		h.dispatchModes(env)
	case "channel.chat.notification":
		h.dispatchMessage(env, decodeChatNotification)
	default:
		h.dispatchMessage(env, decodeChatMessage)
	}
}

func (h *Hub) dispatchMessage(env eventSubEnvelope, decode func(eventSubEnvelope) (domain.ChatMessage, string, error)) {
	chatMsg, broadcasterID, err := decode(env)
	if err != nil {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	state, ok := h.channels[broadcasterID]
	if !ok {
		return
	}

	select {
	case state.messages <- chatMsg:
	default:
		// Буфер полон — освобождаем место, теряя самое старое
		// сообщение, а не блокируя read-loop. Зависший потребитель
		// не должен рвать keepalive для всех остальных каналов.
		select {
		case <-state.messages:
		default:
		}
		select {
		case state.messages <- chatMsg:
		default:
		}
	}
}

// dispatchDeletion — тот же приём, что и dispatchMessage (отдельный
// небуферизуемый-блокирующий select с вытеснением самого старого при
// переполнении), только для канала deletions, а не messages.
func (h *Hub) dispatchDeletion(env eventSubEnvelope) {
	deletion, broadcasterID, err := decodeMessageDelete(env)
	if err != nil {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	state, ok := h.channels[broadcasterID]
	if !ok {
		return
	}

	select {
	case state.deletions <- deletion:
	default:
		select {
		case <-state.deletions:
		default:
		}
		select {
		case state.deletions <- deletion:
		default:
		}
	}
}

// dispatchModes — изменение режимов чата пришло по подписке.
func (h *Hub) dispatchModes(env eventSubEnvelope) {
	modes, broadcasterID, err := decodeChatSettingsUpdate(env)
	if err != nil {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	state, ok := h.channels[broadcasterID]
	if !ok {
		return
	}

	state.modesSeen = true
	sendModesLocked(state, modes)
}

// sendModesLocked кладёт режимы в канал состояния, вытесняя самое
// старое значение при переполнении (тот же приём, что dispatchMessage:
// зависший потребитель не должен блокировать read-loop). Для режимов
// важно только последнее значение, так что вытеснение старого ничего
// не теряет. Вызывающий код держит h.mu.
func sendModesLocked(state *channelState, modes domain.ChatModes) {
	select {
	case state.modes <- modes:
	default:
		select {
		case <-state.modes:
		default:
		}
		select {
		case state.modes <- modes:
		default:
		}
	}
}

// loadInitialModes запрашивает текущие режимы чата (подписка сообщает
// только об ИЗМЕНЕНИЯХ) и отдаёт их потребителю, если за это время не
// пришло более свежее событие по подписке и канал не закрыли. Сбой
// запроса не критичен: плашки просто появятся с первым изменением.
// Сеть — вне h.mu, как и везде в хабе; после Close и для уже
// закрытого канала запроса нет.
func (h *Hub) loadInitialModes(state *channelState) {
	h.mu.Lock()
	gone := h.closed || h.channels[state.channel.ID] != state
	h.mu.Unlock()
	if gone {
		return
	}

	modes, err := h.subs.GetChatModes(state.channel)
	if err != nil {
		log.Printf("режимы чата канала %s: %v", state.channel.Name, err)
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.channels[state.channel.ID] != state || state.modesSeen {
		return
	}
	state.modesSeen = true
	sendModesLocked(state, modes)
}

// Пауза между попытками переподключения: 5 с, затем вдвое дольше после
// каждой неудачи, но не больше минуты. Фиксированные пять секунд вечно
// означали бы, что при долгом отказе сервера (или, скажем, отозванном
// токене) клиент без конца долбится в сеть, будит процессор и забивает
// журнал; с ростом паузы нагрузка и шум падают, а восстановление после
// короткого обрыва по-прежнему быстрое.
const (
	reconnectBaseDelay = 5 * time.Second
	reconnectMaxDelay  = 60 * time.Second
)

// reconnectDelay — пауза перед следующей попыткой после attempt
// неудачных подряд (0 — после первой неудачи).
func reconnectDelay(attempt int) time.Duration {
	d := reconnectBaseDelay
	for i := 0; i < attempt && d < reconnectMaxDelay; i++ {
		d *= 2
	}
	if d > reconnectMaxDelay {
		d = reconnectMaxDelay
	}
	return d
}

// reconnectLoop переподключается после аварийного обрыва и пересоздаёт
// подписки каналов (их обрыв, в отличие от штатной миграции, не
// переживает). Работает, пока есть каналы без подписок на текущей
// сессии; временные сбои Helix повторяет с тем же backoff. Пауза
// прерывается Close или тем, что соединение поднял subscribe нового
// канала. waitFirst — начать с паузы (соединение прожило слишком мало).
func (h *Hub) reconnectLoop(waitFirst bool) {
	// lastSession — сессия, с которой работала прошлая итерация: если к
	// паузе уже есть другая, её поднял subscribe и ждать незачем.
	lastSession := ""
	for {
		if waitFirst {
			h.mu.Lock()
			attempt := h.failures
			h.failures++
			h.mu.Unlock()

			delay := h.retryDelay(attempt)
			log.Printf("EventSub: переподключение через %v (попытка %d)", delay, attempt+1)
			if !h.pauseReconnect(delay, lastSession) {
				h.stopReconnecting()
				return
			}
		}
		waitFirst = true

		h.mu.Lock()
		if h.closed || len(h.channels) == 0 {
			h.reconnecting = false
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()

		sessionID, _, err := h.ensureConnected()
		if err != nil {
			if err == errHubClosed {
				h.stopReconnecting()
				return
			}
			log.Printf("EventSub: переподключение не удалось: %v", err)
			continue
		}

		lastSession = sessionID
		h.resubscribeAll(sessionID)

		h.mu.Lock()
		if h.closed {
			h.reconnecting = false
			h.mu.Unlock()
			return
		}
		if len(h.channels) == 0 {
			// Все каналы ушли, пока переподписывались: соединение не
			// нужно.
			h.reconnecting = false
			conns := h.detachLocked()
			h.mu.Unlock()
			for _, c := range conns {
				c.Close()
			}
			return
		}
		if h.allSubscribedLocked() {
			h.reconnecting = false
			h.mu.Unlock()
			if h.OnConnected != nil {
				h.OnConnected()
			}
			return
		}
		h.mu.Unlock()
	}
}

// pauseReconnect ждёт d или пробуждения через h.wake (соединение поднял
// subscribe). Сигнал, оставшийся от прошлых подключений, сначала
// сбрасывается — иначе пауза пропускалась бы без повода; соединение,
// поднятое до начала паузы (сессия не lastSession), видно по
// h.session. false — хаб закрыт.
func (h *Hub) pauseReconnect(d time.Duration, lastSession string) bool {
	select {
	case <-h.wake:
	default:
	}
	if id := h.currentSessionID(); id != "" && id != lastSession {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-h.wake:
		return true
	case <-h.done:
		return false
	}
}

func (h *Hub) stopReconnecting() {
	h.mu.Lock()
	h.reconnecting = false
	h.mu.Unlock()
}

// allSubscribedLocked — у всех каналов есть подписки на текущей сессии.
func (h *Hub) allSubscribedLocked() bool {
	id := h.currentSessionIDLocked()
	if id == "" {
		return false
	}
	for _, s := range h.channels {
		if s.sessionID != id {
			return false
		}
	}
	return true
}
