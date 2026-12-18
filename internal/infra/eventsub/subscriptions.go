package eventsub

import (
	"fmt"
	"log"
	"net"
	"sync"

	"twixp/internal/domain"
)

// resubscribeParallel — сколько запросов к Helix идёт одновременно при
// переподписке после обрыва.
const resubscribeParallel = 3

// Неэкспортируемые интерфейсы, которыми хаб распознаёт ошибки Helix и
// сети, не завися от конкретных типов (см. SubscriptionManager).
type (
	httpStatusError   interface{ HTTPStatus() int }
	temporaryError    interface{ Temporary() bool }
	timeoutError      interface{ Timeout() bool }
	authRequiredError interface{ AuthRequired() bool }
)

// subErrorKind — как поступить с ошибкой создания подписки.
type subErrorKind int

const (
	// subPermanent — повтор не поможет (403, 400 и т.п.).
	subPermanent subErrorKind = iota
	// subTemporary — сеть, таймаут, 429, 5xx: стоит повторить позже.
	subTemporary
	// subConflict — 409: такая подписка на этой сессии уже есть.
	subConflict
	// subAuth — Twitch не принимает токен (отозван или протух
	// refresh-токен): канал ни при чём, вычёркивать его нельзя; повтор —
	// с тем же backoff, что у временной ошибки, пока пользователь не
	// войдёт заново.
	subAuth
)

func classifySubError(err error) subErrorKind {
	if e, ok := err.(authRequiredError); ok && e.AuthRequired() {
		return subAuth
	}
	if e, ok := err.(httpStatusError); ok {
		switch code := e.HTTPStatus(); {
		case code == 409:
			return subConflict
		case code == 429 || code >= 500:
			return subTemporary
		case code >= 400:
			return subPermanent
		}
	}
	if e, ok := err.(temporaryError); ok && e.Temporary() {
		return subTemporary
	}
	if e, ok := err.(timeoutError); ok && e.Timeout() {
		return subTemporary
	}
	if _, ok := err.(net.Error); ok {
		return subTemporary
	}
	return subPermanent
}

// subscribeError — ошибка подключения канала, которую subscribe отдаёт
// наверх (через hubReader.Connect). Сохраняет признаки исходной ошибки:
// по Temporary() app решает, стоит ли повторять, по AuthRequired() — что
// дело не в канале, а в авторизации.
type subscribeError struct {
	op           string
	err          error
	temporary    bool
	authRequired bool
}

func (e *subscribeError) Error() string      { return e.op + ": " + e.err.Error() }
func (e *subscribeError) Temporary() bool    { return e.temporary }
func (e *subscribeError) AuthRequired() bool { return e.authRequired }

// createFunc — один из методов SubscriptionManager.Create*Subscription.
type createFunc func(sessionID string, broadcaster domain.Channel, viewer domain.User) (string, error)

// create создаёт подписку; 409 (такая уже есть на этой сессии) — успех
// без ID: удалить её отдельно не выйдет, но она умрёт вместе с сессией.
func (h *Hub) create(fn createFunc, sessionID string, channel domain.Channel, what string) (string, error) {
	id, err := fn(sessionID, channel, h.viewer)
	if err != nil && classifySubError(err) == subConflict {
		log.Printf("EventSub: подписка на %s канала %s уже существует: %v", what, channel.Name, err)
		return "", nil
	}
	return id, err
}

// optionalSub описывает необязательную подписку канала: провал любой из
// них канал не роняет, он просто работает без соответствующей части.
type optionalSub struct {
	what   string
	typ    string // тип EventSub-подписки
	create func(h *Hub) createFunc
	field  func(s *channelState) *string
}

var optionalSubs = []optionalSub{
	{
		what:   "уведомления",
		typ:    "channel.chat.notification",
		create: func(h *Hub) createFunc { return h.subs.CreateChatNotificationSubscription },
		field:  func(s *channelState) *string { return &s.notificationSubscriptionID },
	},
	{
		what:   "удаление сообщений",
		typ:    "channel.chat.message_delete",
		create: func(h *Hub) createFunc { return h.subs.CreateChatMessageDeleteSubscription },
		field:  func(s *channelState) *string { return &s.deleteSubscriptionID },
	},
	{
		what:   "режимы чата",
		typ:    "channel.chat_settings.update",
		create: func(h *Hub) createFunc { return h.subs.CreateChatSettingsSubscription },
		field:  func(s *channelState) *string { return &s.modesSubscriptionID },
	},
}

// subscribe добавляет канал в реестр хаба и создаёт EventSub-подписки.
// Если соединения нет, поднимает его (или ждёт идущее подключение).
func (h *Hub) subscribe(channel domain.Channel) (*channelState, error) {
	sessionID, fresh, err := h.ensureConnected()
	if err != nil {
		return nil, &subscribeError{op: "подключение к EventSub", err: err, temporary: err != errHubClosed}
	}

	h.mu.Lock()
	if existing, ok := h.channels[channel.ID]; ok {
		h.mu.Unlock()
		return existing, nil
	}
	h.mu.Unlock()

	subID, err := h.create(h.subs.CreateChatSubscription, sessionID, channel, "сообщения")
	if err != nil && h.currentSessionID() != sessionID {
		// Пока шёл запрос, соединение сменилось, и Twitch отклонил
		// подписку на устаревшую сессию. Один повтор на актуальной.
		if sessionID, _, err = h.ensureConnected(); err == nil {
			subID, err = h.create(h.subs.CreateChatSubscription, sessionID, channel, "сообщения")
		}
	}
	if err != nil {
		kind := classifySubError(err)
		return nil, &subscribeError{
			op:           "создание подписки",
			err:          err,
			temporary:    err != errHubClosed && kind == subTemporary,
			authRequired: err != errHubClosed && kind == subAuth,
		}
	}

	state := &channelState{
		channel:        channel,
		sessionID:      sessionID,
		subscriptionID: subID,
		messages:       make(chan domain.ChatMessage, messageBufferSize),
		deletions:      make(chan domain.MessageDeletion, messageBufferSize),
		modes:          make(chan domain.ChatModes, messageBufferSize),
	}

	h.mu.Lock()
	switch existing, ok := h.channels[channel.ID]; {
	case h.closed:
		h.mu.Unlock()
		return nil, &subscribeError{op: "создание подписки", err: errHubClosed}
	case ok:
		// Тот же канал успели добавить параллельно — лишняя подписка
		// не нужна.
		alive := h.liveSessionLocked(sessionID) != ""
		h.mu.Unlock()
		if alive {
			h.deleteSubscriptions([]string{subID})
		}
		return existing, nil
	case h.liveSessionLocked(sessionID) == "":
		// Соединение оборвалось сразу после создания подписки; она
		// умерла вместе с ним.
		h.mu.Unlock()
		return nil, &subscribeError{op: "создание подписки", err: fmt.Errorf("соединение с EventSub оборвалось"), temporary: true}
	}
	// Если сессию успели штатно перенести, подписка переехала вместе с
	// ней: канал числится уже на новой.
	state.sessionID = h.liveSessionLocked(sessionID)
	h.channels[channel.ID] = state
	h.authNotified = false
	h.mu.Unlock()

	// Уведомления, удаления сообщений и режимы чата — необязательные
	// подписки поверх той же сессии и того же scope.
	for _, opt := range optionalSubs {
		h.addOptional(state, sessionID, opt)
	}

	// Подписка уже создана, канал в реестре — теперь можно узнать
	// начальное состояние (порядок именно такой, чтобы не пропустить
	// изменение между запросом и подпиской).
	h.startInitialModes(state)

	if fresh {
		h.mu.Lock()
		notify := !h.closed && !h.reconnecting
		h.mu.Unlock()
		if notify && h.OnConnected != nil {
			h.OnConnected()
		}
	}

	return state, nil
}

// addOptional создаёт необязательную подписку и записывает её ID в
// канал, если тот всё ещё в реестре и подписан на ту же сессию (или на
// ту, куда её штатно перенесли); иначе только что созданная подписка
// удаляется.
func (h *Hub) addOptional(s *channelState, sessionID string, opt optionalSub) {
	id, err := h.create(opt.create(h), sessionID, s.channel, opt.what)
	if err != nil {
		log.Printf("EventSub: подписка на %s канала %s: %v", opt.what, s.channel.Name, err)
		return
	}
	if id == "" {
		return
	}

	h.mu.Lock()
	live := h.liveSessionLocked(sessionID)
	if !h.closed && h.channels[s.channel.ID] == s && live != "" && s.sessionID == live {
		*opt.field(s) = id
		h.mu.Unlock()
		return
	}
	alive := !h.closed && live != ""
	h.mu.Unlock()
	if alive {
		h.deleteSubscriptions([]string{id})
	}
}

// startInitialModes запускает loadInitialModes в фоне, если хаб жив.
func (h *Hub) startInitialModes(s *channelState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		h.loadInitialModes(s)
	}()
}

// resubscribeAll пересоздаёт подписки каналов, которые не подписаны на
// сессию sessionID. Сначала channel.chat.message всем каналам, затем
// необязательные; не больше resubscribeParallel запросов сразу. Канал с
// постоянной ошибкой убирается (OnResubscribeFailed); с временной или с
// ошибкой авторизации — остаётся без подписки, его повторит
// reconnectLoop (во втором случае ещё и OnAuthRequired).
func (h *Hub) resubscribeAll(sessionID string) {
	h.mu.Lock()
	var states []*channelState
	for _, s := range h.channels {
		if s.sessionID != sessionID {
			states = append(states, s)
		}
	}
	h.mu.Unlock()

	if len(states) == 0 {
		return
	}

	errs := make([]error, len(states))
	committed := make([]bool, len(states))
	tasks := make([]func(), 0, len(states))
	for i, s := range states {
		i, s := i, s
		tasks = append(tasks, func() {
			id, err := h.create(h.subs.CreateChatSubscription, sessionID, s.channel, "сообщения")
			if err != nil {
				errs[i] = err
				return
			}
			committed[i] = h.commitResubscribe(s, sessionID, id)
		})
	}
	runLimited(resubscribeParallel, tasks)

	tasks = tasks[:0]
	for i, s := range states {
		if !committed[i] {
			continue
		}
		for _, opt := range optionalSubs {
			s, opt := s, opt
			tasks = append(tasks, func() { h.addOptional(s, sessionID, opt) })
		}
	}
	runLimited(resubscribeParallel, tasks)

	for i, s := range states {
		if committed[i] {
			h.startInitialModes(s)
		}
	}

	for i, err := range errs {
		if err == nil {
			continue
		}
		s := states[i]
		if h.currentSessionID() != sessionID {
			// Соединение снова оборвалось — ошибка ни о чём не говорит,
			// повторит reconnectLoop.
			continue
		}
		switch classifySubError(err) {
		case subTemporary:
			log.Printf("EventSub: переподписка канала %s, временный сбой (повторим): %v", s.channel.Name, err)
			continue
		case subAuth:
			log.Printf("EventSub: переподписка канала %s, нужна повторная авторизация (повторим): %v", s.channel.Name, err)
			h.notifyAuthRequired()
			continue
		}
		log.Printf("EventSub: переподписка канала %s не удалась: %v", s.channel.Name, err)
		if h.dropState(s) && h.OnResubscribeFailed != nil {
			h.OnResubscribeFailed(s.channel, err)
		}
	}
}

// commitResubscribe записывает новую подписку channel.chat.message в
// канал, если тот всё ещё в реестре и сессия та же. Иначе (канал закрыли
// во время запроса) только что созданная подписка удаляется.
func (h *Hub) commitResubscribe(s *channelState, sessionID, subID string) bool {
	h.mu.Lock()
	if live := h.liveSessionLocked(sessionID); !h.closed && h.channels[s.channel.ID] == s && live != "" {
		s.sessionID = live
		s.subscriptionID = subID
		s.notificationSubscriptionID = ""
		s.deleteSubscriptionID = ""
		s.modesSubscriptionID = ""
		// Пока соединения не было, режимы могли поменяться, а события
		// мы не получали — запрашиваем состояние заново.
		s.modesSeen = false
		h.authNotified = false
		h.mu.Unlock()
		return true
	}
	alive := !h.closed && h.liveSessionLocked(sessionID) != ""
	h.mu.Unlock()
	if alive && subID != "" {
		h.deleteSubscriptions([]string{subID})
	}
	return false
}

// notifyAuthRequired вызывает OnAuthRequired один раз за серию ошибок
// авторизации: следующий раз — только после успешной подписки.
func (h *Hub) notifyAuthRequired() {
	h.mu.Lock()
	notify := !h.closed && !h.authNotified
	h.authNotified = true
	h.mu.Unlock()
	if notify && h.OnAuthRequired != nil {
		h.OnAuthRequired()
	}
}

// runLimited выполняет tasks, не больше n одновременно, и ждёт все.
func runLimited(n int, tasks []func()) {
	sem := make(chan struct{}, n)
	var wg sync.WaitGroup
	for _, task := range tasks {
		wg.Add(1)
		sem <- struct{}{}
		go func(task func()) {
			defer wg.Done()
			defer func() { <-sem }()
			task()
		}(task)
	}
	wg.Wait()
}

// closeStreams закрывает потоки читателя канала. Вызывать под h.mu.
func closeStreams(s *channelState) {
	close(s.messages)
	close(s.deletions)
	close(s.modes)
}

// removeChannelLocked убирает канал из реестра и закрывает его потоки.
// Если каналов больше нет, отвязывает соединение (оно не нужно, а
// подписки Twitch удалит сам вместе с ним) и возвращает то, что
// вызывающий закроет вне h.mu.
func (h *Hub) removeChannelLocked(s *channelState) []net.Conn {
	delete(h.channels, s.channel.ID)
	closeStreams(s)
	if len(h.channels) == 0 && !h.closed {
		return h.detachLocked()
	}
	return nil
}

// dropState убирает из реестра именно этот экземпляр канала. false —
// его там уже нет (закрыли параллельно), тогда колбэки звать не надо.
func (h *Hub) dropState(s *channelState) bool {
	h.mu.Lock()
	if h.channels[s.channel.ID] != s {
		h.mu.Unlock()
		return false
	}
	conns := h.removeChannelLocked(s)
	h.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
	return true
}

// unsubscribe убирает канал из реестра, закрывает его потоки и удаляет
// подписки. Запросы к Helix нужны, только пока сессия продолжает жить
// ради других каналов: если канал последний, закрывается соединение, а
// вместе с ним Twitch удаляет и подписки; после Close запросов нет.
func (h *Hub) unsubscribe(channelID string) error {
	h.mu.Lock()
	s, ok := h.channels[channelID]
	if !ok {
		h.mu.Unlock()
		return nil
	}
	ids := s.subscriptionIDs()
	live := s.sessionID != "" && s.sessionID == h.currentSessionIDLocked()
	conns := h.removeChannelLocked(s)
	h.mu.Unlock()

	for _, c := range conns {
		c.Close()
	}
	if len(conns) > 0 || !live {
		return nil
	}
	return h.deleteSubscriptions(ids)
}

// deleteSubscriptions удаляет подписки по ID (пустые пропускает).
// Возвращает первую ошибку: остальные на её фоне уже не так важны,
// чтобы затирать ими исходную причину.
func (h *Hub) deleteSubscriptions(ids []string) error {
	var first error
	for _, id := range ids {
		if id == "" {
			continue
		}
		if err := h.subs.DeleteSubscription(id); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// handleRevocation обрабатывает отзыв подписки Twitch'ем. Отзыв
// необязательной подписки (уведомления, удаления, режимы) только
// обнуляет её ID — канал продолжает работать. Отзыв channel.chat.message
// закрывает канал (OnRevoked) и удаляет его остальные подписки; сам
// отозванную подписку удалять не нужно — её уже нет.
func (h *Hub) handleRevocation(env eventSubEnvelope) {
	sub := env.Payload.Subscription
	broadcasterID := sub.Condition.BroadcasterUserID
	if broadcasterID == "" {
		return
	}

	h.mu.Lock()
	s, ok := h.channels[broadcasterID]
	if !ok {
		h.mu.Unlock()
		return
	}

	for _, opt := range optionalSubs {
		field := opt.field(s)
		if (sub.ID != "" && sub.ID == *field) || sub.Type == opt.typ {
			*field = ""
			h.mu.Unlock()
			log.Printf("EventSub: Twitch отозвал подписку %s канала %s (%s); канал работает без неё", sub.Type, s.channel.Name, sub.Status)
			return
		}
	}

	rest := []string{s.notificationSubscriptionID, s.deleteSubscriptionID, s.modesSubscriptionID}
	live := s.sessionID != "" && s.sessionID == h.currentSessionIDLocked()
	conns := h.removeChannelLocked(s)
	deleteRest := live && len(conns) == 0 && !h.closed
	if deleteRest {
		h.wg.Add(1)
	}
	h.mu.Unlock()

	for _, c := range conns {
		c.Close()
	}
	if deleteRest {
		// В фоне: readLoop не должен ждать HTTP.
		go func() {
			defer h.wg.Done()
			if err := h.deleteSubscriptions(rest); err != nil {
				log.Printf("EventSub: удалить подписки отозванного канала %s: %v", s.channel.Name, err)
			}
		}()
	}

	if h.OnRevoked != nil {
		h.OnRevoked(s.channel, sub.Status)
	}
}
