package domain

import (
	"net/url"
	"strings"
	"time"
)

// DeviceCode — то, что пользователь должен увидеть при входе через Device
// Code Flow: адрес страницы подтверждения, код и срок его действия.
type DeviceCode struct {
	UserCode string
	// VerificationURI — адрес страницы подтверждения в том виде, в каком
	// его прислал Twitch (может уже содержать код).
	VerificationURI string
	// ExpiresAt — когда код перестанет действовать (нулевое — срок
	// неизвестен).
	ExpiresAt time.Time
}

// MinutesLeft — сколько целых минут код ещё действует на момент now,
// с округлением вверх: "ещё 1 мин." до последней секунды. 0 — истёк;
// -1 — срок неизвестен.
func (d DeviceCode) MinutesLeft(now time.Time) int {
	if d.ExpiresAt.IsZero() {
		return -1
	}
	left := d.ExpiresAt.Sub(now)
	if left <= 0 {
		return 0
	}
	return int((left + time.Minute - 1) / time.Minute)
}

// ShortVerificationURI — адрес страницы подтверждения для показа текстом:
// без схемы, "www." и параметров ("twitch.tv/activate"). Код вводится
// вручную, поэтому параметр с кодом не нужен. Неразборчивый адрес
// возвращается как есть.
func (d DeviceCode) ShortVerificationURI() string {
	u, err := url.Parse(d.VerificationURI)
	if err != nil || u.Host == "" {
		return d.VerificationURI
	}
	host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	return host + strings.TrimSuffix(u.EscapedPath(), "/")
}
