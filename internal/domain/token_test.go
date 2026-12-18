package domain

import (
	"testing"
	"time"
)

func TestTokenExpired(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name    string
		expires time.Time
		want    bool
	}{
		{"срок неизвестен", time.Time{}, false},
		{"далеко до срока", now.Add(time.Hour), false},
		{"чуть больше запаса", now.Add(TokenExpiryMargin + time.Second), false},
		{"ровно на границе запаса", now.Add(TokenExpiryMargin), true},
		{"внутри запаса", now.Add(TokenExpiryMargin - time.Second), true},
		{"уже истёк", now.Add(-time.Second), true},
	}
	for _, c := range cases {
		tok := Token{AccessToken: "a", ExpiresAt: c.expires}
		if got := tok.expiredAt(now); got != c.want {
			t.Errorf("%s: Expired = %v, ожидали %v", c.name, got, c.want)
		}
	}
}

func TestTokenExpiredUsesClock(t *testing.T) {
	if (Token{ExpiresAt: time.Now().Add(30 * time.Second)}).Expired() != true {
		t.Fatal("токен, истекающий через 30 с, должен считаться истёкшим")
	}
	if (Token{ExpiresAt: time.Now().Add(time.Hour)}).Expired() {
		t.Fatal("токен на час вперёд не истёк")
	}
}
