//go:build windows
// +build windows

package ui

import (
	"github.com/lxn/walk"
	"github.com/lxn/walk/declarative"
)

// Параметры полосы бейджей. Иконки рисуются в родном размере (Helix
// отдаёт 18×18, см. badgeIconSize в chatview.go) без масштабирования,
// чтобы не мылились; в чате их сжимают до высоты строки, в окне места
// достаточно.
const (
	badgeStripIcon = 18
	badgeStripGap  = 4
	badgeStripStep = badgeStripIcon + badgeStripGap
	// badgeStripPerRow — иконок в ряду, потом перенос. Число фиксированное,
	// а не зависящее от ширины окна: в пиненном lxn/walk нет раскладки с
	// переносом, а ряд из 14 иконок (около 300 пикселей) гарантированно
	// помещается в окно минимальной ширины.
	badgeStripPerRow = 14
)

// newBadgeStrip — одна самописная полоса, рисующая все иконки сразу
// (отдельный виджет на каждую был бы отдельным окном Windows). Перенос — по
// числу иконок, высота считается из их количества, названия — в подсказке
// tooltip.
func newBadgeStrip(icons []walk.Image, tooltip string) declarative.Widget {
	rows := (len(icons) + badgeStripPerRow - 1) / badgeStripPerRow
	height := rows*badgeStripStep - badgeStripGap

	return declarative.CustomWidget{
		ToolTipText:      tooltip,
		ClearsBackground: true,
		// Цвет фона диалога, иначе под иконками осталась бы чёрная заливка.
		Background: declarative.SystemColorBrush{Color: walk.SysColor3DFace},
		MinSize:    declarative.Size{Width: badgeStripPerRow*badgeStripStep - badgeStripGap, Height: height},
		MaxSize:    declarative.Size{Height: height},
		Paint: func(canvas *walk.Canvas, _ walk.Rectangle) error {
			for i, icon := range icons {
				at := walk.Point{
					X: (i % badgeStripPerRow) * badgeStripStep,
					Y: (i / badgeStripPerRow) * badgeStripStep,
				}
				if err := canvas.DrawImage(icon, at); err != nil {
					return err
				}
			}
			return nil
		},
	}
}
