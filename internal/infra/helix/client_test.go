package helix

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"twixp/internal/app"
	"twixp/internal/domain"
)

// Признаки, по которым ошибки helix различают вызывающие пакеты
// (eventsub, app), не импортируя helix.
type httpStatuser interface{ HTTPStatus() int }
type temporary interface{ Temporary() bool }

func newTestClient(t *testing.T, h http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := NewClient("cid", func() (domain.Token, error) { return domain.Token{AccessToken: "tok"}, nil })
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	return c, srv
}

// noSleep подменяет ожидание перед повтором 429; возвращает записанные паузы.
func noSleep(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	var mu sync.Mutex
	sleep = func(d time.Duration) { mu.Lock(); waits = append(waits, d); mu.Unlock() }
	t.Cleanup(func() { sleep = time.Sleep; now = time.Now })
	return &waits
}

func TestAPIErrorTyped(t *testing.T) {
	cases := []struct {
		status    int
		temporary bool
	}{
		{400, false}, {401, false}, {403, false}, {404, false}, {409, false},
		{500, true}, {502, true}, {503, true},
	}
	for _, c := range cases {
		cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			fmt.Fprintf(w, `{"error":"x","status":%d,"message":"причина"}`, c.status)
		})
		err := cl.DeleteSubscription("id")

		apiErr, ok := err.(*APIError)
		if !ok {
			t.Fatalf("%d: ошибка %T (%v), ожидали *APIError", c.status, err, err)
		}
		if apiErr.Message != "причина" || !strings.Contains(err.Error(), "причина") {
			t.Errorf("%d: сообщение %q", c.status, err)
		}
		if s, ok := err.(httpStatuser); !ok || s.HTTPStatus() != c.status {
			t.Errorf("%d: HTTPStatus", c.status)
		}
		if tmp, ok := err.(temporary); !ok || tmp.Temporary() != c.temporary {
			t.Errorf("%d: Temporary = %v, ожидали %v", c.status, tmp.Temporary(), c.temporary)
		}
	}
}

func TestUnexpectedSuccessStatusIsAPIError(t *testing.T) {
	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK) // а ждём 202
		w.Write([]byte(`{"data":[{"id":"s"}]}`))
	})
	_, err := cl.CreateChatSubscription("sess", domain.Channel{ID: "1"}, domain.User{ID: "2"})
	if e, ok := err.(*APIError); !ok || e.Status != 200 {
		t.Fatalf("ошибка %T %v", err, err)
	}
}

func TestSubscriptionConflictIs409(t *testing.T) {
	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"error":"Conflict","status":409,"message":"subscription already exists"}`))
	})
	_, err := cl.CreateChatSubscription("sess", domain.Channel{ID: "1"}, domain.User{ID: "2"})
	if s, ok := err.(httpStatuser); !ok || s.HTTPStatus() != 409 {
		t.Fatalf("409 должен различаться по HTTPStatus: %T %v", err, err)
	}
}

func TestRateLimitRetriedOnceAfterReset(t *testing.T) {
	waits := noSleep(t)
	fixed := time.Unix(1000, 0)
	now = func() time.Time { return fixed }

	calls := 0
	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Ratelimit-Reset", "1002")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"status":429,"message":"too many"}`))
			return
		}
		w.Write([]byte(`{"data":[{"id":"7","login":"l"}]}`))
	})

	u, err := cl.GetUserByLogin("l")
	if err != nil || u.ID != "7" {
		t.Fatalf("после повтора: %+v, %v", u, err)
	}
	if calls != 2 || len(*waits) != 1 || (*waits)[0] != 2*time.Second {
		t.Fatalf("запросов %d, паузы %v; ожидали 2 запроса и паузу 2с", calls, *waits)
	}
}

func TestRateLimitGivesUpAfterOneRetry(t *testing.T) {
	waits := noSleep(t)
	fixed := time.Unix(1000, 0)
	now = func() time.Time { return fixed }

	calls := 0
	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Ratelimit-Reset", strconv.Itoa(1000+3600))
		w.WriteHeader(http.StatusTooManyRequests)
	})

	err := cl.DeleteSubscription("x")
	if calls != 2 {
		t.Fatalf("запросов %d, ожидали один повтор", calls)
	}
	if (*waits)[0] != maxRateLimitWait {
		t.Fatalf("пауза %v, ожидали потолок %v", (*waits)[0], maxRateLimitWait)
	}
	if tmp, ok := err.(temporary); !ok || !tmp.Temporary() {
		t.Fatalf("429 после повтора — временная ошибка, получили %T %v", err, err)
	}
}

func TestRateLimitWait(t *testing.T) {
	at := time.Unix(1000, 0)
	h := func(v string) http.Header { return http.Header{"Ratelimit-Reset": {v}} }
	cases := []struct {
		header http.Header
		want   time.Duration
	}{
		{h("1003"), 3 * time.Second},
		{h("999"), 0},
		{h("99999"), maxRateLimitWait},
		{h("мусор"), defaultRateLimitWait},
		{http.Header{}, defaultRateLimitWait},
	}
	for _, c := range cases {
		if got := rateLimitWait(c.header, at); got != c.want {
			t.Errorf("%v: %v, ожидали %v", c.header, got, c.want)
		}
	}
}

func TestUnauthorizedRetriedWithNewToken(t *testing.T) {
	var seen []string
	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") == "Bearer old" {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"status":401,"message":"Invalid OAuth token"}`))
			return
		}
		w.Write([]byte(`{"data":[{"id":"1"}]}`))
	})
	current := "old"
	var invalidated domain.Token
	cl.Token = func() (domain.Token, error) { return domain.Token{AccessToken: current}, nil }
	cl.InvalidateToken = func(tok domain.Token) { invalidated = tok; current = "new" }

	if _, err := cl.GetAuthenticatedUser(); err != nil {
		t.Fatal(err)
	}
	if invalidated.AccessToken != "old" || len(seen) != 2 || seen[1] != "Bearer new" {
		t.Fatalf("инвалидирован %q, запросы %v", invalidated.AccessToken, seen)
	}

	// Без InvalidateToken 401 — обычная *APIError.
	cl.InvalidateToken = nil
	current = "old"
	_, err := cl.GetAuthenticatedUser()
	if e, ok := err.(*APIError); !ok || e.Status != 401 {
		t.Fatalf("ошибка %T %v", err, err)
	}
}

func TestNetworkErrorIsTemporary(t *testing.T) {
	cl, srv := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {})
	srv.Close()

	_, err := cl.GetStream("1")
	if err == nil {
		t.Fatal("ожидали ошибку сети")
	}
	if _, ok := err.(*APIError); ok {
		t.Fatal("сетевая ошибка — не APIError")
	}
	if tmp, ok := err.(temporary); !ok || !tmp.Temporary() {
		t.Fatalf("сетевая ошибка должна быть временной: %T %v", err, err)
	}
}

func TestTimeoutIsTemporaryAndTimeout(t *testing.T) {
	block := make(chan struct{})
	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { <-block })
	defer close(block)
	cl.HTTP.Timeout = 50 * time.Millisecond

	_, err := cl.GetStream("1")
	ne, ok := err.(net.Error)
	if !ok || !ne.Timeout() || !ne.Temporary() {
		t.Fatalf("таймаут: %T %v", err, err)
	}
}

func TestTokenErrorKeepsTemporary(t *testing.T) {
	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("без токена запрос не должен уходить")
	})

	cl.Token = func() (domain.Token, error) { return domain.Token{}, app.ErrAuthUnavailable }
	err := cl.DeleteSubscription("x")
	if tmp, ok := err.(temporary); !ok || !tmp.Temporary() {
		t.Fatalf("нет связи с сервером авторизации — временная ошибка: %T %v", err, err)
	}

	cl.Token = func() (domain.Token, error) { return domain.Token{}, app.ErrNoReusableToken }
	err = cl.DeleteSubscription("x")
	if tmp, ok := err.(temporary); ok && tmp.Temporary() {
		t.Fatal("нужен вход — ошибка не временная")
	}
	if !strings.Contains(err.Error(), "get token") {
		t.Fatalf("сообщение %q", err)
	}
}

func TestBodyLimited(t *testing.T) {
	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		// Валидный JSON больше лимита: без LimitReader разобрался бы целиком.
		w.Write([]byte(`{"data":[{"set_id":"x","versions":[{"id":"1","image_url_1x":"`))
		w.Write([]byte(strings.Repeat("a", maxBodyBytes)))
		w.Write([]byte(`"}]}]}`))
	})
	if _, err := cl.GlobalBadges(); err == nil {
		t.Fatal("ответ больше лимита должен отвергаться")
	}
}

// Тела ответов дочитываются: и 401 перед повтором, и ошибки — соединение
// переиспользуется, а не открывается заново на каждый запрос.
func TestConnectionsReused(t *testing.T) {
	var mu sync.Mutex
	conns := 0
	calls := 0
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n%2 == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"status":401,"message":"` + strings.Repeat("x", 8000) + `"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"status":404,"message":"` + strings.Repeat("y", 8000) + `"}`))
	}))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateNew {
			mu.Lock()
			conns++
			mu.Unlock()
		}
	}
	srv.Start()
	defer srv.Close()

	cl := NewClient("cid", func() (domain.Token, error) { return domain.Token{AccessToken: "t"}, nil })
	cl.BaseURL = srv.URL
	cl.HTTP = srv.Client()
	cl.InvalidateToken = func(domain.Token) {}

	for i := 0; i < 5; i++ {
		if _, err := cl.GetStream("1"); err == nil {
			t.Fatal("ожидали 404")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if conns != 1 {
		t.Fatalf("соединений %d на %d запросов — тела ответов не дочитываются", conns, calls)
	}
}

func TestFollowedPagination(t *testing.T) {
	var afters []string
	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/channels/followed":
			after := r.URL.Query().Get("after")
			afters = append(afters, after)
			page := len(afters)
			cursor := fmt.Sprintf("c%d", page)
			if page == 3 {
				cursor = ""
			}
			fmt.Fprintf(w, `{"data":[{"broadcaster_id":"%d","broadcaster_login":"l%d","broadcaster_name":"N%d"}],"pagination":{"cursor":%q}}`,
				page, page, page, cursor)
		case "/streams/followed":
			w.Write([]byte(`{"data":[{"user_id":"2","user_login":"l2","type":"live","viewer_count":5}],"pagination":{}}`))
		default:
			http.NotFound(w, r)
		}
	})

	list, err := cl.GetFollowedChannels("me")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(afters, ",") != ",c1,c2" {
		t.Fatalf("курсоры %q", afters)
	}
	if len(list) != 3 {
		t.Fatalf("каналов %d", len(list))
	}
	live := 0
	for _, f := range list {
		if f.Live {
			live++
		}
	}
	if live != 1 {
		t.Fatalf("в эфире %d, ожидали 1: %+v", live, list)
	}
}

func TestFollowedPaginationLimited(t *testing.T) {
	pages := 0
	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/channels/followed" {
			pages++
		}
		w.Write([]byte(`{"data":[{"broadcaster_id":"1"}],"pagination":{"cursor":"next"}}`))
	})
	cl.GetFollowedChannels("me")
	if pages != maxFollowedPages {
		t.Fatalf("страниц %d, предел %d", pages, maxFollowedPages)
	}
}

func TestSendDropReason(t *testing.T) {
	var body map[string]string
	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&body)
		w.Write([]byte(`{"data":[{"message_id":"","is_sent":false,"drop_reason":{"code":"msg_duplicate","message":"дубликат"}}]}`))
	})
	cl.SenderID = "me"
	err := cl.Send(domain.Channel{ID: "42"}, "привет", "parent")
	if err == nil || !strings.Contains(err.Error(), "дубликат") {
		t.Fatalf("ошибка %v", err)
	}
	if body["broadcaster_id"] != "42" || body["reply_parent_message_id"] != "parent" || body["sender_id"] != "me" {
		t.Fatalf("тело запроса %v", body)
	}
	if _, ok := err.(*APIError); ok {
		t.Fatal("отказ по существу (200 OK) — не HTTP-ошибка")
	}
	d, ok := err.(interface{ DropReason() (string, string) })
	if !ok {
		t.Fatalf("ошибка %T без DropReason", err)
	}
	if code, msg := d.DropReason(); code != "msg_duplicate" || msg != "дубликат" {
		t.Fatalf("DropReason = %q, %q", code, msg)
	}
}

// Отказ без drop_reason и с одним только кодом: текст понятный, метод есть.
func TestSendDropWithoutReason(t *testing.T) {
	for _, c := range []struct{ body, text, code string }{
		{`{"data":[{"is_sent":false}]}`, "сообщение не отправлено: отклонено Twitch", ""},
		{`{"data":[{"is_sent":false,"drop_reason":{"code":"channel_settings"}}]}`, "сообщение не отправлено: channel_settings", "channel_settings"},
	} {
		cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(c.body)) })
		cl.SenderID = "me"
		err := cl.Send(domain.Channel{ID: "42"}, "привет", "")
		d, ok := err.(*DropError)
		if !ok {
			t.Fatalf("%s: ошибка %T (%v), ожидали *DropError", c.body, err, err)
		}
		if err.Error() != c.text {
			t.Fatalf("%s: текст %q", c.body, err.Error())
		}
		if code, msg := d.DropReason(); code != c.code || msg != "" {
			t.Fatalf("%s: DropReason = %q, %q", c.body, code, msg)
		}
	}
}

// Отправленное сообщение — без ошибки.
func TestSendOK(t *testing.T) {
	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"message_id":"m1","is_sent":true}]}`))
	})
	cl.SenderID = "me"
	if err := cl.Send(domain.Channel{ID: "42"}, "привет", ""); err != nil {
		t.Fatal(err)
	}
}

func TestSendRequiresSender(t *testing.T) {
	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {})
	if err := cl.Send(domain.Channel{ID: "1"}, "x", ""); err == nil {
		t.Fatal("без SenderID — ошибка")
	}
}

type authRequired interface{ AuthRequired() bool }

// 401 (в том числе после повтора с обновлённым токеном) и невозможность
// получить токен не временно — «нужна повторная авторизация»; прочие
// ошибки — нет.
func TestAuthRequired(t *testing.T) {
	for _, c := range []struct {
		status int
		auth   bool
	}{{401, true}, {403, false}, {404, false}, {500, false}} {
		cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
		})
		invalidated := 0
		cl.InvalidateToken = func(domain.Token) { invalidated++ }
		err := cl.DeleteSubscription("x")
		if a, ok := err.(authRequired); !ok || a.AuthRequired() != c.auth {
			t.Errorf("%d: AuthRequired у %T %v, ожидали %v", c.status, err, err, c.auth)
		}
		if c.status == 401 && invalidated != 1 {
			t.Errorf("401 должен повторяться с новым токеном один раз, было %d", invalidated)
		}
	}

	cl, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {})
	cl.Token = func() (domain.Token, error) { return domain.Token{}, app.ErrNoReusableToken }
	if a, ok := cl.DeleteSubscription("x").(authRequired); !ok || !a.AuthRequired() {
		t.Fatal("нет токена, который можно обновить, — нужна авторизация")
	}
	cl.Token = func() (domain.Token, error) { return domain.Token{}, app.ErrAuthUnavailable }
	if a, ok := cl.DeleteSubscription("x").(authRequired); !ok || a.AuthRequired() {
		t.Fatal("сервер авторизации недоступен — это временно, а не повторный вход")
	}

	// Токен перестал обновляться прямо на повторе после 401.
	cl, _ = newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	calls := 0
	cl.Token = func() (domain.Token, error) {
		calls++
		if calls > 1 {
			return domain.Token{}, app.ErrNoReusableToken
		}
		return domain.Token{AccessToken: "old"}, nil
	}
	cl.InvalidateToken = func(domain.Token) {}
	if a, ok := cl.DeleteSubscription("x").(authRequired); !ok || !a.AuthRequired() {
		t.Fatal("токен не обновился после 401 — нужна авторизация")
	}
}
