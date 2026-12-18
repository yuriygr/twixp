package domain

import (
	"testing"
	"time"
)

func TestPluralRu(t *testing.T) {
	cases := map[int]string{
		0: "лет", 1: "год", 2: "года", 4: "года", 5: "лет", 11: "лет", 12: "лет",
		14: "лет", 21: "год", 22: "года", 25: "лет", 101: "год", 111: "лет", 112: "лет",
	}
	for n, want := range cases {
		if got := pluralRu(n, "год", "года", "лет"); got != want {
			t.Errorf("pluralRu(%d) = %q, ожидали %q", n, got, want)
		}
	}
}

func TestStreamInfoDetails(t *testing.T) {
	now := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)

	if got := (StreamInfo{}).Details(now); got != "Сейчас не в эфире" {
		t.Fatalf("не в эфире: %q", got)
	}
	if (StreamInfo{}).StatusText() != "Не в эфире" || (StreamInfo{Live: true}).StatusText() != "В эфире" {
		t.Fatal("StatusText")
	}

	cases := []struct {
		name string
		info StreamInfo
		want string
	}{
		{"всё есть", StreamInfo{Live: true, Game: "Игра", Title: "Название", Viewers: 1234, StartedAt: now.Add(-135 * time.Minute)},
			"Игра\nНазвание\n1,2 тыс. зрителей · идёт 2 ч 15 мин"},
		{"ровно часы", StreamInfo{Live: true, Viewers: 1, StartedAt: now.Add(-2 * time.Hour)}, "1 зритель · идёт 2 ч"},
		{"минуты", StreamInfo{Live: true, Viewers: 3, StartedAt: now.Add(-15 * time.Minute)}, "3 зрителя · идёт 15 мин"},
		{"только что", StreamInfo{Live: true, Viewers: 11, StartedAt: now.Add(-10 * time.Second)}, "11 зрителей · идёт меньше минуты"},
		{"старт в будущем", StreamInfo{Live: true, Viewers: 0, StartedAt: now.Add(time.Minute)}, "0 зрителей"},
		{"старт неизвестен", StreamInfo{Live: true, Viewers: 2000000}, "2 млн зрителей"},
	}
	for _, c := range cases {
		if got := c.info.Details(now); got != c.want {
			t.Errorf("%s: %q, ожидали %q", c.name, got, c.want)
		}
	}
}

// withLocal подменяет time.Local на время теста. Тесты пакета не
// параллельные, поэтому это безопасно.
func withLocal(t *testing.T, loc *time.Location) {
	t.Helper()
	old := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = old })
}

func TestFollowStatusTextUsesLocalTime(t *testing.T) {
	withLocal(t, time.FixedZone("MSK", 3*60*60))

	if got := (FollowStatus{}).Text(); got != "Вы не подписаны" {
		t.Fatalf("не подписан: %q", got)
	}
	if got := (FollowStatus{Following: true}).Text(); got != "Вы подписаны" {
		t.Fatalf("без даты: %q", got)
	}
	// 31.12 21:30 UTC — это уже 01.01 по Москве.
	since := time.Date(2025, 12, 31, 21, 30, 0, 0, time.UTC)
	if got, want := (FollowStatus{Following: true, Since: since}).Text(), "Вы подписаны с 01.01.2026"; got != want {
		t.Fatalf("%q, ожидали %q", got, want)
	}
}
