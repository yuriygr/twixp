//go:build windows
// +build windows

package ui

import "time"

// Чистая логика чата (прокрутка, масштаб под DPI, паузы между повторами
// загрузок) — без walk и win32, чтобы её можно было проверить тестами.

// scrollState — позиция прокрутки истории и "прилипание к низу".
//
// pinned меняют только действия пользователя со скроллом (setTop, wheel)
// и подстройка после изменения геометрии (follow), когда позиция и так
// оказалась внизу. Пока pinned, любое изменение высоты контента или окна
// держит позицию в самом низу; иначе позиция только ограничивается
// диапазоном.
type scrollState struct {
	top    int
	pinned bool
	// wheelAcc — недокрученный остаток колеса в единицах "пиксели × 120":
	// мыши с плавным колесом (и KatMouse) шлют delta меньше 120, и без
	// накопления такие щелчки терялись бы целиком.
	wheelAcc int
}

func newScrollState() scrollState { return scrollState{pinned: true} }

func clampInt(v, lo, hi int) int {
	if v > hi {
		v = hi
	}
	if v < lo {
		v = lo
	}
	return v
}

// setTop — прокрутка пользователем (скроллбар, клик по плашке):
// прилипание включается, только если долистали до низа.
func (s *scrollState) setTop(top, max int) {
	if max < 0 {
		max = 0
	}
	s.top = clampInt(top, 0, max)
	s.pinned = s.top >= max
}

// wheel прокручивает на delta (WM_MOUSEWHEEL, 120 на щелчок) при шаге
// notchPx пикселей на полный щелчок.
func (s *scrollState) wheel(delta, notchPx, max int) {
	s.wheelAcc += delta * notchPx
	px := s.wheelAcc / 120
	s.wheelAcc -= px * 120
	if px == 0 {
		return
	}
	s.setTop(s.top-px, max)
}

// follow подстраивает позицию после изменения геометрии (новое
// сообщение, пересчёт раскладки, изменение размера окна): если прилипли —
// в самый низ, иначе только ограничение диапазоном. Если позиция после
// ограничения оказалась внизу, прилипание включается.
func (s *scrollState) follow(max int) {
	if max < 0 {
		max = 0
	}
	if s.pinned || s.top >= max {
		s.top = max
		s.pinned = true
		return
	}
	if s.top < 0 {
		s.top = 0
	}
}

// trimFront учитывает удаление removedHeight пикселей истории сверху: при
// чтении истории видимый текст не должен прыгнуть на эту высоту.
func (s *scrollState) trimFront(removedHeight, max int) {
	if !s.pinned {
		s.top -= removedHeight
	}
	s.follow(max)
}

// scaleForDPI переводит px из 96 DPI в dpi с округлением; ненулевой размер
// не превращается в ноль.
func scaleForDPI(px, dpi int) int {
	if dpi <= 0 {
		dpi = 96
	}
	v := (px*dpi + 48) / 96
	if v == 0 && px > 0 {
		v = 1
	}
	return v
}

// wheelNotchPx — сколько пикселей прокручивает один щелчок колеса:
// linesPerNotch строк высотой lineHeight; linesPerNotch < 0 — "на страницу"
// (WHEEL_PAGESCROLL), тогда pageHeight.
func wheelNotchPx(linesPerNotch, lineHeight, pageHeight int) int {
	if linesPerNotch < 0 {
		if pageHeight > 0 {
			return pageHeight
		}
		return lineHeight
	}
	return linesPerNotch * lineHeight
}

// fetchFailure — неудачная загрузка: следующая попытка не раньше retryAt,
// пауза между попытками удваивается до badgeRetryMax.
type fetchFailure struct {
	retryAt time.Time
	delay   time.Duration
}

const (
	badgeRetryMin = 30 * time.Second
	badgeRetryMax = 10 * time.Minute
)

// nextFailure — состояние после очередной неудачи.
func nextFailure(prev fetchFailure, now time.Time) fetchFailure {
	delay := prev.delay * 2
	if delay < badgeRetryMin {
		delay = badgeRetryMin
	}
	if delay > badgeRetryMax {
		delay = badgeRetryMax
	}
	return fetchFailure{retryAt: now.Add(delay), delay: delay}
}
