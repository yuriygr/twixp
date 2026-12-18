package qr

import (
	"image"
	"image/color"
)

// QuietZone — ширина обязательной светлой рамки вокруг кода, в модулях.
const QuietZone = 4

// Image рисует код чёрным на белом, scale пикселей на модуль, с тихой
// зоной QuietZone модулей. Сторона картинки — (Size+2·QuietZone)·scale.
func (c *Code) Image(scale int) *image.Gray {
	if scale < 1 {
		scale = 1
	}
	side := (c.Size + 2*QuietZone) * scale
	img := image.NewGray(image.Rect(0, 0, side, side))
	for i := range img.Pix {
		img.Pix[i] = 0xFF
	}
	for y := 0; y < c.Size; y++ {
		for x := 0; x < c.Size; x++ {
			if !c.Black(x, y) {
				continue
			}
			px, py := (x+QuietZone)*scale, (y+QuietZone)*scale
			for dy := 0; dy < scale; dy++ {
				for dx := 0; dx < scale; dx++ {
					img.SetGray(px+dx, py+dy, color.Gray{})
				}
			}
		}
	}
	return img
}
