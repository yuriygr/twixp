package domain

import (
	"testing"
	"time"
)

func TestDeviceCodeMinutesLeft(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		left time.Duration
		want int
	}{
		{30 * time.Minute, 30},
		{29*time.Minute + time.Second, 30},
		{time.Second, 1},
		{time.Minute, 1},
		{0, 0},
		{-time.Minute, 0},
	}
	for _, c := range cases {
		d := DeviceCode{ExpiresAt: now.Add(c.left)}
		if got := d.MinutesLeft(now); got != c.want {
			t.Errorf("осталось %v: %d мин., ожидалось %d", c.left, got, c.want)
		}
	}
	if got := (DeviceCode{}).MinutesLeft(now); got != -1 {
		t.Errorf("без срока: %d, ожидалось -1", got)
	}
}

func TestDeviceCodeShortVerificationURI(t *testing.T) {
	cases := map[string]string{
		"https://www.twitch.tv/activate?device-code=NVSRGPMP": "twitch.tv/activate",
		"https://www.twitch.tv/activate":                      "twitch.tv/activate",
		"https://WWW.Twitch.tv/activate/":                     "twitch.tv/activate",
		"https://id.twitch.tv/device":                         "id.twitch.tv/device",
		"не адрес":                                            "не адрес",
		"":                                                    "",
	}
	for uri, want := range cases {
		if got := (DeviceCode{VerificationURI: uri}).ShortVerificationURI(); got != want {
			t.Errorf("%q: %q, ожидалось %q", uri, got, want)
		}
	}
}
