//go:build windows
// +build windows

package ui

import (
	"syscall"
	"unsafe"

	"github.com/lxn/win"

	"twixp/internal/domain"
)

// mentionPopup — всплывающий список подсказок для "@упоминания" в поле
// ввода. Обычный системный LISTBOX (класс "LISTBOX" предопределён
// Windows, регистрировать не нужно), но в виде отдельного WS_POPUP-окна,
// а не walk.ListBox — walk не даёт способа сделать плавающее окно без
// декларативного родителя-контейнера (то же ограничение, из-за
// которого CustomWidget и TableView правятся напрямую через win32, см.
// nativeClientEdge в sidebar.go). Раз это настоящий системный список, а
// не что-то нарисованное вручную — внешний вид нативный для XP сам по
// себе, без единой строчки собственной отрисовки.
//
// Клавиатурный фокус всегда остаётся на LineEdit: попап никогда не
// активируется — ни при показе (SW_SHOWNOACTIVATE), ни при клике
// (WM_MOUSEACTIVATE → MA_NOACTIVATE). Навигация ↑/↓/Enter/Esc
// перехватывается в chatPane.onInputKeyDown и лишь отражается в списке
// через LB_SETCURSEL. Клик мышью обрабатывается в сабклассе на
// WM_LBUTTONDOWN и в LISTBOX не передаётся: тот забрал бы фокус себе, поле
// ввода получило бы WM_KILLFOCUS и закрыло попап раньше, чем выбор
// применится.
type mentionPopup struct {
	hwnd     win.HWND
	origProc uintptr
	owner    win.HWND
	// ownerRect — положение владельца в момент показа: если окно сдвинули,
	// попап закрывается (см. ownerMoved).
	ownerRect win.RECT

	// items — те же самые варианты, что сейчас показаны в LISTBOX, в
	// том же порядке (индекс LISTBOX == индекс здесь). Нужны, чтобы по
	// индексу выбранной строки (LB_GETCURSEL/LB_ITEMFROMPOINT) отдать
	// вызывающему коду не текст, а domain.User целиком — включая Login,
	// который и подставляется в текст сообщения.
	items []domain.User
	// onCommit вызывается с выбранным пользователем — что делать с
	// выбором (вставить "@Логин " в текст, закрыть попап) решает
	// chatPane, сам попап значения имени не придаёт.
	onCommit func(domain.User)
}

// MA_NOACTIVATE — ответ на WM_MOUSEACTIVATE (нет в пиненном lxn/win).
const maNoActivate = 3

// newMentionPopup создаёт (но не показывает) попап, привязанный к owner —
// при сворачивании владельца Windows прячет его сама. font — шрифт поля
// ввода (без WM_SETFONT LISTBOX рисовал бы системным шрифтом); 0 —
// оставить системный.
func newMentionPopup(owner win.HWND, font win.HFONT) *mentionPopup {
	className, err := syscall.UTF16PtrFromString("LISTBOX")
	if err != nil {
		return &mentionPopup{}
	}

	hwnd := win.CreateWindowEx(
		win.WS_EX_TOOLWINDOW, // не отображается в панели задач/Alt+Tab — это подсказка, а не отдельное окно
		className,
		nil,
		win.WS_POPUP|win.WS_BORDER|win.WS_VSCROLL|win.LBS_NOTIFY|win.LBS_NOINTEGRALHEIGHT,
		0, 0, 0, 0,
		owner,
		0,
		win.GetModuleHandle(nil),
		nil,
	)

	p := &mentionPopup{hwnd: hwnd, owner: owner}
	if hwnd != 0 {
		if font != 0 {
			win.SendMessage(hwnd, win.WM_SETFONT, uintptr(font), 0)
		}
		p.origProc = win.SetWindowLongPtr(hwnd, win.GWLP_WNDPROC, syscall.NewCallback(p.wndProc))
	}
	return p
}

// show заполняет список пунктами items и раскрывает попап от верхнего
// края inputHwnd вверх (поле ввода внизу окна); если сверху не хватает
// места на экране — вниз под полем.
//
// items — уже отфильтрованный и отсортированный список (см.
// chatPane.matchChatters), сам попап никакой фильтрации не делает.
func (p *mentionPopup) show(inputHwnd win.HWND, items []domain.User, onCommit func(domain.User)) {
	if p.hwnd == 0 || len(items) == 0 {
		return
	}

	p.items = items
	p.onCommit = onCommit

	win.SendMessage(p.hwnd, win.LB_RESETCONTENT, 0, 0)
	for _, u := range items {
		text := u.DisplayName
		if text == "" {
			text = u.Login
		}
		ptr, err := syscall.UTF16PtrFromString(text)
		if err != nil {
			continue
		}
		win.SendMessage(p.hwnd, win.LB_ADDSTRING, 0, uintptr(unsafe.Pointer(ptr)))
	}
	// Первый пункт выделен сразу — так Enter без единого ↓ уже
	// вставляет верхний (обычно самый релевантный, см. matchChatters)
	// вариант, ровно как в вебе Twitch.
	win.SendMessage(p.hwnd, win.LB_SETCURSEL, 0, 0)

	var inputRect win.RECT
	win.GetWindowRect(inputHwnd, &inputRect)

	rowHeight := int32(win.SendMessage(p.hwnd, win.LB_GETITEMHEIGHT, 0, 0))
	if rowHeight <= 0 {
		rowHeight = int32(dpiScale(18)) // если LB_GETITEMHEIGHT не сработал
	}

	const maxVisibleRows = 8
	visible := len(items)
	if visible > maxVisibleRows {
		visible = maxVisibleRows
	}

	const borderAllowance = 4 // рамка WS_BORDER сверху и снизу — без запаса нижняя строка обрезалась бы
	height := int32(visible)*rowHeight + borderAllowance
	width := inputRect.Right - inputRect.Left

	x := inputRect.Left
	y := inputRect.Top - height
	if y < workAreaTop(inputHwnd) {
		y = inputRect.Bottom
	}

	if p.owner != 0 {
		win.GetWindowRect(p.owner, &p.ownerRect)
	}

	// HWND_TOP, не HWND_TOPMOST — попап должен быть НАД owner'ом (тем и
	// хорош WS_POPUP + owner: сам прячется при сворачивании/деактивации
	// владельца), а не НАД ВСЕМИ окнами системы разом. HWND_TOPMOST
	// клал бы его в общесистемную topmost-полосу — тогда alt-tab на
	// чужое приложение оставлял бы этот попап висеть поверх ЧУЖОГО
	// окна, до следующего показа/скрытия.
	win.SetWindowPos(p.hwnd, win.HWND_TOP, x, y, width, height, win.SWP_NOACTIVATE)
	win.ShowWindow(p.hwnd, win.SW_SHOWNOACTIVATE)
}

// hide прячет попап. Держать его созданным между показами дешевле, чем
// пересоздавать заново на каждое "@" (то же соображение, что и у
// закэшированных кистей/шрифтов в chatview.go) — окно живёт всё время
// работы приложения, отдельного Dispose для него, как и для прочих
// таких кэшей в проекте, не предусмотрено.
func (p *mentionPopup) hide() {
	if p.hwnd == 0 {
		return
	}
	win.ShowWindow(p.hwnd, win.SW_HIDE)
	p.items = nil
	p.onCommit = nil
}

func (p *mentionPopup) visible() bool {
	return p.hwnd != 0 && win.IsWindowVisible(p.hwnd)
}

// move двигает выделение в списке на delta пунктов (±1 для ↑/↓), с
// переносом с последнего пункта на первый и обратно. Само нажатие
// клавиши ловит chatPane.onInputKeyDown — фокус тут ни при чём (см.
// комментарий у mentionPopup), это только отражение в LISTBOX уже
// принятого решения.
func (p *mentionPopup) move(delta int) {
	if p.hwnd == 0 || len(p.items) == 0 {
		return
	}

	cur := int(int32(win.SendMessage(p.hwnd, win.LB_GETCURSEL, 0, 0)))
	next := (cur + delta + len(p.items)) % len(p.items)
	win.SendMessage(p.hwnd, win.LB_SETCURSEL, uintptr(next), 0)
}

// commitSelected вставляет текущий выделенный пункт — вызывается по
// Enter из chatPane.onInputKeyDown, пока попап открыт.
func (p *mentionPopup) commitSelected() {
	if p.onCommit == nil {
		return
	}

	cur := int(int32(win.SendMessage(p.hwnd, win.LB_GETCURSEL, 0, 0)))
	if cur < 0 || cur >= len(p.items) {
		return
	}

	p.onCommit(p.items[cur])
}

// ownerMoved — сдвинулся ли владелец с момента показа. Вызывается на
// изменение положения главного окна: попап с абсолютными экранными
// координатами остался бы висеть на старом месте.
func (p *mentionPopup) ownerMoved() bool {
	if p.owner == 0 || !p.visible() {
		return false
	}
	var r win.RECT
	if !win.GetWindowRect(p.owner, &r) {
		return false
	}
	return r != p.ownerRect
}

// workAreaTop — верхняя граница рабочей области монитора, на котором
// окно hwnd.
func workAreaTop(hwnd win.HWND) int32 {
	mon := win.MonitorFromWindow(hwnd, win.MONITOR_DEFAULTTONEAREST)
	var mi win.MONITORINFO
	mi.CbSize = uint32(unsafe.Sizeof(mi))
	if mon == 0 || !win.GetMonitorInfo(mon, &mi) {
		return 0
	}
	return mi.RcWork.Top
}

// wndProc — сабкласс попапа: не активироваться при клике и самим
// обрабатывать выбор мышью (см. комментарий у mentionPopup). Остальное —
// в исходную оконную процедуру.
func (p *mentionPopup) wndProc(hwnd win.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case win.WM_MOUSEACTIVATE:
		return maNoActivate

	case win.WM_LBUTTONDOWN, win.WM_LBUTTONDBLCLK:
		// lParam уже упакован так, как ждёт LB_ITEMFROMPOINT: x и y в
		// клиентских координатах этого окна.
		raw := uint32(win.SendMessage(hwnd, win.LB_ITEMFROMPOINT, 0, lParam))
		idx := int(raw & 0xffff)
		// Ненулевое старшее слово — точка вне строк списка.
		outside := raw>>16 != 0

		if !outside && idx >= 0 && idx < len(p.items) {
			win.SendMessage(hwnd, win.LB_SETCURSEL, uintptr(idx), 0)
			p.commitSelected()
		}
		return 0

	case win.WM_LBUTTONUP:
		return 0
	}

	return win.CallWindowProc(p.origProc, hwnd, msg, wParam, lParam)
}
