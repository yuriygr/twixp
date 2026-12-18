//go:build windows
// +build windows

package bootstrap

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"twixp/internal/app"
	"twixp/internal/domain"
	"twixp/internal/infra/badgecache"
	"twixp/internal/infra/eventsub"
	"twixp/internal/infra/helix"
	"twixp/internal/lifecycle"
	"twixp/internal/ui"
)

// Компиляционная проверка: helix.Client реализует то, что ожидает
// eventsub.Hub.
var _ eventsub.SubscriptionManager = (*helix.Client)(nil)

// ErrAlreadySignedIn — SignIn уже выполнен (или выполняется прямо сейчас):
// второй вызов создал бы второй хаб и второе WebSocket-соединение и
// подписал бы каналы дважды. После неудачного SignIn повторный вызов
// разрешён — так работает кнопка "Войти" после неудачного тихого входа.
var ErrAlreadySignedIn = errors.New("вход уже выполнен")

// errShuttingDown — SignIn закончился, когда приложение уже закрывается:
// всё созданное им уже закрыто.
var errShuttingDown = errors.New("приложение закрывается")

// SignIn выполняет вход целиком и собирает всё, что существует только после
// него: Helix-клиент, EventSub-хаб, ChatWorkspace и супервизора, который
// решает, что делать с событиями хаба. Часть ui.Backend; UI сам решает, когда
// его вызвать — один раз тихо сразу после старта, а если не получилось —
// показывает страницу входа.
//
// events — приёмник событий сессии (на практике окно, которое передаёт
// себя). onPrompt == nil — тихая попытка: переиспользовать или обновить
// сохранённый токен, а если нельзя — вернуть ошибку
// (app.ErrNoReusableToken) вместо Device Code Flow. onPrompt != nil —
// полный вход с показом кода.
//
// Успешный SignIn — один на процесс: повторный (и параллельный) вызов
// возвращает ErrAlreadySignedIn. Сессия закрывается вместе с контейнером
// (Close); сохранённые чаты открываются в фоне уже после возврата — окно
// узнаёт о них через events.ChannelsChanged.
func (c *Container) SignIn(events app.SessionEvents, onPrompt func(domain.DeviceCode)) (ui.Session, error) {
	if err := c.beginSignIn(); err != nil {
		return ui.Session{}, err
	}
	signedIn := false
	defer func() { c.endSignIn(signedIn) }()

	if onPrompt == nil {
		if _, err := c.auth.TryReuse(); err != nil {
			return ui.Session{}, err
		}
	} else {
		if _, err := c.auth.EnsureAuthenticated(onPrompt); err != nil {
			return ui.Session{}, err
		}
	}

	helixClient := helix.NewClient(c.cfg.ClientID, func() (domain.Token, error) {
		return c.auth.EnsureAuthenticated(nil)
	})
	// Живой 401 (Twitch отверг токен, который мы только что считали рабочим)
	// — сигнал не доверять больше локальному таймеру истечения и пойти на
	// принудительное обновление.
	helixClient.InvalidateToken = c.auth.MarkInvalid

	me, err := helixClient.GetAuthenticatedUser()
	if err != nil {
		// Токен есть, но Twitch недоступен (нет сети, 5xx, 429) — для окна
		// это то же «нет связи, повторяем», а не повод заново входить.
		if t, ok := err.(interface{ Temporary() bool }); ok && t.Temporary() {
			log.Println("получить профиль:", err)
			return ui.Session{}, app.ErrAuthUnavailable
		}
		return ui.Session{}, fmt.Errorf("получить профиль: %v", err)
	}
	helixClient.SenderID = me.ID

	// Порядок создания разрешает цикл "хабу нужны решения супервизора, а
	// супервизору — workspace, которому нужен хаб": хаб без коллбэков →
	// workspace (берёт у хаба читателей) → супервизор → коллбэки в хаб.
	// Хаб подключается к Twitch лениво, при первом добавленном канале, так
	// что коллбэки выставлены задолго до того, как их могут вызвать.
	hub := eventsub.NewHub(helixClient, me)

	channelStore := c.store.AsChannelStore()
	workspace := app.NewChatWorkspace(hub.NewReader, helixClient, func(channels []domain.Channel) {
		// Персистентность — забота вызывающей стороны, а не ChatWorkspace:
		// он только сообщает "сохраняемый список изменился" (по действию
		// пользователя или при окончательном закрытии канала). Ошибку
		// сознательно не поднимаем выше: потеря сохранённого списка не
		// должна ронять операцию над чатом, которая его вызвала.
		if err := channelStore.Save(channels); err != nil {
			log.Println("сохранить список чатов:", err)
		}
	})

	supervisor := app.NewChatSupervisor(workspace, events)
	hub.OnRevoked = supervisor.ChannelRevoked
	hub.OnResubscribeFailed = supervisor.ResubscribeFailed
	hub.OnConnected = supervisor.Connected
	hub.OnDisconnected = supervisor.Disconnected
	hub.OnAuthRequired = supervisor.AuthRequired

	// Сессия закрывается вместе с контейнером. Регистрируем до того, как
	// что-либо запущено в фоне: если контейнер уже закрыт (выход, пока шёл
	// вход), lifecycle.Stack закроет сессию прямо здесь.
	sess := &chatSession{supervisor: supervisor, hub: hub, workspace: workspace}
	c.cleanup.Add("чаты", sess.Close)
	if sess.isClosed() {
		return ui.Session{}, errShuttingDown
	}

	// Сохранённый список читается сразу, а подключение к каналам идёт в
	// фоне (см. app.ChatSupervisor.Restore): окно не ждёт сети.
	supervisor.Restore(channelStore)

	// Фоновое обновление профилей не блокирует вход: первый показ идёт с
	// сохранёнными данными (из дискового кэша, мгновенно), обновление
	// подтягивается следом. Останавливается вместе с супервизором.
	supervisor.KeepProfilesFresh(profileRefreshInterval, helixClient.GetChannelsByIDs)

	signedIn = true
	return ui.Session{
		Workspace: workspace,
		Viewer:    me,
		Twitch:    badgecache.New(helixClient, c.badgeCacheDir()),
	}, nil
}

// CancelSignIn прерывает ожидание кода в идущем интерактивном SignIn
// (кнопка «Отмена» на странице входа): тот возвращает app.ErrAuthCanceled,
// сохранённый токен не трогается. Часть ui.Backend.
func (c *Container) CancelSignIn() { c.auth.CancelAuthorize() }

// beginSignIn отмечает начало входа; ErrAlreadySignedIn — вход уже
// выполнен или выполняется.
func (c *Container) beginSignIn() error {
	c.signInMu.Lock()
	defer c.signInMu.Unlock()

	if c.signInBusy || c.signedIn {
		return ErrAlreadySignedIn
	}
	c.signInBusy = true
	return nil
}

// endSignIn отмечает конец входа: успешного или нет.
func (c *Container) endSignIn(ok bool) {
	c.signInMu.Lock()
	defer c.signInMu.Unlock()

	c.signInBusy = false
	if ok {
		c.signedIn = true
	}
}

// chatSession — всё, что создал SignIn и что надо закрыть при выходе.
type chatSession struct {
	supervisor *app.ChatSupervisor
	hub        *eventsub.Hub
	workspace  *app.ChatWorkspace

	mu     sync.Mutex
	closed bool
}

// sessionCloseWait — сколько выход ждёт фоновые задачи супервизора после
// закрытия хаба. Подключение к EventSub Hub.Close прерывает, но задача
// может висеть и в обычном HTTP-запросе к Helix (обновление профилей) —
// его дожидаться незачем: после Stop она ничего не сохранит.
const sessionCloseWait = 3 * time.Second

// Close закрывает сессию в порядке, обратном зависимостям: сначала
// останавливаются фоновые задачи супервизора (чтобы они больше не
// трогали workspace и не вычёркивали каналы из-за ошибок закрывающегося
// транспорта) — без ожидания: задача может висеть в подключении к Twitch,
// и прервать его может только закрытие хаба. Затем закрывается соединение
// с Twitch — подписки WebSocket-транспорта Twitch удаляет сам вместе с
// соединением, поэтому поканальные отписки при выходе не нужны; после
// этого фоновые задачи дожидаются (не дольше sessionCloseWait), и уже
// потом закрывается workspace: после Hub.Close закрытие читателей в сеть
// не ходит, и выход не ждёт Twitch. Повторный вызов ничего не делает.
func (s *chatSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	var errs lifecycle.Errors
	s.supervisor.Stop()
	if err := s.hub.Close(); err != nil {
		errs = append(errs, fmt.Errorf("EventSub: %v", err))
	}
	if !s.supervisor.Wait(sessionCloseWait) {
		log.Printf("фоновые задачи чатов не завершились за %v, выходим без них", sessionCloseWait)
	}
	if err := s.workspace.Close(); err != nil {
		errs = append(errs, fmt.Errorf("чаты: %v", err))
	}
	if len(errs) == 0 {
		return nil
	}
	return errs
}

// isClosed — закрыта ли уже сессия.
func (s *chatSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}
