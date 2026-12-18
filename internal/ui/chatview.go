//go:build windows
// +build windows

package ui

import (
	"fmt"
	"syscall"
	"time"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"

	"twixp/internal/domain"
)

// chatLine — одна строка истории в виде, нужном для отрисовки и для
// действий контекстного меню. Цвет ника, текст времени и признак
// упоминания уже посчитаны в chatPane; иконки бейджей chatView получает
// при отрисовке через resolveBadge, поэтому строки подхватывают иконку,
// догрузившуюся позже.
type chatLine struct {
	Time time.Time
	// TimeText — Time в формате formatTimestamp. Считается один раз при
	// создании строки, а не на каждую отрисовку.
	TimeText string
	Author   string
	// AuthorID/AuthorLogin — для окна "Профиль пользователя" (по ID
	// запрашивается профиль, по логину строится ссылка на канал). У
	// системных уведомлений пусты.
	AuthorID    string
	AuthorLogin string
	MessageID   string // ID сообщения в Twitch — нужен для reply_parent_message_id
	Color       walk.Color
	Text        string
	// Badges — бейджи автора на момент отправки, в порядке Twitch.
	Badges []domain.Badge
	// ReplyTo — родительское сообщение, если это ответ. Text уже без
	// ведущего "@Автор" (см. domain.StripReplyMentionPrefix).
	ReplyTo *domain.ReplyTo
	// Mentioned — сообщение упоминает текущего пользователя: бледно-красный
	// фон и полоса слева.
	Mentioned bool
	// Redemption — сообщение отправлено за баллы канала: лиловая полоса
	// слева и строка с названием действия сверху (вместо баннера ответа,
	// см. bannerTextFor).
	Redemption domain.PointsRedemption
	// SystemMessage — если не пусто, строка — системное уведомление
	// (подписка, рейд и т.п.): серый курсив без ника и бейджей; Text тогда —
	// необязательный комментарий пользователя отдельным абзацем.
	SystemMessage string
	// Deleted — сообщение удалено модератором: ник и текст серые, остальное
	// без изменений.
	Deleted bool
}

// Цвета — константы, а не walk.RGB(...), чтобы кэшированные в attach кисти
// гарантированно соответствовали им: R | G<<8 | B<<16, как в walk.RGB.
const (
	timestampColor   walk.Color = 128 | 128<<8 | 128<<16
	defaultTextColor walk.Color = 0 | 0<<8 | 0<<16
	// mentionBgColor — бледный фон под чёрным текстом строки с упоминанием.
	mentionBgColor     walk.Color = 255 | 232<<8 | 232<<16
	mentionBorderColor walk.Color = 255 | 125<<8 | 125<<16
	// highlightBorderColor — полоса слева у сообщений за баллы канала
	// (оттенок "Highlight My Message" из веба Twitch).
	highlightBorderColor walk.Color = 145 | 71<<8 | 255<<16
	systemMessageColor              = timestampColor
	// Плашка "↓ N новых".
	unreadIndicatorColor     walk.Color = 60 | 120<<8 | 220<<16
	unreadIndicatorTextColor walk.Color = 255 | 255<<8 | 255<<16
)

// Размеры для 96 DPI; в пиксели экрана их переводит newChatMetrics.
const (
	chatPadX    = 4
	chatPadY    = 2
	chatLineGap = 2
	// badgeIconSize — сторона иконки бейджа в чате. Helix отдаёт 18×18;
	// иконка уменьшается до этого размера один раз при загрузке (см.
	// chatPane.ensureBadgeIcon), чтобы не выпирать из строки обычного
	// 8–10pt шрифта.
	badgeIconSize = 14
	badgeGap      = 2
	// replyLineGap — зазор между баннером ("Ответ Автору: ...") и сообщением.
	replyLineGap = 1
	// borderWidth — ширина полосы слева у упоминаний и сообщений за баллы.
	borderWidth = 2
	// minTextWidth — колонка текста не уже этого даже в очень узком окне.
	minTextWidth = 40

	pillPadX   = 10
	pillPadY   = 5
	pillMargin = 10

	// defaultChatFontPt — размер шрифта чата при FontSize == 0.
	defaultChatFontPt = 8
)

// spiGetWheelScrollLines — SPI_GETWHEELSCROLLLINES (нет в пиненном lxn/win).
const spiGetWheelScrollLines = 0x0068

// chatMetrics — пиксельные размеры раскладки под текущий DPI.
type chatMetrics struct {
	padX, padY, lineGap int
	badge, badgeGap     int
	replyGap, border    int
	minText             int
	pillPadX, pillPadY  int
	pillMargin          int
}

func newChatMetrics() chatMetrics {
	return chatMetrics{
		padX:       dpiScale(chatPadX),
		padY:       dpiScale(chatPadY),
		lineGap:    dpiScale(chatLineGap),
		badge:      chatBadgePx(),
		badgeGap:   dpiScale(badgeGap),
		replyGap:   dpiScale(replyLineGap),
		border:     dpiScale(borderWidth),
		minText:    dpiScale(minTextWidth),
		pillPadX:   dpiScale(pillPadX),
		pillPadY:   dpiScale(pillPadY),
		pillMargin: dpiScale(pillMargin),
	}
}

// chatBadgePx — сторона иконки бейджа в чате в пикселях экрана.
func chatBadgePx() int { return dpiScale(badgeIconSize) }

// chatView — свой виджет истории чата поверх walk.CustomWidget: время
// серым, ник цветом, текст с переносом по словам через DrawTextEx.
//
// Прокрутка — колесо и нативный вертикальный скроллбар (WS_VSCROLL,
// WM_VSCROLL ловится сабклассом окна, см. subclassWndProc). Выделения и
// копирования произвольного текста нет.
//
// Геометрия каждой строки считается один раз (layoutLine) при её
// появлении и заново только при смене ширины или параметров, влияющих на
// раскладку (шрифт, время, бейджи); paint только читает кэш.
type chatView struct {
	widget      *walk.CustomWidget
	origWndProc uintptr

	measure *textMeasurer
	metrics chatMetrics
	// lineHeight — высота строки основного шрифта: шаг стрелок скроллбара
	// и колеса.
	lineHeight int

	// Кисти создаются один раз в attach; nil — создать не удалось, тогда
	// соответствующая подсветка просто не рисуется.
	bgBrush              walk.Brush
	mentionBrush         walk.Brush
	mentionBorderBrush   walk.Brush
	highlightBorderBrush walk.Brush
	unreadBrush          walk.Brush

	// unreadCount — сколько сообщений пришло, пока пользователь читает
	// историю выше; 0 — плашки нет. unreadText/unreadSize — её текст и
	// размер, посчитанные при изменении счётчика (в paint текст не
	// меряется).
	unreadCount int
	unreadText  string
	unreadSize  walk.Size

	lines       []chatLine
	layouts     []lineLayout // геометрия строк при ширине layoutWidth
	totalHeight int
	// layoutWidth — ширина, под которую посчитаны layouts; -1 — не
	// посчитаны.
	layoutWidth int

	scroll scrollState

	// contextLine/hasContext — строка под курсором в момент правого клика
	// (меню показывается позже, по WM_CONTEXTMENU).
	contextLine chatLine
	hasContext  bool

	onReply       func(chatLine)
	onProfile     func(chatLine)
	replyAction   *walk.Action
	profileAction *walk.Action

	// resolveBadge отдаёт уже загруженную иконку бейджа (размером
	// metrics.badge) или nil. Вызывается из paint, сеть не трогает.
	resolveBadge func(domain.Badge) *walk.Bitmap

	// Производные от основного шрифта: replyFont — на 1pt меньше (баннер),
	// systemFont — курсив (уведомления), nickFont — полужирный (ник). nil —
	// создать не удалось, тогда используется основной шрифт.
	replyFont  *walk.Font
	systemFont *walk.Font
	nickFont   *walk.Font

	// Переключатели из domain.Settings. По умолчанию — как в
	// domain.DefaultSettings, чтобы до применения настроек чат выглядел
	// обычно.
	showTimestamps    bool
	showBadges        bool
	highlightMentions bool

	// fontSize — размер шрифта из настроек (0 — по умолчанию). Может прийти
	// раньше, чем появится widget; тогда применяется в attach.
	fontSize int
}

func newChatView(onReply, onProfile func(chatLine), resolveBadge func(domain.Badge) *walk.Bitmap) *chatView {
	return &chatView{
		onReply:           onReply,
		onProfile:         onProfile,
		resolveBadge:      resolveBadge,
		showTimestamps:    true,
		showBadges:        true,
		highlightMentions: true,
		layoutWidth:       -1,
		scroll:            newScrollState(),
		metrics:           newChatMetrics(),
	}
}

// attach довключает поведение после того, как declarative-дерево создало
// сам CustomWidget (см. page_chat.go).
func (v *chatView) attach(widget *walk.CustomWidget) {
	v.widget = widget
	v.measure = newTextMeasurer()

	if bg, err := walk.NewSystemColorBrush(walk.SysColorWindow); err == nil {
		widget.SetBackground(bg)
		v.bgBrush = bg
	}
	v.mentionBrush = solidBrush(mentionBgColor)
	v.mentionBorderBrush = solidBrush(mentionBorderColor)
	v.highlightBorderBrush = solidBrush(highlightBorderColor)
	v.unreadBrush = solidBrush(unreadIndicatorColor)

	if v.fontSize > 0 {
		v.applyFontSize()
	} else {
		v.updateFonts(widget.Font())
	}

	// Нативная утопленная рамка (WS_EX_CLIENTEDGE), как у LineEdit:
	// CustomWidget в walk не даёт задать расширенный стиль при создании.
	// SWP_FRAMECHANGED пересчитывает клиентскую область под рамку.
	exStyle := win.GetWindowLong(widget.Handle(), win.GWL_EXSTYLE)
	exStyle |= win.WS_EX_CLIENTEDGE
	win.SetWindowLong(widget.Handle(), win.GWL_EXSTYLE, exStyle)
	win.SetWindowPos(widget.Handle(), 0, 0, 0, 0, 0,
		win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOZORDER|win.SWP_FRAMECHANGED)
	v.recomputeLayout()

	widget.SizeChanged().Attach(v.onResized)
	widget.MouseDown().Attach(v.onMouseDown)
	widget.Disposing().Attach(v.dispose)

	// Сабкласс ради WM_VSCROLL и WM_MOUSEWHEEL (см. subclassWndProc).
	v.origWndProc = win.SetWindowLongPtr(widget.Handle(), win.GWLP_WNDPROC,
		syscall.NewCallback(v.subclassWndProc))
	v.updateScrollBar()

	if menu, err := walk.NewMenu(); err == nil {
		reply := walk.NewAction()
		_ = reply.SetText("Ответить")
		reply.Triggered().Attach(func() {
			if v.hasContext && v.onReply != nil && canReply(v.contextLine) {
				v.onReply(v.contextLine)
			}
		})
		_ = menu.Actions().Add(reply)
		v.replyAction = reply

		profile := walk.NewAction()
		_ = profile.SetText("Профиль пользователя")
		profile.Triggered().Attach(func() {
			if v.hasContext && v.onProfile != nil && canShowProfile(v.contextLine) {
				v.onProfile(v.contextLine)
			}
		})
		_ = menu.Actions().Add(profile)
		v.profileAction = profile

		copyMsg := walk.NewAction()
		_ = copyMsg.SetText("Скопировать сообщение")
		copyMsg.Triggered().Attach(func() {
			if !v.hasContext {
				return
			}
			// У системных уведомлений основной текст — в SystemMessage.
			text := v.contextLine.Text
			if text == "" {
				text = v.contextLine.SystemMessage
			}
			// Clear делает окно владельцем буфера: без него SetText дописал
			// бы текст к чужим форматам.
			if clip := walk.Clipboard(); clip.Clear() == nil {
				_ = clip.SetText(text)
			}
		})
		_ = menu.Actions().Add(copyMsg)

		widget.SetContextMenu(menu)
	}
}

func solidBrush(c walk.Color) walk.Brush {
	if brush, err := walk.NewSolidColorBrush(c); err == nil {
		return brush
	}
	return nil
}

// dispose освобождает свои GDI-объекты при уничтожении виджета.
func (v *chatView) dispose() {
	if v.measure != nil {
		v.measure.dispose()
	}
	for _, b := range []walk.Brush{v.mentionBrush, v.mentionBorderBrush, v.highlightBorderBrush, v.unreadBrush} {
		if b != nil {
			b.Dispose()
		}
	}
	v.mentionBrush, v.mentionBorderBrush, v.highlightBorderBrush, v.unreadBrush = nil, nil, nil, nil
}

// onMouseDown: левая кнопка по плашке "↓ N новых" — прокрутить в конец;
// правая — запомнить строку под курсором до показа контекстного меню и
// включить/выключить пункты под неё.
func (v *chatView) onMouseDown(x, y int, button walk.MouseButton) {
	if button == walk.LeftButton {
		if r := v.unreadPillRect(); r.Width > 0 && x >= r.X && x < r.X+r.Width && y >= r.Y && y < r.Y+r.Height {
			v.scrollTo(v.maxScrollTop())
		}
		return
	}

	if button != walk.RightButton {
		return
	}

	line, ok := v.lineAt(y)
	v.contextLine = line
	v.hasContext = ok

	if v.replyAction != nil {
		_ = v.replyAction.SetEnabled(ok && canReply(line))
	}
	if v.profileAction != nil {
		_ = v.profileAction.SetEnabled(ok && canShowProfile(line))
	}
}

// canShowProfile — есть ли у строки автор, чей профиль можно открыть.
func canShowProfile(line chatLine) bool {
	return line.SystemMessage == "" && line.AuthorID != ""
}

// canReply — можно ли ответить на строку: на системные уведомления Twitch
// ответ не примет.
func canReply(line chatLine) bool {
	return line.SystemMessage == "" && line.MessageID != ""
}

// visualRow — блок одного сообщения в координатах виджета: индекс в
// lines/layouts и вертикальный диапазон [y, y+h).
type visualRow struct {
	index int
	y, h  int
}

// forEachRow — единственное место с арифметикой "Y строки от прокрутки";
// им пользуются и paint, и lineAt. fn возвращает false, чтобы остановиться.
func (v *chatView) forEachRow(fn func(row visualRow) bool) {
	y := v.metrics.padY - v.scroll.top
	for i, layout := range v.layouts {
		h := layout.height + v.metrics.lineGap
		if !fn(visualRow{index: i, y: y, h: h}) {
			return
		}
		y += h
	}
}

// lineAt находит сообщение, чей блок содержит точку y.
func (v *chatView) lineAt(y int) (chatLine, bool) {
	var found chatLine
	ok := false

	v.forEachRow(func(row visualRow) bool {
		if y >= row.y && y < row.y+row.h {
			found = v.lines[row.index]
			ok = true
			return false
		}
		return true
	})

	return found, ok
}

// setLines заменяет историю целиком (переключение канала, закрытие) и
// прокручивает в конец: прежняя позиция относилась к другому содержимому.
func (v *chatView) setLines(lines []chatLine) {
	v.lines = make([]chatLine, len(lines))
	copy(v.lines, lines)
	for i := range v.lines {
		fillTimeText(&v.lines[i])
	}
	v.unreadCount = 0
	v.scroll = newScrollState()
	if v.widget == nil {
		return
	}
	v.recomputeLayout()
	v.reflow()
}

// appendLine добавляет одно сообщение без пересчёта остальных. Если чат
// прилип к низу — остаётся внизу; если пользователь читает историю выше —
// позиция не меняется, растёт счётчик плашки "↓ N новых".
func (v *chatView) appendLine(line chatLine) {
	fillTimeText(&line)
	layout := v.layoutLine(line, v.layoutWidth)

	v.lines = append(v.lines, line)
	v.layouts = append(v.layouts, layout)
	v.totalHeight += layout.height + v.metrics.lineGap

	if v.scroll.pinned {
		v.reflow()
		return
	}

	// Новая строка целиком ниже видимой области (иначе чат был бы
	// прилипшим), так что перерисовать нужно только плашку.
	old := v.unreadPillRect()
	v.setUnreadCount(v.unreadCount + 1)
	v.scroll.follow(v.maxScrollTop())
	if v.scroll.pinned {
		v.afterScrollChange()
		return
	}
	v.updateScrollBar()
	v.invalidateRect(old)
	v.invalidateRect(v.unreadPillRect())
}

// trimFront убирает n самых старых строк (обрезка истории). При чтении
// истории позиция сдвигается на их высоту, чтобы текст на экране не
// прыгнул.
func (v *chatView) trimFront(n int) {
	if n <= 0 {
		return
	}
	if n > len(v.lines) {
		n = len(v.lines)
	}
	removed := 0
	for _, l := range v.layouts[:n] {
		removed += l.height + v.metrics.lineGap
	}
	v.lines = v.lines[n:]
	v.layouts = v.layouts[n:]
	v.totalHeight -= removed

	v.scroll.trimFront(removed, v.maxScrollTop())
	v.afterScrollChange()
}

// markDeleted помечает сообщение удалённым и перерисовывает (геометрия не
// меняется, только цвет).
func (v *chatView) markDeleted(messageID string) {
	for i := range v.lines {
		if v.lines[i].MessageID == messageID {
			v.lines[i].Deleted = true
			v.refresh()
			return
		}
	}
}

// refresh перерисовывает видимую область без пересчёта раскладки: место
// под бейджи резервируется заранее, поэтому догрузка иконок и каталогов
// геометрию не меняет.
func (v *chatView) refresh() {
	if v.widget != nil {
		v.widget.Invalidate()
	}
}

func (v *chatView) maxScrollTop() int {
	max := v.totalHeight - v.widget.ClientBounds().Height
	if max < 0 {
		return 0
	}
	return max
}

// recomputeLayout пересчитывает геометрию всех строк под текущую ширину.
func (v *chatView) recomputeLayout() {
	width := v.widget.ClientBounds().Width
	v.layoutWidth = width
	v.layouts = make([]lineLayout, len(v.lines))
	v.totalHeight = 0

	for i, line := range v.lines {
		v.layouts[i] = v.layoutLine(line, width)
		v.totalHeight += v.layouts[i].height + v.metrics.lineGap
	}
}

// relayout — пересчёт раскладки после смены шрифта или переключателей.
func (v *chatView) relayout() {
	if v.widget == nil {
		return
	}
	v.recomputeLayout()
	if v.unreadCount > 0 {
		v.setUnreadCount(v.unreadCount) // размер плашки зависит от шрифта
	}
	v.reflow()
}

// onResized пересчитывает раскладку только при смене ширины: от высоты
// перенос строк не зависит.
func (v *chatView) onResized() {
	if v.widget.ClientBounds().Width != v.layoutWidth {
		v.recomputeLayout()
	}
	v.reflow()
}

// reflow — общий хвост после изменения геометрии: прилипший чат остаётся
// внизу, иначе позиция ограничивается диапазоном.
func (v *chatView) reflow() {
	v.scroll.follow(v.maxScrollTop())
	v.afterScrollChange()
}

// scrollTo — прокрутка по действию пользователя.
func (v *chatView) scrollTo(top int) {
	v.scroll.setTop(top, v.maxScrollTop())
	v.afterScrollChange()
}

// afterScrollChange сбрасывает плашку, если чат снова внизу, обновляет
// скроллбар и перерисовывает.
func (v *chatView) afterScrollChange() {
	if v.scroll.pinned && v.unreadCount > 0 {
		v.setUnreadCount(0)
	}
	v.updateScrollBar()
	v.widget.Invalidate()
}

// setUnreadCount меняет счётчик плашки и пересчитывает её размер.
func (v *chatView) setUnreadCount(n int) {
	v.unreadCount = n
	if n <= 0 || v.measure == nil {
		v.unreadText = ""
		v.unreadSize = walk.Size{}
		return
	}
	v.unreadText = fmt.Sprintf("↓ %d новых", n)
	v.unreadSize = v.measure.measure(v.unreadText, v.widget.Font(), 0, textFlagsSingle)
}

// unreadPillRect — прямоугольник плашки в координатах виджета (она висит
// поверх видимой области и не прокручивается); нулевой, если плашки нет.
func (v *chatView) unreadPillRect() walk.Rectangle {
	if v.unreadCount <= 0 || v.unreadBrush == nil || v.widget == nil {
		return walk.Rectangle{}
	}
	m := v.metrics
	w := v.unreadSize.Width + m.pillPadX*2
	h := v.unreadSize.Height + m.pillPadY*2
	client := v.widget.ClientBounds()
	return walk.Rectangle{X: (client.Width - w) / 2, Y: client.Height - h - m.pillMargin, Width: w, Height: h}
}

func (v *chatView) invalidateRect(r walk.Rectangle) {
	if r.Width <= 0 || r.Height <= 0 {
		return
	}
	rect := win.RECT{Left: int32(r.X), Top: int32(r.Y), Right: int32(r.X + r.Width), Bottom: int32(r.Y + r.Height)}
	win.InvalidateRect(v.widget.Handle(), &rect, false)
}

// updateFonts пересоздаёт шрифты, производные от base, и высоту строки.
func (v *chatView) updateFonts(base *walk.Font) {
	v.replyFont = derivedFont(base, -1, 0)
	v.systemFont = derivedFont(base, 0, walk.FontItalic)
	v.nickFont = derivedFont(base, 0, walk.FontBold)
	if v.measure != nil {
		v.lineHeight = v.measure.lineHeight(base)
	}
	if v.lineHeight <= 0 {
		v.lineHeight = dpiScale(16)
	}
}

// derivedFont — base с размером на sizeDelta pt больше (не меньше 6pt) и
// дополнительным стилем; nil, если создать не удалось.
func derivedFont(base *walk.Font, sizeDelta int, extra walk.FontStyle) *walk.Font {
	size := base.PointSize() + sizeDelta
	if size < 6 {
		size = 6
	}
	font, err := walk.NewFont(base.Family(), size, base.Style()|extra)
	if err != nil {
		return nil
	}
	return font
}

// fontOr — font, если он есть, иначе base.
func fontOr(font, base *walk.Font) *walk.Font {
	if font != nil {
		return font
	}
	return base
}

// setFontSize меняет размер шрифта чата. До появления widget только
// запоминает значение (применится в attach).
func (v *chatView) setFontSize(pt int) {
	if v.fontSize == pt {
		return
	}
	v.fontSize = pt
	if v.widget == nil {
		return
	}
	v.applyFontSize()
	v.relayout()
}

// applyFontSize ставит widget'у шрифт размера fontSize (0 — 8pt, как
// системный по умолчанию) и пересоздаёт производные шрифты.
func (v *chatView) applyFontSize() {
	pt := v.fontSize
	if pt <= 0 {
		pt = defaultChatFontPt
	}

	base := v.widget.Font()
	font, err := walk.NewFont(base.Family(), pt, base.Style())
	if err != nil {
		return
	}

	v.widget.SetFont(font)
	v.updateFonts(font)
}

// setShowTimestamps/setShowBadges меняют раскладку строк (время и бейджи
// занимают место в строке), setHighlightMentions — только заливку.
func (v *chatView) setShowTimestamps(show bool) { v.setLayoutFlag(&v.showTimestamps, show) }
func (v *chatView) setShowBadges(show bool)     { v.setLayoutFlag(&v.showBadges, show) }

func (v *chatView) setLayoutFlag(flag *bool, value bool) {
	if *flag == value {
		return
	}
	*flag = value
	v.relayout()
}

func (v *chatView) setHighlightMentions(highlight bool) {
	if v.highlightMentions == highlight {
		return
	}
	v.highlightMentions = highlight
	v.refresh()
}

// updateScrollBar синхронизирует нативный скроллбар с totalHeight,
// высотой виджета и позицией. Без SIF_DISABLENOSCROLL Windows сама прячет
// скроллбар, когда история помещается целиком.
func (v *chatView) updateScrollBar() {
	var si win.SCROLLINFO
	si.CbSize = uint32(unsafe.Sizeof(si))
	si.FMask = win.SIF_RANGE | win.SIF_PAGE | win.SIF_POS

	if v.totalHeight > 0 {
		si.NMax = int32(v.totalHeight - 1)
	}
	if height := v.widget.ClientBounds().Height; height > 0 {
		si.NPage = uint32(height)
	}
	si.NPos = int32(v.scroll.top)

	win.SetScrollInfo(v.widget.Handle(), win.SB_VERT, &si, true)
}

// subclassWndProc перехватывает у CustomWidget то, что walk не
// обрабатывает:
//   - WM_VSCROLL нативного скроллбара;
//   - WM_MOUSEWHEEL, пришедший прямо этому окну (фокус на чате, Win7+
//     с прокруткой неактивных окон, KatMouse). Сообщение не отдаётся
//     дальше: иначе DefWindowProc поднял бы его к главному окну, и оно
//     прокрутило бы чат второй раз (см. MainWindow.onMouseWheel).
//
// WM_ERASEBKGND гасит сам walk в режиме PaintBuffered (см. page_chat.go).
// Восстанавливать процедуру при уничтожении не нужно: виджет живёт до
// закрытия окна.
func (v *chatView) subclassWndProc(hwnd win.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case win.WM_VSCROLL:
		v.onVScroll(wParam)
		return 0
	case win.WM_MOUSEWHEEL:
		v.wheel(int(int16(win.HIWORD(uint32(wParam)))))
		return 0
	}

	return win.CallWindowProc(v.origWndProc, hwnd, msg, wParam, lParam)
}

// onVScroll — стрелки, клик по треку, перетаскивание ползунка.
func (v *chatView) onVScroll(wParam uintptr) {
	top := v.scroll.top
	page := v.widget.ClientBounds().Height

	switch win.LOWORD(uint32(wParam)) {
	case win.SB_LINEUP:
		top -= v.lineHeight
	case win.SB_LINEDOWN:
		top += v.lineHeight
	case win.SB_PAGEUP:
		top -= page
	case win.SB_PAGEDOWN:
		top += page
	case win.SB_THUMBTRACK, win.SB_THUMBPOSITION:
		// HIWORD(wParam) 16-битный и переполняется на длинной истории;
		// настоящая позиция — через SIF_TRACKPOS (MSDN, WM_VSCROLL).
		var si win.SCROLLINFO
		si.CbSize = uint32(unsafe.Sizeof(si))
		si.FMask = win.SIF_TRACKPOS
		if !win.GetScrollInfo(v.widget.Handle(), win.SB_VERT, &si) {
			return
		}
		top = int(si.NTrackPos)
	case win.SB_TOP:
		top = 0
	case win.SB_BOTTOM:
		top = v.maxScrollTop()
	default:
		return // SB_ENDSCROLL и прочее
	}

	v.scrollTo(top)
}

// onMouseWheel — колесо, пришедшее главному окну (фокус на поле ввода,
// курсор над чатом; см. MainWindow.onMouseWheel). button у walk —
// wParam целиком, delta в старшем слове.
func (v *chatView) onMouseWheel(x, y int, button walk.MouseButton) {
	v.wheel(int(int16(uint32(button) >> 16)))
}

// wheel прокручивает на delta (120 — один щелчок) с шагом из системной
// настройки "строк на щелчок" и высоты строки шрифта; дробные щелчки
// накапливаются.
func (v *chatView) wheel(delta int) {
	if v.widget == nil || delta == 0 {
		return
	}
	notch := wheelNotchPx(wheelScrollLines(), v.lineHeight, v.widget.ClientBounds().Height)
	v.scroll.wheel(delta, notch, v.maxScrollTop())
	v.afterScrollChange()
}

// wheelScrollLines — SPI_GETWHEELSCROLLLINES; -1 — "на страницу".
func wheelScrollLines() int {
	var n uint32
	if !win.SystemParametersInfo(spiGetWheelScrollLines, 0, unsafe.Pointer(&n), 0) {
		return 3
	}
	if n == 0xFFFFFFFF {
		return -1
	}
	return int(n)
}

// lineLayout — геометрия одного сообщения при данной ширине. Y у всех
// прямоугольников — смещение от верха блока строки; paint прибавляет к
// нему позицию блока.
type lineLayout struct {
	ts, nick, text walk.Rectangle
	// badges — по прямоугольнику на каждый line.Badges. Место
	// резервируется, даже если иконка ещё не загрузилась, чтобы раскладка
	// не ёрзала при догрузке. Пусто, если бейджи выключены.
	badges []walk.Rectangle
	// reply — баннер над сообщением (ответ или действие за баллы); Height
	// 0 — баннера нет.
	reply walk.Rectangle
	// userMessage — у системных уведомлений: комментарий пользователя
	// отдельным абзацем под системным текстом; Height 0 — нет.
	userMessage walk.Rectangle
	height      int
}

func (v *chatView) layoutLine(line chatLine, width int) lineLayout {
	if line.SystemMessage != "" {
		return v.layoutSystemMessage(line, width)
	}

	m := v.metrics
	font := v.widget.Font()

	var reply walk.Rectangle
	mainY := 0
	if bannerText, ok := bannerTextFor(line); ok && v.replyFont != nil {
		size := v.measure.measure(bannerText, v.replyFont, 0, textFlagsSingle)
		replyWidth := width - m.padX*2
		if replyWidth < m.minText {
			replyWidth = m.minText
		}
		reply = walk.Rectangle{X: m.padX, Width: replyWidth, Height: size.Height}
		mainY = reply.Height + m.replyGap
	}

	x := m.padX

	var ts walk.Rectangle
	if v.showTimestamps {
		size := v.measure.measure(line.TimeText, font, 0, textFlagsSingle)
		ts = walk.Rectangle{X: x, Y: mainY, Width: size.Width, Height: size.Height}
		x += size.Width + m.padX
	}

	// Бейджи — квадраты фиксированного размера, без измерения текста.
	var badges []walk.Rectangle
	if v.showBadges && len(line.Badges) > 0 {
		badges = make([]walk.Rectangle, len(line.Badges))
		for i := range line.Badges {
			badges[i] = walk.Rectangle{X: x, Y: mainY, Width: m.badge, Height: m.badge}
			x += m.badge + m.badgeGap
		}
	}

	// Ник меряется тем же полужирным шрифтом, каким рисуется.
	nickSize := v.measure.measure(line.Author+":", fontOr(v.nickFont, font), 0, textFlagsSingle)
	nick := walk.Rectangle{X: x, Y: mainY, Width: nickSize.Width, Height: nickSize.Height}
	x += nickSize.Width + m.padX

	textWidth := width - x - m.padX
	if textWidth < m.minText {
		textWidth = m.minText
	}
	textSize := v.measure.measure(line.Text, font, textWidth, textFlagsWrap)
	text := walk.Rectangle{X: x, Y: mainY, Width: textWidth, Height: textSize.Height}

	mainHeight := text.Height
	if ts.Height > mainHeight {
		mainHeight = ts.Height
	}
	if len(badges) > 0 && m.badge > mainHeight {
		mainHeight = m.badge
	}

	// Бейджи центрируются по первой строке текста, а не по всему блоку
	// (иначе у многострочного сообщения они уехали бы вниз от ника).
	firstLine := ts.Height
	if nick.Height > firstLine {
		firstLine = nick.Height
	}
	badgeY := mainY + (firstLine-m.badge)/2
	if badgeY < mainY {
		badgeY = mainY
	}
	for i := range badges {
		badges[i].Y = badgeY
	}

	return lineLayout{ts: ts, badges: badges, nick: nick, text: text, reply: reply, height: mainY + mainHeight}
}

// bannerTextFor — текст строки над сообщением: действие за баллы канала
// (приоритетнее) или "Ответ Автору: ...". ok=false — баннера нет.
func bannerTextFor(line chatLine) (text string, ok bool) {
	if label := line.Redemption.Label(); label != "" {
		return label, true
	}
	if line.ReplyTo != nil {
		return domain.ReplyLineText(line.ReplyTo), true
	}
	return "", false
}

// formatTimestamp — формат времени сообщения (один на раскладку и
// отрисовку).
func formatTimestamp(t time.Time) string {
	return t.Local().Format("15:04:05")
}

// fillTimeText заполняет TimeText, если его не заполнили при создании.
func fillTimeText(line *chatLine) {
	if line.TimeText == "" {
		line.TimeText = formatTimestamp(line.Time)
	}
}

// layoutSystemMessage — раскладка системного уведомления: время (если
// включено) и курсивный текст, под ним необязательный комментарий
// пользователя обычным шрифтом.
func (v *chatView) layoutSystemMessage(line chatLine, width int) lineLayout {
	m := v.metrics
	font := v.widget.Font()
	x := m.padX

	var ts walk.Rectangle
	if v.showTimestamps {
		size := v.measure.measure(line.TimeText, font, 0, textFlagsSingle)
		ts = walk.Rectangle{X: x, Width: size.Width, Height: size.Height}
		x += size.Width + m.padX
	}

	textWidth := width - x - m.padX
	if textWidth < m.minText {
		textWidth = m.minText
	}
	textSize := v.measure.measure(line.SystemMessage, fontOr(v.systemFont, font), textWidth, textFlagsWrap)
	text := walk.Rectangle{X: x, Width: textWidth, Height: textSize.Height}

	height := text.Height
	if ts.Height > height {
		height = ts.Height
	}

	var userMessage walk.Rectangle
	if line.Text != "" {
		size := v.measure.measure(line.Text, font, textWidth, textFlagsWrap)
		userMessage = walk.Rectangle{X: x, Y: height + m.padY, Width: textWidth, Height: size.Height}
		height = userMessage.Y + userMessage.Height
	}

	return lineLayout{ts: ts, text: text, userMessage: userMessage, height: height}
}

// paint рисует видимые строки из кэша раскладки. Текст здесь не меряется
// и ресурсы холста не создаются: в режиме PaintBuffered walk не
// освобождает временный холст, и всё лениво созданное на нём утекало бы
// на каждой отрисовке. updateBounds — грязная область; строки вне неё не
// рисуются. Фон заливается здесь же (WM_ERASEBKGND подавлен walk'ом).
func (v *chatView) paint(canvas *walk.Canvas, updateBounds walk.Rectangle) error {
	if v.bgBrush != nil {
		if err := canvas.FillRectangle(v.bgBrush, updateBounds); err != nil {
			return err
		}
	}

	font := v.widget.Font()
	width := v.widget.ClientBounds().Width
	bottom := updateBounds.Y + updateBounds.Height

	var drawErr error
	v.forEachRow(func(row visualRow) bool {
		if row.y+row.h < updateBounds.Y {
			return true
		}
		if row.y > bottom {
			return false
		}

		line := v.lines[row.index]
		layout := v.layouts[row.index]

		// Подсветка — во всю ширину, но без зазора между сообщениями,
		// чтобы соседние подсвеченные строки не сливались.
		if line.Mentioned && v.mentionBrush != nil && v.highlightMentions {
			bg := walk.Rectangle{X: 0, Y: row.y, Width: width, Height: layout.height}
			if err := canvas.FillRectangle(v.mentionBrush, bg); err != nil {
				drawErr = err
				return false
			}
		}

		if err := v.drawLine(canvas, font, line, layout, row.y); err != nil {
			drawErr = err
			return false
		}
		return true
	})

	if drawErr != nil {
		return drawErr
	}

	return v.drawUnreadIndicator(canvas, font)
}

// drawUnreadIndicator рисует плашку "↓ N новых" поверх видимой области.
func (v *chatView) drawUnreadIndicator(canvas *walk.Canvas, font *walk.Font) error {
	rect := v.unreadPillRect()
	if rect.Width <= 0 {
		return nil
	}

	if err := canvas.FillRectangle(v.unreadBrush, rect); err != nil {
		return err
	}

	m := v.metrics
	textRect := walk.Rectangle{X: rect.X + m.pillPadX, Y: rect.Y + m.pillPadY, Width: v.unreadSize.Width, Height: v.unreadSize.Height}
	return canvas.DrawText(v.unreadText, font, unreadIndicatorTextColor, textRect, drawSingle)
}

func (v *chatView) drawLine(canvas *walk.Canvas, font *walk.Font, line chatLine, layout lineLayout, y int) error {
	at := func(r walk.Rectangle) walk.Rectangle {
		r.Y += y
		return r
	}

	if line.SystemMessage != "" {
		if v.showTimestamps {
			if err := canvas.DrawText(line.TimeText, font, timestampColor, at(layout.ts), drawSingle); err != nil {
				return err
			}
		}

		if err := canvas.DrawText(line.SystemMessage, fontOr(v.systemFont, font), systemMessageColor, at(layout.text), drawWrap); err != nil {
			return err
		}

		if line.Text == "" {
			return nil
		}
		return canvas.DrawText(line.Text, font, defaultTextColor, at(layout.userMessage), drawWrap)
	}

	border := walk.Rectangle{X: 0, Width: v.metrics.border, Height: layout.height}
	if line.Mentioned && v.mentionBorderBrush != nil {
		if err := canvas.FillRectangle(v.mentionBorderBrush, at(border)); err != nil {
			return err
		}
	}
	if line.Redemption != domain.NoRedemption && v.highlightBorderBrush != nil {
		if err := canvas.FillRectangle(v.highlightBorderBrush, at(border)); err != nil {
			return err
		}
	}

	if bannerText, ok := bannerTextFor(line); ok && v.replyFont != nil {
		if err := canvas.DrawText(bannerText, v.replyFont, timestampColor, at(layout.reply), drawSingle); err != nil {
			return err
		}
	}

	if v.showTimestamps {
		if err := canvas.DrawText(line.TimeText, font, timestampColor, at(layout.ts), drawSingle); err != nil {
			return err
		}
	}

	if v.resolveBadge != nil {
		// По layout.badges: при выключенных бейджах он пуст.
		for i := range layout.badges {
			icon := v.resolveBadge(line.Badges[i])
			if icon == nil {
				continue // ещё грузится или нет в каталоге — место остаётся пустым
			}
			r := at(layout.badges[i])
			if err := canvas.DrawImage(icon, walk.Point{X: r.X, Y: r.Y}); err != nil {
				return err
			}
		}
	}

	nickColor := line.Color
	textColor := defaultTextColor
	if line.Deleted {
		nickColor = timestampColor
		textColor = timestampColor
	}
	if err := canvas.DrawText(line.Author+":", fontOr(v.nickFont, font), nickColor, at(layout.nick), drawSingle); err != nil {
		return err
	}

	return canvas.DrawText(line.Text, font, textColor, at(layout.text), drawWrap)
}
