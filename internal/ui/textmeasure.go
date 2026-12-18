//go:build windows
// +build windows

package ui

import (
	"syscall"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"
)

// Флаги DrawTextEx для текста чата. Одни и те же при измерении и при
// отрисовке, иначе высота, посчитанная раскладкой, разойдётся с тем, как
// текст реально перенесётся. DT_NOPREFIX — чтобы "&" в сообщениях не
// превращался в подчёркивание следующей буквы.
const (
	textFlagsWrap   = win.DT_WORDBREAK | win.DT_EDITCONTROL | win.DT_NOPREFIX
	textFlagsSingle = win.DT_SINGLELINE | win.DT_EDITCONTROL | win.DT_NOPREFIX

	// drawWrap/drawSingle — те же флаги для walk.Canvas.DrawText (он сам
	// добавляет DT_EDITCONTROL).
	drawWrap   = walk.TextWordbreak | walk.TextNoPrefix
	drawSingle = walk.TextSingleLine | walk.TextNoPrefix
)

// uiDPI — логический DPI экрана (96 при обычных шрифтах, 120 при крупных).
// Считается один раз: на XP он меняется только с перезагрузкой.
var uiDPI = queryScreenDPI()

func queryScreenDPI() int {
	hdc := win.GetDC(0)
	if hdc == 0 {
		return 96
	}
	defer win.ReleaseDC(0, hdc)
	if dpi := int(win.GetDeviceCaps(hdc, win.LOGPIXELSY)); dpi > 0 {
		return dpi
	}
	return 96
}

// dpiScale переводит размер, заданный для 96 DPI, в пиксели текущего
// экрана (с округлением, не меньше 1 для ненулевых значений).
func dpiScale(px int) int {
	return scaleForDPI(px, uiDPI)
}

// textMeasurer измеряет текст через собственный долгоживущий memory DC:
// GDI-объекты создаются один раз, а не на каждое сообщение. walk.Canvas.
// MeasureText для этого не годится: он рисует в метафайл, а у холста из
// Paint ещё и теряет его (утечка GDI на каждую отрисовку).
//
// Шрифты — свои HFONT с тем же LOGFONT, что строит walk (Font.createForDPI
// в пиненном lxn/walk): метрики совпадают с тем, чем потом рисует
// Canvas.DrawText. Только из UI-потока.
type textMeasurer struct {
	hdc   win.HDC
	dpi   int
	fonts map[*walk.Font]win.HFONT
}

func newTextMeasurer() *textMeasurer {
	m := &textMeasurer{fonts: make(map[*walk.Font]win.HFONT), dpi: uiDPI}
	m.hdc = win.CreateCompatibleDC(0)
	if m.hdc != 0 {
		if dpi := int(win.GetDeviceCaps(m.hdc, win.LOGPIXELSY)); dpi > 0 {
			m.dpi = dpi
		}
	}
	return m
}

// hfont — HFONT для font, созданный при первом обращении. walk кэширует
// *walk.Font по (семейство, размер, стиль), поэтому указатели стабильны и
// карта не растёт бесконечно.
func (m *textMeasurer) hfont(font *walk.Font) win.HFONT {
	if h, ok := m.fonts[font]; ok {
		return h
	}

	var lf win.LOGFONT
	lf.LfHeight = -win.MulDiv(int32(font.PointSize()), int32(m.dpi), 72)
	lf.LfWeight = win.FW_NORMAL
	if font.Bold() {
		lf.LfWeight = win.FW_BOLD
	}
	if font.Italic() {
		lf.LfItalic = 1
	}
	if font.Underline() {
		lf.LfUnderline = 1
	}
	if font.StrikeOut() {
		lf.LfStrikeOut = 1
	}
	lf.LfCharSet = win.DEFAULT_CHARSET
	lf.LfOutPrecision = win.OUT_TT_PRECIS
	lf.LfClipPrecision = win.CLIP_DEFAULT_PRECIS
	lf.LfQuality = win.CLEARTYPE_QUALITY
	lf.LfPitchAndFamily = win.VARIABLE_PITCH | win.FF_SWISS
	copy(lf.LfFaceName[:len(lf.LfFaceName)-1], syscall.StringToUTF16(font.Family()))

	h := win.CreateFontIndirect(&lf)
	m.fonts[font] = h
	return h
}

// measure возвращает размер text, выведенного шрифтом font в колонку
// шириной width с флагами flags (textFlagsWrap или textFlagsSingle).
// Пустой текст занимает одну строку нулевой ширины.
func (m *textMeasurer) measure(text string, font *walk.Font, width int, flags uint32) walk.Size {
	if m.hdc == 0 || font == nil {
		return walk.Size{}
	}
	h := m.hfont(font)
	if h == 0 {
		return walk.Size{}
	}
	old := win.SelectObject(m.hdc, win.HGDIOBJ(h))
	defer win.SelectObject(m.hdc, old)

	if text == "" {
		var tm win.TEXTMETRIC
		win.GetTextMetrics(m.hdc, &tm)
		return walk.Size{Height: int(tm.TmHeight)}
	}

	if width <= 0 {
		width = 1
	}
	rect := win.RECT{Right: int32(width)}
	ptr, err := syscall.UTF16PtrFromString(text)
	if err != nil {
		return walk.Size{}
	}
	var params win.DRAWTEXTPARAMS
	params.CbSize = uint32(unsafe.Sizeof(params))
	height := win.DrawTextEx(m.hdc, ptr, -1, &rect, flags|win.DT_CALCRECT, &params)
	return walk.Size{Width: int(rect.Right - rect.Left), Height: int(height)}
}

// lineHeight — высота одной строки font (TEXTMETRIC.tmHeight).
func (m *textMeasurer) lineHeight(font *walk.Font) int {
	return m.measure("", font, 0, 0).Height
}

// dispose освобождает DC и шрифты; после него measure возвращает нули.
func (m *textMeasurer) dispose() {
	for f, h := range m.fonts {
		if h != 0 {
			win.DeleteObject(win.HGDIOBJ(h))
		}
		delete(m.fonts, f)
	}
	if m.hdc != 0 {
		win.DeleteDC(m.hdc)
		m.hdc = 0
	}
}
