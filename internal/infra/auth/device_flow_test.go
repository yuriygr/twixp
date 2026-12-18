package auth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"twixp/internal/domain"
)

// fastPolling убирает секундные паузы опроса.
func fastPolling(t *testing.T) {
	t.Helper()
	defaultPollInterval, slowDownStep = time.Millisecond, time.Millisecond
	t.Cleanup(func() { defaultPollInterval, slowDownStep = 5*time.Second, 5*time.Second })
}

// tokenServer — id.twitch.tv: device code выдаётся сразу, а ответы
// токен-эндпоинта берутся по очереди из сценария. Элемент сценария —
// "статус сообщение" ошибки, "ok" (выдать токен) или "drop" (оборвать
// соединение).
func tokenServer(t *testing.T, expiresIn int, script ...string) (*DeviceFlow, *int) {
	t.Helper()
	var mu sync.Mutex
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/device":
			fmt.Fprintf(w, `{"device_code":"dc","expires_in":%d,"interval":0,"user_code":"ABCD","verification_uri":"https://twitch.tv/activate"}`, expiresIn)
		case "/token":
			mu.Lock()
			step := "400 authorization_pending"
			if polls < len(script) {
				step = script[polls]
			}
			polls++
			mu.Unlock()

			switch {
			case step == "ok":
				w.Write([]byte(`{"access_token":"at","refresh_token":"rt","expires_in":3600,"scope":["user:read:chat"]}`))
			case step == "drop":
				conn, _, _ := w.(http.Hijacker).Hijack()
				conn.Close()
			default:
				var status int
				var msg string
				fmt.Sscanf(step, "%d %s", &status, &msg)
				w.WriteHeader(status)
				fmt.Fprintf(w, `{"status":%d,"message":%q}`, status, msg)
			}
		}
	}))
	t.Cleanup(srv.Close)

	f := NewDeviceFlow("cid", []string{"user:read:chat"})
	f.HTTP = srv.Client()
	f.DeviceCodeURL = srv.URL + "/device"
	f.TokenURL = srv.URL + "/token"
	return f, &polls
}

func TestAuthorizeSurvivesTransientFailures(t *testing.T) {
	fastPolling(t)
	f, polls := tokenServer(t, 60,
		"400 authorization_pending",
		"503 service_unavailable",
		"drop",
		"429 too_many_requests",
		"502 bad_gateway",
		"400 slow_down",
		"ok",
	)

	var prompted domain.DeviceCode
	before := time.Now()
	tok, err := f.Authorize(context.Background(), func(dc domain.DeviceCode) { prompted = dc })
	if err != nil {
		t.Fatalf("временные сбои не должны обрывать вход: %v", err)
	}
	if tok.AccessToken != "at" || tok.RefreshToken != "rt" {
		t.Fatalf("токен %+v", tok)
	}
	if prompted.UserCode != "ABCD" || prompted.VerificationURI != "https://twitch.tv/activate" {
		t.Fatalf("код %+v", prompted)
	}
	// Срок — expires_in (60 с) от момента получения кода.
	if prompted.ExpiresAt.Before(before.Add(60*time.Second)) || prompted.ExpiresAt.After(time.Now().Add(60*time.Second)) {
		t.Fatalf("срок кода %v, ожидалось ~%v", prompted.ExpiresAt, before.Add(60*time.Second))
	}
	if *polls != 7 {
		t.Fatalf("опросов %d", *polls)
	}
}

func TestAuthorizeFinalErrors(t *testing.T) {
	fastPolling(t)
	for _, step := range []string{"400 access_denied", "400 expired_token", "400 invalid_device_code", "403 forbidden"} {
		f, polls := tokenServer(t, 60, step, "ok")
		_, err := f.Authorize(context.Background(), nil)
		if err == nil {
			t.Fatalf("%s: ожидали ошибку", step)
		}
		if *polls != 1 {
			t.Fatalf("%s: окончательный ответ не повторяется, опросов %d", step, *polls)
		}
	}
}

func TestAuthorizeTimesOut(t *testing.T) {
	fastPolling(t)
	f, _ := tokenServer(t, 1) // всё время pending
	start := time.Now()
	_, err := f.Authorize(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("ожидали таймаут, получили %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("опрос не уважает срок device code")
	}
}

func TestAuthorizeCancelled(t *testing.T) {
	fastPolling(t)
	f, _ := tokenServer(t, 600)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()

	_, err := f.Authorize(ctx, nil)
	if err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Fatalf("ожидали отмену, получили %v", err)
	}
}

// Без expires_in срок кода неизвестен (нулевой), а не "уже истёк".
func TestDeviceCodeWithoutExpiry(t *testing.T) {
	dc := (&deviceCodeResponse{UserCode: "X", VerificationURI: "u"}).toDomain(time.Now())
	if !dc.ExpiresAt.IsZero() || dc.UserCode != "X" || dc.VerificationURI != "u" {
		t.Fatalf("%+v", dc)
	}
}

// Признаки ошибки Refresh — как их проверяет app.AuthService.
type temporary interface{ Temporary() bool }
type invalidGrant interface{ InvalidGrant() bool }

func refreshServer(t *testing.T, status int, body string) *DeviceFlow {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "rt" {
			t.Errorf("форма %v", r.Form)
		}
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	f := NewDeviceFlow("cid", nil)
	f.HTTP = srv.Client()
	f.TokenURL = srv.URL
	return f
}

func TestRefreshOK(t *testing.T) {
	f := refreshServer(t, 200, `{"access_token":"a2","refresh_token":"r2","expires_in":3600}`)
	tok, err := f.Refresh("rt")
	if err != nil || tok.AccessToken != "a2" || tok.RefreshToken != "r2" {
		t.Fatalf("%+v, %v", tok, err)
	}
	if tok.ExpiresAt.Before(time.Now().Add(59 * time.Minute)) {
		t.Fatalf("срок %v", tok.ExpiresAt)
	}
}

func TestRefreshErrorsClassified(t *testing.T) {
	cases := []struct {
		status       int
		temporary    bool
		invalidGrant bool
	}{
		{400, false, true},
		{401, false, true},
		{403, false, false},
		{429, true, false},
		{500, true, false},
		{503, true, false},
	}
	for _, c := range cases {
		f := refreshServer(t, c.status, `{"status":0,"message":"Invalid refresh token"}`)
		_, err := f.Refresh("rt")
		if err == nil {
			t.Fatalf("%d: ожидали ошибку", c.status)
		}
		tmp, ok1 := err.(temporary)
		ig, ok2 := err.(invalidGrant)
		if !ok1 || !ok2 || tmp.Temporary() != c.temporary || ig.InvalidGrant() != c.invalidGrant {
			t.Errorf("%d: %T %v", c.status, err, err)
		}
		if s, ok := err.(interface{ HTTPStatus() int }); !ok || s.HTTPStatus() != c.status {
			t.Errorf("%d: HTTPStatus", c.status)
		}
	}
}

func TestRefreshNetworkErrorIsTemporary(t *testing.T) {
	f := refreshServer(t, 200, "")
	f.TokenURL = "http://127.0.0.1:1" // никто не слушает

	_, err := f.Refresh("rt")
	tmp, ok := err.(temporary)
	if !ok || !tmp.Temporary() {
		t.Fatalf("сетевая ошибка: %T %v", err, err)
	}
	if ig, ok := err.(invalidGrant); ok && ig.InvalidGrant() {
		t.Fatal("сетевая ошибка — не отзыв токена")
	}
}

func TestRefreshGarbageIsFinal(t *testing.T) {
	f := refreshServer(t, 200, "<html>")
	_, err := f.Refresh("rt")
	if err == nil {
		t.Fatal("ожидали ошибку разбора")
	}
	if tmp, ok := err.(temporary); ok && tmp.Temporary() {
		t.Fatal("нечитаемый успешный ответ не временный: refresh token мог быть израсходован")
	}
}
