package helix

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"twixp/internal/app"
	"twixp/internal/domain"
	"twixp/internal/infra/nettls"
)

// Client обязан реализовывать порт, который видит UI-слой.
var _ app.TwitchAPI = (*Client)(nil)

const defaultBaseURL = "https://api.twitch.tv/helix"

// TokenProvider возвращает текущий рабочий access token. В боевом коде
// это обёртка над app.AuthService.EnsureAuthenticated — пакет helix
// намеренно не знает про AuthService напрямую, чтобы отвечать только
// за HTTP-контракт Helix, а не за то, как устроена авторизация.
type TokenProvider func() (domain.Token, error)

// Client — HTTP-клиент Twitch Helix API.
type Client struct {
	ClientID string
	HTTP     *http.Client
	Token    TokenProvider
	BaseURL  string

	// SenderID — Twitch user ID авторизованного пользователя, от чьего
	// имени отправляются сообщения. Должен быть установлен до первого
	// вызова Send — обычно через GetAuthenticatedUser при старте
	// приложения.
	SenderID string

	// InvalidateToken — опциональный колбэк, вызываемый, когда Twitch
	// живьём ответил 401 на токен, который Token() только что выдал
	// как рабочий (обычно обёртка над app.AuthService.MarkInvalid).
	// nil-safe как Hub.OnRevoked: если не задан, живой 401 просто
	// возвращается вызывающему кодом как обычная ошибка — поведение
	// как было раньше, без повторных попыток.
	InvalidateToken func(domain.Token)
}

// NewClient создаёт Client с реальным Helix API и разумным таймаутом.
// TLS-конфигурация (доверенные корни, минимальная версия) — общая для
// всего приложения, см. internal/infra/nettls.
func NewClient(clientID string, token TokenProvider) *Client {
	return &Client{
		ClientID: clientID,
		HTTP:     nettls.NewHTTPClient(nettls.DefaultTimeout),
		Token:    token,
		BaseURL:  defaultBaseURL,
	}
}

// userDTO — один пользователь в ответе Get Users (только нужные поля).
type userDTO struct {
	ID              string `json:"id"`
	Login           string `json:"login"`
	DisplayName     string `json:"display_name"`
	ProfileImageURL string `json:"profile_image_url"`
	Description     string `json:"description"`
	BroadcasterType string `json:"broadcaster_type"`
	CreatedAt       string `json:"created_at"`
}

type usersResponse struct {
	Data []userDTO `json:"data"`
}

type apiError struct {
	Error   string `json:"error"`
	Status  int    `json:"status"`
	Message string `json:"message"`
}

// GetUserByLogin ищет пользователя (канал) по логину.
func (c *Client) GetUserByLogin(login string) (domain.User, error) {
	return c.getUser(url.Values{"login": {login}})
}

// GetAuthenticatedUser возвращает пользователя, которому принадлежит
// текущий токен — то есть аккаунт, от чьего имени будут отправляться
// сообщения. Обычно вызывается один раз при старте, чтобы заполнить
// SenderID.
func (c *Client) GetAuthenticatedUser() (domain.User, error) {
	return c.getUser(url.Values{})
}

func (c *Client) getUser(query url.Values) (domain.User, error) {
	users, err := c.getUsers(query)
	if err != nil {
		return domain.User{}, err
	}
	if len(users) == 0 {
		return domain.User{}, fmt.Errorf("user not found")
	}
	return users[0], nil
}

// fetchUsers — общая часть Get Users: возвращает всех найденных
// пользователей (может быть меньше запрошенных — например, если
// аккаунт удалён или заблокирован; пустой результат — не ошибка).
func (c *Client) fetchUsers(query url.Values) ([]userDTO, error) {
	var out usersResponse
	if err := c.getJSON("/users", query, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// getUsers — fetchUsers, сведённый к минимуму, нужному чату (domain.User).
func (c *Client) getUsers(query url.Values) ([]domain.User, error) {
	dtos, err := c.fetchUsers(query)
	if err != nil {
		return nil, err
	}

	users := make([]domain.User, 0, len(dtos))
	for _, u := range dtos {
		users = append(users, domain.User{
			ID:          u.ID,
			Login:       u.Login,
			DisplayName: u.DisplayName,
			AvatarURL:   u.ProfileImageURL,
		})
	}
	return users, nil
}

// GetUserProfile возвращает публичный профиль пользователя по ID — для
// окна "Профиль пользователя". По ID, а не по логину: ID есть в каждом
// сообщении и не меняется, а логин может смениться. Права не нужны.
func (c *Client) GetUserProfile(userID string) (domain.UserProfile, error) {
	dtos, err := c.fetchUsers(url.Values{"id": {userID}})
	if err != nil {
		return domain.UserProfile{}, err
	}
	if len(dtos) == 0 {
		return domain.UserProfile{}, fmt.Errorf("пользователь не найден")
	}

	u := dtos[0]
	profile := domain.UserProfile{
		ID:              u.ID,
		Login:           u.Login,
		DisplayName:     u.DisplayName,
		AvatarURL:       u.ProfileImageURL,
		Description:     u.Description,
		BroadcasterType: u.BroadcasterType,
	}
	// Дата — "2016-12-14T20:32:28Z". Не разобралась — оставляем нулевой,
	// окно просто не покажет строку про возраст аккаунта.
	if t, err := time.Parse(time.RFC3339, u.CreatedAt); err == nil {
		profile.CreatedAt = t
	}
	return profile, nil
}

// Лимиты на листание списков подписок: на всякий случай не ходить за
// бесконечно длинным списком. 5 страниц по 100 — 500 каналов, больше
// людей почти не держит в подписках; не поместившееся в список просто не
// предлагается (канал всё равно можно добавить, введя логин руками).
const (
	followedPageSize        = 100
	maxFollowedPages        = 5
	maxFollowedStreamsPages = 3
)

type followedChannelsResponse struct {
	Data []struct {
		BroadcasterID    string `json:"broadcaster_id"`
		BroadcasterLogin string `json:"broadcaster_login"`
		BroadcasterName  string `json:"broadcaster_name"`
	} `json:"data"`
	Pagination struct {
		Cursor string `json:"cursor"`
	} `json:"pagination"`
}

type followedStreamsResponse struct {
	Data []struct {
		UserID      string `json:"user_id"`
		UserLogin   string `json:"user_login"`
		UserName    string `json:"user_name"`
		GameName    string `json:"game_name"`
		Type        string `json:"type"`
		ViewerCount int    `json:"viewer_count"`
	} `json:"data"`
	Pagination struct {
		Cursor string `json:"cursor"`
	} `json:"pagination"`
}

// getJSON — GET с разбором JSON-ответа в out; не-200 превращается в
// *APIError.
func (c *Client) getJSON(path string, query url.Values, out interface{}) error {
	return c.call("GET", path, query, nil, http.StatusOK, out)
}

// fetchFollowedChannels листает Get Followed Channels (scope
// user:read:follows): каналы, на которые подписан пользователь.
func (c *Client) fetchFollowedChannels(userID string) ([]domain.Channel, error) {
	var channels []domain.Channel
	cursor := ""

	for page := 0; page < maxFollowedPages; page++ {
		query := url.Values{"user_id": {userID}, "first": {fmt.Sprint(followedPageSize)}}
		if cursor != "" {
			query.Set("after", cursor)
		}

		var out followedChannelsResponse
		if err := c.getJSON("/channels/followed", query, &out); err != nil {
			return nil, err
		}
		for _, d := range out.Data {
			channels = append(channels, domain.Channel{
				ID:          d.BroadcasterID,
				Name:        d.BroadcasterLogin,
				DisplayName: d.BroadcasterName,
			})
		}

		cursor = out.Pagination.Cursor
		if cursor == "" || len(out.Data) == 0 {
			break
		}
	}
	return channels, nil
}

// fetchFollowedStreams листает Get Followed Streams: у кого из подписок
// сейчас идёт эфир. user_id по правилам Twitch должен совпадать с
// пользователем токена — сюда всегда передаётся ID вошедшего.
func (c *Client) fetchFollowedStreams(userID string) ([]domain.LiveStream, error) {
	var streams []domain.LiveStream
	cursor := ""

	for page := 0; page < maxFollowedStreamsPages; page++ {
		query := url.Values{"user_id": {userID}, "first": {fmt.Sprint(followedPageSize)}}
		if cursor != "" {
			query.Set("after", cursor)
		}

		var out followedStreamsResponse
		if err := c.getJSON("/streams/followed", query, &out); err != nil {
			return nil, err
		}
		for _, d := range out.Data {
			if d.Type != "" && d.Type != "live" {
				continue
			}
			streams = append(streams, domain.LiveStream{
				UserID:      d.UserID,
				Login:       d.UserLogin,
				DisplayName: d.UserName,
				Game:        d.GameName,
				Viewers:     d.ViewerCount,
			})
		}

		cursor = out.Pagination.Cursor
		if cursor == "" || len(out.Data) == 0 {
			break
		}
	}
	return streams, nil
}

// GetFollowedChannels возвращает каналы из подписок пользователя с
// отметкой, у кого сейчас идёт эфир (см. domain.MergeFollowed) — для
// списка в диалоге "Добавить канал". Нужен scope user:read:follows;
// без него Twitch ответит ошибкой, и вызывающий код покажет, что
// подписки недоступны.
//
// Подписки — обязательная часть, а эфиры — украшение: если запрос про
// эфиры не удался, список всё равно отдаётся, просто без пометок "в
// эфире" (ошибка идёт в лог).
func (c *Client) GetFollowedChannels(userID string) ([]domain.FollowedChannel, error) {
	followed, err := c.fetchFollowedChannels(userID)
	if err != nil {
		return nil, err
	}

	live, err := c.fetchFollowedStreams(userID)
	if err != nil {
		log.Println("кто из подписок в эфире:", err)
		live = nil
	}

	return domain.MergeFollowed(followed, live), nil
}

type streamsResponse struct {
	Data []struct {
		Type        string `json:"type"`
		Title       string `json:"title"`
		GameName    string `json:"game_name"`
		ViewerCount int    `json:"viewer_count"`
		StartedAt   string `json:"started_at"`
	} `json:"data"`
}

// GetStream возвращает состояние трансляции канала (Get Streams, права
// не нужны). Пустой ответ — канал не в эфире, это не ошибка.
func (c *Client) GetStream(channelID string) (domain.StreamInfo, error) {
	var out streamsResponse
	if err := c.getJSON("/streams", url.Values{"user_id": {channelID}}, &out); err != nil {
		return domain.StreamInfo{}, err
	}
	if len(out.Data) == 0 {
		return domain.StreamInfo{}, nil
	}

	d := out.Data[0]
	// type у идущей трансляции — "live"; пустое значение Twitch
	// использует для ошибок и в эфир не считается.
	if d.Type != "live" {
		return domain.StreamInfo{}, nil
	}

	info := domain.StreamInfo{
		Live:    true,
		Title:   d.Title,
		Game:    d.GameName,
		Viewers: d.ViewerCount,
	}
	if t, err := time.Parse(time.RFC3339, d.StartedAt); err == nil {
		info.StartedAt = t
	}
	return info, nil
}

type followStatusResponse struct {
	Data []struct {
		FollowedAt string `json:"followed_at"`
	} `json:"data"`
}

// GetFollowStatus выясняет, подписан ли пользователь viewerID на канал
// channelID, и с какой даты (Get Followed Channels с фильтром по
// каналу; нужен scope user:read:follows, viewerID должен быть
// пользователем токена). Подписаться или отписаться из приложения
// нельзя: Twitch убрал такие запросы из API в 2021 году без замены.
func (c *Client) GetFollowStatus(viewerID, channelID string) (domain.FollowStatus, error) {
	var out followStatusResponse
	query := url.Values{"user_id": {viewerID}, "broadcaster_id": {channelID}}
	if err := c.getJSON("/channels/followed", query, &out); err != nil {
		return domain.FollowStatus{}, err
	}
	if len(out.Data) == 0 {
		return domain.FollowStatus{}, nil
	}

	status := domain.FollowStatus{Following: true}
	if t, err := time.Parse(time.RFC3339, out.Data[0].FollowedAt); err == nil {
		status.Since = t
	}
	return status, nil
}

// maxUsersPerRequest — сколько id Twitch принимает в одном Get Users.
const maxUsersPerRequest = 100

// GetChannelsByIDs возвращает актуальные данные каналов по их ID —
// для обновления того, что могло измениться с момента, когда канал
// был добавлен (аватарка, отображаемое имя, логин). По ID, а не по
// логину, потому что логин как раз и может смениться; ID — нет.
//
// Запрос идёт пачками по 100 (лимит Twitch), обычно это один вызов
// на все каналы сразу. Каналы, которых Twitch не вернул (аккаунт
// удалён или заблокирован), в результате просто отсутствуют.
func (c *Client) GetChannelsByIDs(ids []string) ([]domain.Channel, error) {
	var channels []domain.Channel

	for start := 0; start < len(ids); start += maxUsersPerRequest {
		end := start + maxUsersPerRequest
		if end > len(ids) {
			end = len(ids)
		}

		users, err := c.getUsers(url.Values{"id": ids[start:end]})
		if err != nil {
			return nil, err
		}
		for _, u := range users {
			channels = append(channels, domain.Channel{
				ID:          u.ID,
				Name:        u.Login,
				DisplayName: u.DisplayName,
				AvatarURL:   u.AvatarURL,
			})
		}
	}

	return channels, nil
}

// GetChannelByLogin находит канал (вещателя) по логину — удобная
// обёртка над GetUserByLogin для случаев, когда нужен именно
// domain.Channel (например, пользователь добавляет новый чат в
// сайдбар по имени канала).
func (c *Client) GetChannelByLogin(login string) (domain.Channel, error) {
	user, err := c.GetUserByLogin(login)
	if err != nil {
		return domain.Channel{}, err
	}
	return domain.Channel{
		ID:          user.ID,
		Name:        user.Login,
		DisplayName: user.DisplayName,
		AvatarURL:   user.AvatarURL,
	}, nil
}

type sendMessageRequest struct {
	BroadcasterID        string `json:"broadcaster_id"`
	SenderID             string `json:"sender_id"`
	Message              string `json:"message"`
	ReplyParentMessageID string `json:"reply_parent_message_id,omitempty"`
}

// sendMessageResponse — тело ответа Send Chat Message. Ключевое место —
// IsSent/DropReason: Twitch решает вопросы модерации (бан, таймаут,
// режим "только для подписчиков", медленный режим, AutoMod и т.п.) уже
// ПОСЛЕ приёма запроса и сообщает об отказе тем же 200 OK, через эти
// поля — НЕ HTTP-ошибкой. Проверки одного StatusCode недостаточно, см.
// Client.Send.
type sendMessageResponse struct {
	Data []struct {
		MessageID  string `json:"message_id"`
		IsSent     bool   `json:"is_sent"`
		DropReason *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"drop_reason"`
	} `json:"data"`
}

type createSubscriptionRequest struct {
	Type      string            `json:"type"`
	Version   string            `json:"version"`
	Condition map[string]string `json:"condition"`
	Transport map[string]string `json:"transport"`
}

type createSubscriptionResponse struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

// CreateChatSubscription создаёт EventSub-подписку на сообщения чата
// канала broadcaster, доставляемую в уже открытую WebSocket-сессию
// sessionID. viewer — авторизованный пользователь, от чьего имени
// делается подписка (тот же аккаунт, что и SenderID для отправки).
//
// Реализует eventsub.SubscriptionManager структурно — этот пакет
// ничего не знает про eventsub и не импортирует его.
func (c *Client) CreateChatSubscription(sessionID string, broadcaster domain.Channel, viewer domain.User) (string, error) {
	return c.createChatSubscription("channel.chat.message", sessionID, broadcaster, viewer)
}

// CreateChatNotificationSubscription — то же самое, но на системные
// уведомления чата (подписки, рейды, объявления и т.п. — EventSub
// channel.chat.notification, см. eventsub/message.go decodeChatNotification).
// Тот же scope (user:read:chat), что и у обычных сообщений — заводить
// отдельно и просить пользователя войти заново не нужно.
func (c *Client) CreateChatNotificationSubscription(sessionID string, broadcaster domain.Channel, viewer domain.User) (string, error) {
	return c.createChatSubscription("channel.chat.notification", sessionID, broadcaster, viewer)
}

// CreateChatMessageDeleteSubscription — то же самое, но на удаление
// сообщений (модератор/бот стёр конкретное сообщение, см.
// eventsub/message.go decodeMessageDelete). Тот же scope
// (user:read:chat), что и у остальных двух — заводить отдельно и
// просить пользователя войти заново не нужно.
func (c *Client) CreateChatMessageDeleteSubscription(sessionID string, broadcaster domain.Channel, viewer domain.User) (string, error) {
	return c.createChatSubscription("channel.chat.message_delete", sessionID, broadcaster, viewer)
}

// CreateChatSettingsSubscription — то же самое, но на изменения
// режимов чата (только смайлики, только подписчики, медленный режим и
// т.п. — EventSub channel.chat_settings.update, см.
// eventsub/message.go decodeChatSettingsUpdate). Тот же scope
// (user:read:chat), что и у остальных — заново входить не нужно.
func (c *Client) CreateChatSettingsSubscription(sessionID string, broadcaster domain.Channel, viewer domain.User) (string, error) {
	return c.createChatSubscription("channel.chat_settings.update", sessionID, broadcaster, viewer)
}

// chatSettingsResponse — тело ответа Get Chat Settings. Только поля,
// доступные без прав модератора (non_moderator_chat_delay* требуют
// moderator:read:chat_settings и нам не нужны). Длительности — nil,
// когда соответствующий режим выключен.
type chatSettingsResponse struct {
	Data []struct {
		EmoteMode            bool `json:"emote_mode"`
		FollowerMode         bool `json:"follower_mode"`
		FollowerModeDuration *int `json:"follower_mode_duration"` // минуты
		SlowMode             bool `json:"slow_mode"`
		SlowModeWaitTime     *int `json:"slow_mode_wait_time"` // секунды
		SubscriberMode       bool `json:"subscriber_mode"`
		UniqueChatMode       bool `json:"unique_chat_mode"`
	} `json:"data"`
}

// GetChatModes возвращает текущие режимы чата канала — начальное
// состояние для плашек; дальнейшие изменения приходят по подписке
// (CreateChatSettingsSubscription). Права модератора не нужны:
// без moderator_id Twitch отдаёт всё, кроме модераторских полей.
func (c *Client) GetChatModes(broadcaster domain.Channel) (domain.ChatModes, error) {
	var out chatSettingsResponse
	if err := c.getJSON("/chat/settings", url.Values{"broadcaster_id": {broadcaster.ID}}, &out); err != nil {
		return domain.ChatModes{}, err
	}
	if len(out.Data) == 0 {
		return domain.ChatModes{}, fmt.Errorf("chat settings: пустой ответ")
	}

	d := out.Data[0]
	modes := domain.ChatModes{
		EmoteOnly:       d.EmoteMode,
		SubscribersOnly: d.SubscriberMode,
		FollowersOnly:   d.FollowerMode,
		SlowMode:        d.SlowMode,
		UniqueOnly:      d.UniqueChatMode,
	}
	if d.FollowerModeDuration != nil {
		modes.FollowersMinutes = *d.FollowerModeDuration
	}
	if d.SlowModeWaitTime != nil {
		modes.SlowSeconds = *d.SlowModeWaitTime
	}
	return modes, nil
}

func (c *Client) createChatSubscription(subType, sessionID string, broadcaster domain.Channel, viewer domain.User) (string, error) {
	body := createSubscriptionRequest{
		Type:    subType,
		Version: "1",
		Condition: map[string]string{
			"broadcaster_user_id": broadcaster.ID,
			"user_id":             viewer.ID,
		},
		Transport: map[string]string{
			"method":     "websocket",
			"session_id": sessionID,
		},
	}

	data, err := json.Marshal(body)
	if err != nil {
		return "", err
	}

	var out createSubscriptionResponse
	if err := c.call("POST", "/eventsub/subscriptions", nil, data, http.StatusAccepted, &out); err != nil {
		return "", err
	}
	if len(out.Data) == 0 {
		return "", fmt.Errorf("helix: subscription created but no id returned")
	}

	return out.Data[0].ID, nil
}

// DeleteSubscription удаляет ранее созданную EventSub-подписку.
func (c *Client) DeleteSubscription(subscriptionID string) error {
	return c.call("DELETE", "/eventsub/subscriptions", url.Values{"id": {subscriptionID}}, nil, http.StatusNoContent, nil)
}

type badgesResponse struct {
	Data []struct {
		SetID    string `json:"set_id"`
		Versions []struct {
			ID         string `json:"id"`
			ImageURL1x string `json:"image_url_1x"`
		} `json:"versions"`
	} `json:"data"`
}

// GlobalBadges возвращает глобальный каталог бейджей — те, что
// одинаковы на всех каналах (модератор, Prime, турбо и т.п.). Вызывать
// один раз за сессию (см. chatPane.setGlobalBadgeCatalog) — этот набор
// не меняется от канала к каналу, в отличие от ChannelBadges.
func (c *Client) GlobalBadges() (map[domain.Badge]string, error) {
	return c.fetchBadges("/chat/badges/global", nil)
}

// ChannelBadges возвращает каталог бейджей САМОГО канала — кастомные
// уровни подписки, кастомные бейджи за биты и т.п., которых нет в
// GlobalBadges. Ключ — domain.Badge{Name: set_id, Version: id}, то же
// самое, что приходит в domain.ChatMessage.Badges из EventSub (см.
// eventsub/message.go, decodeChatMessage) — можно сравнивать напрямую.
//
// Специально не объединяет результат с GlobalBadges: у каждого из двух
// каталогов свой жизненный цикл (глобальный — один на сессию, канальный
// — по одному на каждый открытый канал), сливать их в один кэш на
// стороне UI дешевле и даёт бейджам из уже готового глобального
// каталога появиться раньше, чем догрузится каталог конкретного канала
// (см. chatPane.resolveBadge/badgeImageURL).
func (c *Client) ChannelBadges(channel domain.Channel) (map[domain.Badge]string, error) {
	return c.fetchBadges("/chat/badges", url.Values{"broadcaster_id": {channel.ID}})
}

func (c *Client) fetchBadges(path string, query url.Values) (map[domain.Badge]string, error) {
	var out badgesResponse
	if err := c.getJSON(path, query, &out); err != nil {
		return nil, err
	}

	badges := make(map[domain.Badge]string)
	for _, set := range out.Data {
		for _, v := range set.Versions {
			badges[domain.Badge{Name: set.SetID, Version: v.ID}] = v.ImageURL1x
		}
	}
	return badges, nil
}

// Send реализует app.ChatSender через Helix "Send Chat Message".
// replyToMessageID — ID сообщения, на которое отвечаем (Twitch
// "reply"), либо "" для обычного сообщения.
//
// Важный нюанс этого эндпоинта: успешный HTTP-статус (200 OK) НЕ
// гарантирует, что сообщение реально появилось в чате. Решения о
// модерации (бан, таймаут, режим "только для подписчиков", медленный
// режим, сработавший AutoMod и т.п.) принимаются уже после приёма
// запроса и сообщаются тем же 200 OK через поля is_sent/drop_reason в
// теле ответа — см. https://discuss.dev.twitch.com/t/59079. Слишком
// длинное сообщение (>500 символов) — исключение, оно отклоняется
// обычной HTTP-ошибкой (400) ещё до этой проверки.
func (c *Client) Send(channel domain.Channel, text string, replyToMessageID string) error {
	if c.SenderID == "" {
		return fmt.Errorf("helix: SenderID is not set — call GetAuthenticatedUser first")
	}

	data, err := json.Marshal(sendMessageRequest{
		BroadcasterID:        channel.ID,
		SenderID:             c.SenderID,
		Message:              text,
		ReplyParentMessageID: replyToMessageID,
	})
	if err != nil {
		return err
	}

	// 200 OK тут ещё не значит "сообщение реально появилось в чате" —
	// см. комментарий у sendMessageResponse. Отдельно от обычных
	// HTTP-ошибок (*APIError из call): это не сбой запроса, а
	// содержательный ответ "запрос принят, но отправить отказались".
	var out sendMessageResponse
	if err := c.call("POST", "/chat/messages", nil, data, http.StatusOK, &out); err != nil {
		return err
	}
	if len(out.Data) == 0 {
		return fmt.Errorf("helix: пустой ответ на отправку сообщения")
	}

	if result := out.Data[0]; !result.IsSent {
		drop := &DropError{}
		if result.DropReason != nil {
			drop.Code = result.DropReason.Code
			drop.Message = result.DropReason.Message
		}
		return drop
	}

	return nil
}

// call выполняет запрос через do и проверяет ответ: статус, отличный от
// want, превращается в *APIError; при out != nil тело (не больше
// maxBodyBytes) разбирается как JSON в out. Тело ответа всегда
// дочитывается и закрывается.
func (c *Client) call(method, path string, query url.Values, body []byte, want int, out interface{}) error {
	resp, err := c.do(method, path, query, body)
	if err != nil {
		return err
	}
	defer drainAndClose(resp)

	if resp.StatusCode != want {
		return readAPIError(resp)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(out); err != nil {
		return fmt.Errorf("helix: разобрать ответ %s: %v", path, err)
	}
	return nil
}

// do выполняет HTTP-запрос к Helix с текущим токеном. Повторяет его не
// больше одного раза на каждый из двух случаев:
//
//   - живой 401 — токен на вид рабочий, а сервер его не принял:
//     InvalidateToken, новый токен, повтор;
//   - 429 — исчерпан лимит запросов: ждём до Ratelimit-Reset (не дольше
//     maxRateLimitWait) и повторяем.
//
// Это не универсальный retry: сетевые сбои и 5xx возвращаются сразу,
// решать, повторять ли, — вызывающему коду (по Temporary() у ошибки).
// body передаётся как готовый []byte (не io.Reader), потому что при
// повторе тело нужно отправить второй раз — nil для запросов без тела
// (GET/DELETE).
//
// Ошибка сети возвращается обёрнутой (Temporary() == true), ошибка
// получения токена — тоже обёрнутой, с Temporary() от исходной.
func (c *Client) do(method, path string, query url.Values, body []byte) (*http.Response, error) {
	tok, err := c.Token()
	if err != nil {
		return nil, &tokenError{what: "get token", err: err}
	}

	retried401, retried429 := false, false
	for {
		resp, err := c.doOnce(method, path, query, tok, body)
		if err != nil {
			return nil, &netError{err: err}
		}

		switch {
		case resp.StatusCode == http.StatusUnauthorized && c.InvalidateToken != nil && !retried401:
			retried401 = true
			drainAndClose(resp)
			c.InvalidateToken(tok)

			tok, err = c.Token()
			if err != nil {
				return nil, &tokenError{what: "get token after 401", err: err}
			}

		case resp.StatusCode == http.StatusTooManyRequests && !retried429:
			retried429 = true
			wait := rateLimitWait(resp.Header, now())
			drainAndClose(resp)
			log.Printf("helix: %s %s — 429, повтор через %v", method, path, wait)
			sleep(wait)

		default:
			return resp, nil
		}
	}
}

func (c *Client) doOnce(method, path string, query url.Values, tok domain.Token, body []byte) (*http.Response, error) {
	u := c.BaseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}

	req, err := http.NewRequest(method, u, reader)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Client-Id", c.ClientID)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	return c.HTTP.Do(req)
}

const (
	// maxBodyBytes — потолок чтения тела ответа Helix. Настоящие ответы
	// на порядки меньше (самый большой — каталог бейджей, десятки
	// килобайт); потолок защищает слабую машину от неожиданно огромного
	// ответа (ошибка прокси, сбой на стороне сервера).
	maxBodyBytes = 1 << 20

	// maxRateLimitWait — дольше этого не ждём сброса лимита перед
	// повтором: вызывающий код (часто — окно, ждущее ответа) не должен
	// висеть минуту; если лимит не сбросился, пусть решает сам.
	maxRateLimitWait = 5 * time.Second

	// defaultRateLimitWait — пауза при 429 без понятного Ratelimit-Reset.
	defaultRateLimitWait = time.Second
)

// sleep/now — переменные ради тестов (429 без настоящего ожидания).
var (
	sleep = time.Sleep
	now   = time.Now
)

// rateLimitWait — сколько ждать перед повтором после 429: до момента из
// заголовка Ratelimit-Reset (Unix-время в секундах, когда корзина
// запросов снова наполнится), но не дольше maxRateLimitWait.
func rateLimitWait(h http.Header, at time.Time) time.Duration {
	reset, err := strconv.ParseInt(h.Get("Ratelimit-Reset"), 10, 64)
	if err != nil {
		return defaultRateLimitWait
	}
	wait := time.Unix(reset, 0).Sub(at)
	if wait < 0 {
		return 0
	}
	if wait > maxRateLimitWait {
		return maxRateLimitWait
	}
	return wait
}

// drainAndClose дочитывает (в пределах maxBodyBytes) и закрывает тело
// ответа: так соединение возвращается в пул keep-alive, а не рвётся.
func drainAndClose(resp *http.Response) {
	io.Copy(ioutil.Discard, io.LimitReader(resp.Body, maxBodyBytes))
	resp.Body.Close()
}

// APIError — ответ Helix с неожиданным HTTP-статусом (любой статус, кроме
// ожидаемого успешного). Вызывающий код различает ошибки по методам, не
// импортируя helix: HTTPStatus() — код ответа, Temporary() — стоит ли
// повторить позже.
type APIError struct {
	Status  int    // HTTP-статус ответа
	Message string // поле message из тела ответа Twitch, если было
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("helix: status %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("helix: unexpected status %d", e.Status)
}

// HTTPStatus возвращает HTTP-статус ответа.
func (e *APIError) HTTPStatus() int { return e.Status }

// Temporary сообщает, что запрос имеет смысл повторить позже: лимит
// запросов (429) или сбой на стороне Twitch (5xx). Остальные статусы
// (400, 401, 403, 404, 409…) повтором не исправить.
func (e *APIError) Temporary() bool {
	return e.Status == http.StatusTooManyRequests || e.Status >= 500
}

// AuthRequired сообщает, что Twitch не принял токен (401) — даже после
// обновления (см. Client.do): нужна повторная авторизация, а не повод
// считать неисправным то, к чему был запрос.
func (e *APIError) AuthRequired() bool { return e.Status == http.StatusUnauthorized }

// readAPIError собирает *APIError из ответа (тело — не больше
// maxBodyBytes; нечитаемое тело — не повод терять статус).
func readAPIError(resp *http.Response) error {
	var body apiError
	json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&body)
	return &APIError{Status: resp.StatusCode, Message: body.Message}
}

// DropError — Twitch принял запрос на отправку (200 OK), но сообщение в чат
// не пропустил (is_sent=false): бан, таймаут, режим чата, AutoMod и т.п.
// Code/Message — поля drop_reason как есть (могут быть пустыми; коды
// Twitch не публикует). Вызывающий код узнаёт её по методу DropReason, не
// импортируя helix.
type DropError struct {
	Code    string
	Message string
}

func (e *DropError) Error() string {
	reason := "отклонено Twitch"
	switch {
	case e.Message != "":
		reason = e.Message
	case e.Code != "":
		reason = e.Code
	}
	return "сообщение не отправлено: " + reason
}

// DropReason — сырые code и message из drop_reason.
func (e *DropError) DropReason() (code, message string) { return e.Code, e.Message }

// netError — запрос не дошёл до ответа: нет сети, DNS, таймаут, обрыв
// TLS. Всегда временная: повтор через какое-то время может пройти, а
// закрывать из-за пропавшей сети что-либо насовсем нельзя.
type netError struct{ err error }

func (e *netError) Error() string   { return e.err.Error() }
func (e *netError) Temporary() bool { return true }

// Timeout — как у исходной ошибки (net.Error), если она умеет.
func (e *netError) Timeout() bool {
	t, ok := e.err.(interface{ Timeout() bool })
	return ok && t.Timeout()
}

// tokenError — не удалось получить токен для запроса. Временная, если
// временна исходная причина: app.ErrAuthUnavailable (нет связи с
// сервером авторизации) или ошибка с Temporary() == true.
type tokenError struct {
	what string
	err  error
}

func (e *tokenError) Error() string { return e.what + ": " + e.err.Error() }

func (e *tokenError) Temporary() bool {
	if e.err == app.ErrAuthUnavailable {
		return true
	}
	t, ok := e.err.(interface{ Temporary() bool })
	return ok && t.Temporary()
}

// AuthRequired — токена нет и не временно (например, refresh-токен отозван
// или протух, app.ErrNoReusableToken): нужна повторная авторизация.
func (e *tokenError) AuthRequired() bool { return !e.Temporary() }

// Компиляционная проверка: Client действительно реализует app.ChatSender.
var _ app.ChatSender = (*Client)(nil)
