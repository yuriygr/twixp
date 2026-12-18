package domain

import (
	"testing"
	"time"
)

func TestAccountAgeText(t *testing.T) {
	msk := time.FixedZone("MSK", 3*60*60)
	at := func(y int, m time.Month, d, h, min int, loc *time.Location) time.Time {
		return time.Date(y, m, d, h, min, 0, 0, loc)
	}

	cases := []struct {
		name         string
		created, now time.Time
		want         string
	}{
		{"дата неизвестна", time.Time{}, at(2026, 1, 1, 0, 0, msk), ""},
		{"меньше года", at(2026, 3, 1, 12, 0, time.UTC), at(2026, 12, 18, 12, 0, msk), "На Twitch с 01.03.2026 (меньше года)"},
		{"годовщина ещё не наступила", at(2016, 12, 19, 12, 0, time.UTC), at(2026, 12, 18, 12, 0, msk), "На Twitch с 19.12.2016 (9 лет)"},
		{"годовщина сегодня", at(2016, 12, 18, 12, 0, time.UTC), at(2026, 12, 18, 12, 0, msk), "На Twitch с 18.12.2016 (10 лет)"},
		{"21 год", at(2005, 1, 1, 12, 0, time.UTC), at(2026, 6, 1, 12, 0, msk), "На Twitch с 01.01.2005 (21 год)"},
		{"2 года", at(2024, 1, 1, 12, 0, time.UTC), at(2026, 6, 1, 12, 0, msk), "На Twitch с 01.01.2024 (2 года)"},
		// 31.12 21:30 UTC — это 01.01 00:30 по Москве: и дата, и годовщина
		// считаются в поясе now.
		{"местное время", at(2016, 12, 31, 21, 30, time.UTC), at(2026, 12, 31, 23, 0, msk), "На Twitch с 01.01.2017 (9 лет)"},
		{"29.02 — 28.02 невисокосного ещё не год", at(2024, 2, 29, 12, 0, msk), at(2025, 2, 28, 12, 0, msk), "На Twitch с 29.02.2024 (меньше года)"},
		{"29.02 — 01.03 невисокосного уже год", at(2024, 2, 29, 12, 0, msk), at(2025, 3, 1, 12, 0, msk), "На Twitch с 29.02.2024 (1 год)"},
		{"29.02 — 29.02 следующего високосного", at(2024, 2, 29, 12, 0, msk), at(2028, 2, 29, 12, 0, msk), "На Twitch с 29.02.2024 (4 года)"},
	}
	for _, c := range cases {
		if got := AccountAgeText(c.created, c.now); got != c.want {
			t.Errorf("%s: %q, ожидали %q", c.name, got, c.want)
		}
	}
}

func TestBroadcasterLabelAndBadgeTitle(t *testing.T) {
	if (UserProfile{BroadcasterType: "partner"}).BroadcasterLabel() != "Партнёр Twitch" ||
		(UserProfile{BroadcasterType: "affiliate"}).BroadcasterLabel() != "Аффилиат Twitch" ||
		(UserProfile{BroadcasterType: "что-то"}).BroadcasterLabel() != "" {
		t.Fatal("BroadcasterLabel")
	}
	if BadgeTitle("moderator") != "Модератор" || BadgeTitle("unknown-set") != "unknown-set" {
		t.Fatal("BadgeTitle")
	}
}
