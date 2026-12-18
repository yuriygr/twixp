package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"twixp/internal/app"
	"twixp/internal/domain"
	"twixp/internal/infra/nettls"
)

const (
	defaultDeviceCodeURL = "https://id.twitch.tv/oauth2/device"
	defaultTokenURL      = "https://id.twitch.tv/oauth2/token"
)

// DeviceFlow реализует app.AuthFlow через Device Code Grant Flow —
// без client secret, ровно то, что нужно публичному десктоп-клиенту.
// Механика провалидирована отдельным спайком до переноса сюда.
type DeviceFlow struct {
	ClientID string
	Scopes   []string
	HTTP     *http.Client

	// DeviceCodeURL и TokenURL по умолчанию указывают на реальный
	// Twitch, но подменяемы в тестах на httptest-сервер.
	DeviceCodeURL string
	TokenURL      string
}

// NewDeviceFlow создаёт DeviceFlow с реальными эндпоинтами Twitch
// и разумным таймаутом по умолчанию. TLS-конфигурация — общая для
// всего приложения, см. internal/infra/nettls: раньше у DeviceFlow и
// у helix.Client были независимо заведённые http.Client с
// одинаковыми на вид, но нигде не переиспользуемыми настройками — и
// именно поэтому чинить TLS для одного было недостаточно.
func NewDeviceFlow(clientID string, scopes []string) *DeviceFlow {
	return &DeviceFlow{
		ClientID:      clientID,
		Scopes:        scopes,
		HTTP:          nettls.NewHTTPClient(nettls.DefaultTimeout),
		DeviceCodeURL: defaultDeviceCodeURL,
		TokenURL:      defaultTokenURL,
	}
}

type deviceCodeResponse struct {
	DeviceCode      string `json:"device_code"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
}

// toDomain — что показать пользователю; срок считается от now по
// expires_in (без него — неизвестен).
func (dc *deviceCodeResponse) toDomain(now time.Time) domain.DeviceCode {
	code := domain.DeviceCode{UserCode: dc.UserCode, VerificationURI: dc.VerificationURI}
	if dc.ExpiresIn > 0 {
		code.ExpiresAt = now.Add(time.Duration(dc.ExpiresIn) * time.Second)
	}
	return code
}

type tokenResponse struct {
	AccessToken  string   `json:"access_token"`
	RefreshToken string   `json:"refresh_token"`
	ExpiresIn    int      `json:"expires_in"`
	Scope        []string `json:"scope"`
	TokenType    string   `json:"token_type"`
}

type apiError struct {
	Status  int    `json:"status"`
	Message string `json:"message"`
}

// maxBodyBytes — потолок чтения тела ответа id.twitch.tv: настоящие
// ответы — сотни байт.
const maxBodyBytes = 64 << 10

// Паузы опроса — переменные ради тестов (чтобы не ждать секундами).
var (
	// defaultPollInterval — пауза между опросами, если Twitch не прислал
	// свой interval.
	defaultPollInterval = 5 * time.Second
	// slowDownStep — на сколько увеличить паузу по ответу slow_down
	// (RFC 8628, 3.5).
	slowDownStep = 5 * time.Second
)

// TokenError — ошибка обращения к серверу авторизации Twitch: либо
// ответ с HTTP-статусом ошибки (Status, Message), либо сбой сети, когда
// ответа не было вовсе (Status == 0, Err).
//
// Вызывающий код (app.AuthService) различает случаи по методам, не
// импортируя этот пакет: InvalidGrant() — сервер окончательно отверг
// refresh-токен, Temporary() — повторить позже (сеть, 429, 5xx).
type TokenError struct {
	Status  int
	Message string
	Err     error
}

func (e *TokenError) Error() string {
	if e.Status == 0 {
		if e.Err == nil {
			return "нет ответа от сервера авторизации"
		}
		return e.Err.Error()
	}
	if e.Message != "" {
		return fmt.Sprintf("status %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("status %d", e.Status)
}

// HTTPStatus — HTTP-статус ответа (0 — ответа не было).
func (e *TokenError) HTTPStatus() int { return e.Status }

// Temporary сообщает, что запрос может пройти при повторе: ответа не
// было (сеть, таймаут) либо сервер перегружен (429) или сбоит (5xx).
func (e *TokenError) Temporary() bool {
	return e.Status == 0 || e.Status == http.StatusTooManyRequests || e.Status >= 500
}

// InvalidGrant сообщает, что сервер окончательно отверг запрос: для
// Refresh это значит, что refresh-токен отозван, истёк или уже
// использован (Twitch отвечает 400 "Invalid refresh token", реже 401) —
// повторять с ним бесполезно, нужен новый вход.
func (e *TokenError) InvalidGrant() bool {
	return e.Status == http.StatusBadRequest || e.Status == http.StatusUnauthorized
}

// readTokenError собирает *TokenError из ответа с ошибкой. Ошибку
// разбора тела тихо игнорируем — статус всё равно есть.
func readTokenError(resp *http.Response) *TokenError {
	var apiErr apiError
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&apiErr)
	return &TokenError{Status: resp.StatusCode, Message: apiErr.Message}
}

// decodeBody разбирает успешный JSON-ответ в out (не больше maxBodyBytes).
func decodeBody(resp *http.Response, out interface{}) error {
	return json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(out)
}

// toDomain переносит ответ Twitch в domain.Token, посчитав абсолютное
// время истечения из ExpiresIn (секунды от "сейчас"). Общий хвост для
// Authorize и Refresh — оба получают tokenResponse с одинаковой
// формой и должны привести её к domain.Token одинаково.
func (t tokenResponse) toDomain() domain.Token {
	return domain.Token{
		AccessToken:  t.AccessToken,
		RefreshToken: t.RefreshToken,
		Scopes:       t.Scope,
		ExpiresAt:    time.Now().Add(time.Duration(t.ExpiresIn) * time.Second),
	}
}

// postForm — тот же PostForm у http.Client, но с context: ctx.Done()
// обрывает запрос на лету (не только между попытками — см. ctx.Done()
// в pollForToken), а не только не даёт запустить следующий.
//
// req.WithContext(ctx), а не http.NewRequestWithContext — последний
// появился только в Go 1.13, а реальная сборка этого проекта идёт
// настоящим Go 1.10.8 (см. Makefile/Readme) — на нём его просто нет.
// http.NewRequest + WithContext делает то же самое, доступен с Go 1.7.
func (f *DeviceFlow) postForm(ctx context.Context, targetURL string, form url.Values) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, targetURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return f.HTTP.Do(req)
}

// Authorize реализует app.AuthFlow. ctx позволяет прервать долгий
// (до нескольких минут — pollForToken ждёт, пока пользователь введёт
// код или истечёт таймаут Twitch) цикл опроса снаружи — см.
// AuthService.CancelAuthorize и AuthService.Logout.
func (f *DeviceFlow) Authorize(ctx context.Context, onPrompt func(domain.DeviceCode)) (domain.Token, error) {
	log.Println("device flow: запрашиваю device code у", f.DeviceCodeURL)
	dc, err := f.requestDeviceCode(ctx)
	if err != nil {
		log.Println("device flow: requestDeviceCode провалился:", err)
		return domain.Token{}, fmt.Errorf("request device code: %v", err)
	}
	log.Println("device flow: device code получен, user_code =", dc.UserCode)

	if onPrompt != nil {
		onPrompt(dc.toDomain(time.Now()))
	}

	tok, err := f.pollForToken(ctx, dc)
	if err != nil {
		log.Println("device flow: pollForToken провалился:", err)
		return domain.Token{}, fmt.Errorf("poll for token: %v", err)
	}
	log.Println("device flow: токен получен")

	return tok.toDomain(), nil
}

func (f *DeviceFlow) requestDeviceCode(ctx context.Context) (*deviceCodeResponse, error) {
	form := url.Values{}
	form.Set("client_id", f.ClientID)
	form.Set("scopes", strings.Join(f.Scopes, " "))

	resp, err := f.postForm(ctx, f.DeviceCodeURL, form)
	if err != nil {
		return nil, &TokenError{Err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, readTokenError(resp)
	}

	var dc deviceCodeResponse
	if err := decodeBody(resp, &dc); err != nil {
		return nil, err
	}
	return &dc, nil
}

// pollForToken опрашивает токен-эндпоинт, пока пользователь не введёт
// код. До истечения кода (deadline) переживает сбои: сетевая ошибка,
// 429 и 5xx — повод подождать и спросить снова, а не обрывать вход,
// пока пользователь набирает код. Окончательны только ответы по
// существу: access_denied (пользователь отказал), expired_token,
// неверный device code и прочие 4xx.
func (f *DeviceFlow) pollForToken(ctx context.Context, dc *deviceCodeResponse) (*tokenResponse, error) {
	interval := time.Duration(dc.Interval) * time.Second
	if interval <= 0 {
		interval = defaultPollInterval
	}
	deadline := time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second)

	failing := false // идёт серия временных сбоев (в журнал — только первый)
	transient := func(err error) {
		if !failing {
			log.Println("device flow: временный сбой, продолжаю опрос:", err)
		}
		failing = true
	}

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}

		form := url.Values{}
		form.Set("client_id", f.ClientID)
		form.Set("device_code", dc.DeviceCode)
		form.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")

		resp, err := f.postForm(ctx, f.TokenURL, form)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			transient(err)
			continue
		}

		if resp.StatusCode == http.StatusOK {
			var tok tokenResponse
			decErr := decodeBody(resp, &tok)
			resp.Body.Close()
			if decErr != nil {
				return nil, decErr
			}
			return &tok, nil
		}

		tokErr := readTokenError(resp)
		resp.Body.Close()

		if tokErr.Temporary() {
			transient(tokErr)
			continue
		}
		failing = false

		msg := strings.ToLower(tokErr.Message)
		switch {
		case strings.Contains(msg, "pending"):
			// пользователь ещё не подтвердил — ждём дальше
		case strings.Contains(msg, "slow"):
			interval += slowDownStep
		default:
			return nil, fmt.Errorf("twitch returned: %q (status %d)", tokErr.Message, tokErr.Status)
		}
	}

	return nil, fmt.Errorf("authorization timed out")
}

// Refresh реализует app.TokenRefresher — обновляет access token по
// refresh token без участия пользователя. Публичным клиентам (Device
// Code Flow) client_secret для этого не нужен.
//
// Важно: Twitch выдаёт refresh token одноразовым — использованный
// становится недействителен, а взамен приходит НОВЫЙ refresh token,
// который обязательно нужно сохранить вместо старого (это делает
// вызывающий код — AuthService — через Save после успешного Refresh).
//
// Ошибка — *TokenError, если сервер ответил ошибкой или не ответил
// вовсе (InvalidGrant/Temporary различают "токен отозван" и "нет
// связи"); ошибка разбора успешного ответа — обычная.
func (f *DeviceFlow) Refresh(refreshToken string) (domain.Token, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", f.ClientID)

	resp, err := f.HTTP.PostForm(f.TokenURL, form)
	if err != nil {
		return domain.Token{}, &TokenError{Err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return domain.Token{}, readTokenError(resp)
	}

	var tok tokenResponse
	if err := decodeBody(resp, &tok); err != nil {
		return domain.Token{}, fmt.Errorf("разобрать ответ refresh: %v", err)
	}

	return tok.toDomain(), nil
}

// Компиляционная проверка: DeviceFlow действительно реализует app.AuthFlow.
var _ app.AuthFlow = (*DeviceFlow)(nil)

// ...и app.TokenRefresher — один и тот же тип закрывает оба контракта,
// используя один и тот же client_id/HTTP-клиент/токен-эндпоинт.
var _ app.TokenRefresher = (*DeviceFlow)(nil)
