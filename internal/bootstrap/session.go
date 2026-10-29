//go:build windows
// +build windows

package bootstrap

import (
	"fmt"
	"log"

	"twixp/internal/app"
	"twixp/internal/domain"
	"twixp/internal/infra/eventsub"
	"twixp/internal/infra/helix"
	"twixp/internal/ui"
)

// Компиляционная проверка: helix.Client реализует то, что ожидает
// eventsub.Hub.
var _ eventsub.SubscriptionManager = (*helix.Client)(nil)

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
func (c *Container) SignIn(events app.SessionEvents, onPrompt func(userCode, verificationURI string)) (ui.Session, error) {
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
		// он только сообщает "список изменился". Ошибку сознательно не
		// поднимаем выше: потеря сохранённого списка не должна ронять
		// операцию над чатом, которая его вызвала (Add/Remove уже
		// применились к in-memory состоянию к этому моменту).
		if err := channelStore.Save(channels); err != nil {
			log.Println("сохранить список чатов:", err)
		}
	})

	supervisor := app.NewChatSupervisor(workspace, events)
	hub.OnRevoked = supervisor.ChannelRevoked
	hub.OnResubscribeFailed = supervisor.ResubscribeFailed
	hub.OnConnected = supervisor.Connected
	hub.OnDisconnected = supervisor.Disconnected

	supervisor.Restore(channelStore)

	// Фоновое обновление профилей не блокирует вход: первый показ идёт с
	// сохранёнными данными (из дискового кэша, мгновенно), обновление
	// подтягивается следом. Останавливается при закрытии контейнера.
	stopRefresh := supervisor.KeepProfilesFresh(profileRefreshInterval, helixClient.GetChannelsByIDs)
	c.cleanup.Add("обновление профилей каналов", func() error { stopRefresh(); return nil })

	return ui.Session{
		Workspace: workspace,
		Viewer:    me,
		Twitch:    helixClient,
	}, nil
}
