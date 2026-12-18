//go:build windows
// +build windows

// Нативные контролы страницы входа, которых нет в нужном виде в
// пиненном walk: ссылка SysLink и поле только для чтения с кодом.
//
// Оба — свои типы поверх walk.WidgetBase (walk.InitWidget с системным
// классом): walk сабклассит окно, раскладка спрашивает размеры у наших
// MinSizeHint/SizeHint, а WM_NOTIFY родитель-контейнер пересылает в наш
// WndProc (ContainerBase.WndProc, container.go, case WM_NOTIFY).
package ui

import (
	"log"
	"strings"
	"syscall"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"
)

// nativeLink — SysLink (Common Controls 6) с одной ссылкой <a>.
//
// walk.LinkLabel не годится: его размер — только LM_GETIDEALSIZE
// (linklabel.go, MinSizeHint), а это тот же код, что LM_GETIDEALHEIGHT
// (lxn/win syslink.go), который на XP возвращает лишь высоту и SIZE не
// заполняет. Получался контрол нулевой ширины. Здесь ширина меряется по
// тексту тем же шрифтом.
type nativeLink struct {
	walk.WidgetBase
	size    walk.Size
	onClick func()
}

// newNativeLink создаёт SysLink в parent. markup — текст с <a>…</a>,
// plain — он же без разметки (для замера). Ошибка — класса SysLink нет
// (comctl32 старше 6, приложение без манифеста).
func newNativeLink(parent walk.Container, markup, plain string, onClick func()) (*nativeLink, error) {
	l := &nativeLink{onClick: onClick}
	if err := walk.InitWidget(l, parent, "SysLink", win.WS_TABSTOP|win.WS_VISIBLE, 0); err != nil {
		return nil, err
	}
	// Фон — родителя, как у walk.LinkLabel (через WM_CTLCOLORSTATIC).
	l.SetBackground(walk.NullBrush())
	if err := setWindowText(l.Handle(), markup); err != nil {
		l.Dispose()
		return nil, err
	}

	// Шрифт уже выставлен walk при вставке в контейнер (WM_SETFONT
	// шрифтом родителя — Tahoma 8 через MS Shell Dlg 2).
	m := newTextMeasurer()
	text := m.measure(plain, l.Font(), 0, textFlagsSingle)
	line := m.lineHeight(l.Font())
	m.dispose()

	// +2 — рамка фокуса вокруг ссылки.
	l.size = walk.Size{Width: text.Width + dpiScale(2), Height: line}
	// На XP LM_GETIDEALHEIGHT отдаёт высоту результатом; с Vista тот же
	// код заполняет SIZE. Берём большее из замеренного и ответа контрола.
	var ideal win.SIZE
	h := int(l.SendMessage(win.LM_GETIDEALHEIGHT, uintptr(l.size.Width), uintptr(unsafe.Pointer(&ideal))))
	if h > l.size.Height {
		l.size.Height = h
	}
	if int(ideal.CY) > l.size.Height {
		l.size.Height = int(ideal.CY)
	}
	return l, nil
}

// LayoutFlags: тянется по ширине, чтобы не центрироваться в строке.
func (l *nativeLink) LayoutFlags() walk.LayoutFlags { return walk.GrowableHorz }

func (l *nativeLink) MinSizeHint() walk.Size { return l.size }

func (l *nativeLink) SizeHint() walk.Size { return l.size }

func (l *nativeLink) WndProc(hwnd win.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case win.WM_NOTIFY:
		// lParam указывает на память comctl32, не на кучу Go; чтение
		// через &lParam — без uintptr→Pointer, на который ругается vet.
		nmh := *(**win.NMHDR)(unsafe.Pointer(&lParam))
		if nmh.HwndFrom == l.Handle() && (nmh.Code == win.NM_CLICK || nmh.Code == win.NM_RETURN) {
			if l.onClick != nil {
				l.onClick()
			}
			return 0
		}

	case win.WM_KILLFOCUS:
		// SysLink снимает с себя WS_TABSTOP, когда Tab уходит дальше
		// последней ссылки; без возврата до него больше не дойти.
		// То же делает walk.LinkLabel.
		style := win.GetWindowLong(l.Handle(), win.GWL_STYLE)
		win.SetWindowLong(l.Handle(), win.GWL_STYLE, style|win.WS_TABSTOP)
	}
	return l.WidgetBase.WndProc(hwnd, msg, wParam, lParam)
}

// linkMarkup убирает из текста символы разметки SysLink.
var linkMarkup = strings.NewReplacer("<", "", ">", "", "&", "")

// Отступы текста внутри EDIT (EM_SETMARGINS); в lxn/win констант нет.
const (
	ecLeftMargin  = 0x1
	ecRightMargin = 0x2
)

// codeBox — однострочное EDIT только для чтения: код выделяется и
// копируется Ctrl+C или контекстным меню самого поля.
//
// Не walk.LineEdit: тот рисует собственные рамки фокуса и наведения
// (InteractionEffect/FocusEffect), а размер считает по walk-шрифту.
// Шрифт здесь — свой HFONT (codeFont), и ApplyFont возвращает его после
// любого WM_SETFONT от walk.
type codeBox struct {
	walk.WidgetBase
	font win.HFONT
	size walk.Size
}

func newCodeBox(parent walk.Container, text string, font win.HFONT) (*codeBox, error) {
	b := &codeBox{font: font}
	style := uint32(win.WS_TABSTOP | win.WS_VISIBLE | win.ES_READONLY | win.ES_AUTOHSCROLL)
	if err := walk.InitWidget(b, parent, "EDIT", style, win.WS_EX_CLIENTEDGE); err != nil {
		return nil, err
	}
	if err := setWindowText(b.Handle(), text); err != nil {
		b.Dispose()
		return nil, err
	}
	margin := dpiScale(4)
	b.SendMessage(win.EM_SETMARGINS, ecLeftMargin|ecRightMargin, uintptr(win.MAKELONG(uint16(margin), uint16(margin))))

	text16 := syscall.StringToUTF16(text)
	extent, lineH := textExtent(font, text16[:len(text16)-1])
	edgeX := int(win.GetSystemMetrics(win.SM_CXEDGE))
	edgeY := int(win.GetSystemMetrics(win.SM_CYEDGE))
	// Запас в два символа: в ES_AUTOHSCROLL текст без него уезжает
	// при выделении к концу.
	b.size = walk.Size{
		Width:  extent + 2*margin + 2*edgeX + 2*extent/maxInt(len(text16)-1, 1),
		Height: lineH + 2*edgeY + dpiScale(4),
	}
	return b, nil
}

// ApplyFont (walk.ApplyFonter) вызывается walk сразу после его
// WM_SETFONT: возвращаем свой шрифт.
func (b *codeBox) ApplyFont(*walk.Font) {
	if b.font != 0 {
		b.SendMessage(win.WM_SETFONT, uintptr(b.font), 1)
	}
}

func (b *codeBox) LayoutFlags() walk.LayoutFlags { return 0 }

func (b *codeBox) MinSizeHint() walk.Size { return b.size }

func (b *codeBox) SizeHint() walk.Size { return b.size }

// focusAll переводит фокус в поле и выделяет код целиком.
func (b *codeBox) focusAll() {
	b.SetFocus()
	b.SendMessage(win.EM_SETSEL, 0, ^uintptr(0))
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// setWindowText — WM_SETTEXT без обёрток walk (у WidgetBase их нет).
func setWindowText(hwnd win.HWND, text string) error {
	p, err := syscall.UTF16PtrFromString(text)
	if err != nil {
		return err
	}
	win.SendMessage(hwnd, win.WM_SETTEXT, 0, uintptr(unsafe.Pointer(p)))
	return nil
}

// Шрифт кода: моноширинный, чтобы не путать 0/O и 1/I.
const codeFontPoints = 12

var codeFontFaces = []string{"Lucida Console", "Courier New"}

var procGetTextFace = syscall.NewLazyDLL("gdi32.dll").NewProc("GetTextFaceW")

// newCodeFont создаёт HFONT для кода: первую из codeFontFaces, которую
// GDI действительно выдал (проверка через GetTextFace), иначе — что
// подобрал GDI для последней. 0 — не удалось совсем.
//
// Свой LOGFONT, а не walk.NewFont: walk (Font.createForDPI, font.go)
// всегда ставит lfPitchAndFamily = VARIABLE_PITCH|FF_SWISS, и подборщик
// шрифтов GDI на этом запросе отдаёт пропорциональный шрифт вместо
// Lucida Console — поэтому код и показывался обычным шрифтом.
func newCodeFont() win.HFONT {
	dc := win.CreateCompatibleDC(0)
	if dc == 0 {
		return 0
	}
	defer win.DeleteDC(dc)

	var font win.HFONT
	for i, face := range codeFontFaces {
		var lf win.LOGFONT
		lf.LfHeight = -win.MulDiv(codeFontPoints, int32(uiDPI), 72)
		lf.LfWeight = win.FW_NORMAL
		lf.LfCharSet = win.DEFAULT_CHARSET
		lf.LfOutPrecision = win.OUT_TT_PRECIS
		lf.LfClipPrecision = win.CLIP_DEFAULT_PRECIS
		// Сглаживание — как у остального текста walk.
		lf.LfQuality = win.CLEARTYPE_QUALITY
		lf.LfPitchAndFamily = win.FIXED_PITCH | win.FF_MODERN
		copy(lf.LfFaceName[:len(lf.LfFaceName)-1], syscall.StringToUTF16(face))

		font = win.CreateFontIndirect(&lf)
		if font == 0 {
			continue
		}
		got := selectedFace(dc, font)
		if strings.EqualFold(got, face) || i == len(codeFontFaces)-1 {
			if !strings.EqualFold(got, face) {
				log.Println("шрифт кода входа: нет", strings.Join(codeFontFaces, ", "), "— GDI выдал", got)
			}
			return font
		}
		win.DeleteObject(win.HGDIOBJ(font))
	}
	return 0
}

// selectedFace — имя шрифта, которое GDI реально выбрал для font.
func selectedFace(dc win.HDC, font win.HFONT) string {
	old := win.SelectObject(dc, win.HGDIOBJ(font))
	defer win.SelectObject(dc, old)
	var buf [win.LF_FACESIZE]uint16
	procGetTextFace.Call(uintptr(dc), uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])))
	return syscall.UTF16ToString(buf[:])
}

// textExtent — ширина text и высота строки шрифтом font.
func textExtent(font win.HFONT, text []uint16) (width, height int) {
	dc := win.CreateCompatibleDC(0)
	if dc == 0 {
		return 0, 0
	}
	defer win.DeleteDC(dc)
	if font != 0 {
		old := win.SelectObject(dc, win.HGDIOBJ(font))
		defer win.SelectObject(dc, old)
	}
	var tm win.TEXTMETRIC
	win.GetTextMetrics(dc, &tm)
	if len(text) > 0 {
		var s win.SIZE
		win.GetTextExtentPoint32(dc, &text[0], int32(len(text)), &s)
		width = int(s.CX)
	}
	return width, int(tm.TmHeight)
}
