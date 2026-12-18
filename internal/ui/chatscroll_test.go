//go:build windows
// +build windows

package ui

import (
	"testing"
	"time"
)

func TestScrollPinnedFollowsGrowth(t *testing.T) {
	s := newScrollState()
	s.follow(100)
	if s.top != 100 || !s.pinned {
		t.Fatalf("после follow(100): top=%d pinned=%v", s.top, s.pinned)
	}
	// Окно стало ниже, контент вырос (баннер ответа, плашка режимов):
	// прилипание не должно потеряться.
	s.follow(160)
	if s.top != 160 || !s.pinned {
		t.Fatalf("после роста max: top=%d pinned=%v", s.top, s.pinned)
	}
}

func TestScrollReadingHistoryKeepsPosition(t *testing.T) {
	s := newScrollState()
	s.follow(500)
	s.setTop(200, 500)
	if s.pinned {
		t.Fatal("пролистали вверх — прилипание должно выключиться")
	}
	s.follow(700)
	if s.top != 200 || s.pinned {
		t.Fatalf("новое сообщение при чтении истории: top=%d pinned=%v", s.top, s.pinned)
	}
	// Контент сжался ниже позиции — прижались к низу и прилипли.
	s.follow(150)
	if s.top != 150 || !s.pinned {
		t.Fatalf("после сжатия: top=%d pinned=%v", s.top, s.pinned)
	}
}

func TestScrollSetTopClampsAndPins(t *testing.T) {
	s := newScrollState()
	s.setTop(-10, 300)
	if s.top != 0 || s.pinned {
		t.Fatalf("top=%d pinned=%v", s.top, s.pinned)
	}
	s.setTop(1000, 300)
	if s.top != 300 || !s.pinned {
		t.Fatalf("top=%d pinned=%v", s.top, s.pinned)
	}
}

func TestScrollTrimFront(t *testing.T) {
	s := newScrollState()
	s.setTop(400, 1000)
	s.trimFront(150, 850)
	if s.top != 250 || s.pinned {
		t.Fatalf("при чтении истории позиция должна сдвинуться на высоту удалённого: top=%d", s.top)
	}

	p := newScrollState()
	p.follow(1000)
	p.trimFront(150, 850)
	if p.top != 850 || !p.pinned {
		t.Fatalf("прилипший чат остаётся внизу: top=%d pinned=%v", p.top, p.pinned)
	}

	// Удалили больше, чем было выше видимой области.
	q := newScrollState()
	q.setTop(100, 1000)
	q.trimFront(300, 700)
	if q.top != 0 {
		t.Fatalf("top=%d", q.top)
	}
}

func TestScrollWheelAccumulatesFractions(t *testing.T) {
	s := newScrollState()
	s.follow(1000)
	// Шаг 39 пикселей на щелчок (3 строки по 13), плавное колесо по 30
	// единиц: 4 таких события — ровно один щелчок, остатки не теряются.
	for i := 0; i < 4; i++ {
		s.wheel(30, 39, 1000)
	}
	if s.top != 1000-39 {
		t.Fatalf("top=%d, ожидалось %d", s.top, 1000-39)
	}
	if s.pinned {
		t.Fatal("прокрутили вверх — прилипание должно выключиться")
	}
	s.wheel(-120, 39, 1000)
	if s.top != 1000 || !s.pinned {
		t.Fatalf("вниз до конца: top=%d pinned=%v", s.top, s.pinned)
	}
}

func TestScaleForDPI(t *testing.T) {
	cases := []struct{ px, dpi, want int }{
		{14, 96, 14},
		{14, 120, 18},
		{2, 120, 3},
		{1, 72, 1},
		{0, 120, 0},
		{10, 0, 10},
	}
	for _, c := range cases {
		if got := scaleForDPI(c.px, c.dpi); got != c.want {
			t.Errorf("scaleForDPI(%d, %d) = %d, want %d", c.px, c.dpi, got, c.want)
		}
	}
}

func TestWheelNotchPx(t *testing.T) {
	if got := wheelNotchPx(3, 13, 400); got != 39 {
		t.Fatalf("got %d", got)
	}
	if got := wheelNotchPx(-1, 13, 400); got != 400 {
		t.Fatalf("page scroll: got %d", got)
	}
}

func TestNextFailureBackoff(t *testing.T) {
	now := time.Unix(1000, 0)
	f := nextFailure(fetchFailure{}, now)
	if f.delay != badgeRetryMin || !f.retryAt.Equal(now.Add(badgeRetryMin)) {
		t.Fatalf("первая неудача: %+v", f)
	}
	f = nextFailure(f, now)
	if f.delay != 2*badgeRetryMin {
		t.Fatalf("вторая неудача: delay=%v", f.delay)
	}
	for i := 0; i < 20; i++ {
		f = nextFailure(f, now)
	}
	if f.delay != badgeRetryMax {
		t.Fatalf("потолок: delay=%v", f.delay)
	}
}
