// Package qr — кодировщик QR-кодов (ISO/IEC 18004) без внешних
// зависимостей: байтовый режим, версии 1–10, уровни коррекции L/M/Q/H,
// автоматический выбор маски по штрафам. Декодера нет — только то, что
// нужно, чтобы показать ссылку телефону.
package qr

import "errors"

// Level — уровень коррекции ошибок.
type Level int

// Уровни коррекции: L ~7 %, M ~15 %, Q ~25 %, H ~30 % восстанавливаемых
// байт.
const (
	L Level = iota
	M
	Q
	H
)

// formatBits — код уровня в информации о формате (L=01, M=00, Q=11, H=10).
func (l Level) formatBits() int {
	return [...]int{1, 0, 3, 2}[l]
}

// maxVersion — старшая поддерживаемая версия (57×57 модулей, до 271
// байта на уровне L).
const maxVersion = 10

// ErrTooLong — данные не помещаются в версию maxVersion на этом уровне.
var ErrTooLong = errors.New("qr: данные не помещаются в QR-код версии 10")

// errLevel — неизвестный уровень коррекции.
var errLevel = errors.New("qr: неизвестный уровень коррекции")

// Code — готовый QR-код: квадрат Size×Size модулей без тихой зоны.
type Code struct {
	Size    int
	Version int
	Level   Level
	Mask    int

	modules  []bool // true — тёмный модуль; индекс y*Size+x
	function []bool // служебные модули, маска их не трогает
}

// Black сообщает, тёмный ли модуль (x — столбец, y — строка). Вне
// квадрата (тихая зона) — светлый.
func (c *Code) Black(x, y int) bool {
	if x < 0 || y < 0 || x >= c.Size || y >= c.Size {
		return false
	}
	return c.modules[y*c.Size+x]
}

// Encode кодирует данные в байтовом режиме в QR-код минимальной версии,
// в которую они помещаются на уровне level. Маска выбирается по
// штрафам стандарта.
func Encode(data []byte, level Level) (*Code, error) {
	return encode(data, level, -1)
}

// encode — Encode с заданной маской (0–7) или автоматическим выбором
// (mask < 0). Фиксированная маска нужна тестам для сверки с эталоном.
func encode(data []byte, level Level, mask int) (*Code, error) {
	if level < L || level > H {
		return nil, errLevel
	}
	version := 0
	for v := 1; v <= maxVersion; v++ {
		if dataBits(len(data), v) <= dataCodewords(v, level)*8 {
			version = v
			break
		}
	}
	if version == 0 {
		return nil, ErrTooLong
	}

	c := newCode(version, level)
	c.drawFunctionPatterns()
	c.drawCodewords(addErrorCorrection(encodeData(data, version, level), version, level))

	if mask < 0 {
		best := -1
		for m := 0; m < 8; m++ {
			c.applyMask(m)
			c.drawFormat(m)
			if p := c.penalty(); best < 0 || p < best {
				best, mask = p, m
			}
			c.applyMask(m) // XOR снимает маску обратно
		}
	}
	c.applyMask(mask)
	c.drawFormat(mask)
	c.Mask = mask
	return c, nil
}

// countBits — длина поля "количество символов" байтового режима.
func countBits(version int) int {
	if version <= 9 {
		return 8
	}
	return 16
}

// dataBits — сколько бит займут n байт в байтовом режиме (без
// терминатора).
func dataBits(n, version int) int {
	if n >= 1<<uint(countBits(version)) {
		return 1 << 30
	}
	return 4 + countBits(version) + 8*n
}

// bitBuffer — последовательность бит, старший бит каждого байта первым.
type bitBuffer struct {
	bytes []byte
	n     int
}

func (b *bitBuffer) put(value, bits int) {
	for i := bits - 1; i >= 0; i-- {
		if b.n%8 == 0 {
			b.bytes = append(b.bytes, 0)
		}
		if value>>uint(i)&1 != 0 {
			b.bytes[b.n/8] |= 0x80 >> uint(b.n%8)
		}
		b.n++
	}
}

// encodeData собирает байты данных: режим, длина, данные, терминатор,
// добивка до байта и чередующиеся байты-заполнители 0xEC, 0x11.
func encodeData(data []byte, version int, level Level) []byte {
	capacity := dataCodewords(version, level)
	var b bitBuffer
	b.put(0x4, 4) // байтовый режим
	b.put(len(data), countBits(version))
	for _, d := range data {
		b.put(int(d), 8)
	}
	term := capacity*8 - b.n
	if term > 4 {
		term = 4
	}
	b.put(0, term)
	if b.n%8 != 0 {
		b.put(0, 8-b.n%8)
	}
	for pad := 0xEC; len(b.bytes) < capacity; pad ^= 0xEC ^ 0x11 {
		b.put(pad, 8)
	}
	return b.bytes
}

// addErrorCorrection делит данные на блоки, дописывает к каждому байты
// Рида–Соломона и перемежает: сначала i-е байты данных всех блоков,
// затем i-е байты коррекции.
func addErrorCorrection(data []byte, version int, level Level) []byte {
	e := ecTable[version-1][level]
	gen := rsGenerator(e.ecPerBlock)
	nblocks := e.blocks1 + e.blocks2

	blocks := make([][]byte, nblocks)
	ecc := make([][]byte, nblocks)
	pos := 0
	for i := range blocks {
		n := e.data1
		if i >= e.blocks1 {
			n++
		}
		blocks[i] = data[pos : pos+n]
		ecc[i] = rsRemainder(blocks[i], gen)
		pos += n
	}

	out := make([]byte, 0, totalCodewords(version, level))
	for i := 0; i <= e.data1; i++ {
		for _, blk := range blocks {
			if i < len(blk) {
				out = append(out, blk[i])
			}
		}
	}
	for i := 0; i < e.ecPerBlock; i++ {
		for _, ec := range ecc {
			out = append(out, ec[i])
		}
	}
	return out
}

func newCode(version int, level Level) *Code {
	size := version*4 + 17
	return &Code{
		Size:     size,
		Version:  version,
		Level:    level,
		modules:  make([]bool, size*size),
		function: make([]bool, size*size),
	}
}

// setFunction ставит служебный модуль.
func (c *Code) setFunction(x, y int, dark bool) {
	c.modules[y*c.Size+x] = dark
	c.function[y*c.Size+x] = true
}

// drawFunctionPatterns рисует всё, кроме данных: поисковые узоры с
// разделителями, синхронизирующие линии, выравнивающие узоры, тёмный
// модуль, информацию о версии и резервирует место под формат.
func (c *Code) drawFunctionPatterns() {
	for i := 0; i < c.Size; i++ {
		c.setFunction(6, i, i%2 == 0)
		c.setFunction(i, 6, i%2 == 0)
	}

	c.drawFinder(3, 3)
	c.drawFinder(c.Size-4, 3)
	c.drawFinder(3, c.Size-4)

	align := alignTable[c.Version-1]
	for i, ax := range align {
		for j, ay := range align {
			last := len(align) - 1
			if (i == 0 && j == 0) || (i == 0 && j == last) || (i == last && j == 0) {
				continue // на месте поисковых узоров
			}
			c.drawAlignment(ax, ay)
		}
	}

	// Резерв под формат (значения запишет drawFormat) и тёмный модуль.
	c.drawFormat(0)
	c.drawVersion()
}

// drawFinder — поисковый узор 7×7 с центром (cx, cy) и светлым
// разделителем вокруг.
func (c *Code) drawFinder(cx, cy int) {
	for dy := -4; dy <= 4; dy++ {
		for dx := -4; dx <= 4; dx++ {
			x, y := cx+dx, cy+dy
			if x < 0 || y < 0 || x >= c.Size || y >= c.Size {
				continue
			}
			d := abs(dx)
			if abs(dy) > d {
				d = abs(dy)
			}
			c.setFunction(x, y, d != 2 && d != 4)
		}
	}
}

// drawAlignment — выравнивающий узор 5×5 с центром (cx, cy).
func (c *Code) drawAlignment(cx, cy int) {
	for dy := -2; dy <= 2; dy++ {
		for dx := -2; dx <= 2; dx++ {
			d := abs(dx)
			if abs(dy) > d {
				d = abs(dy)
			}
			c.setFunction(cx+dx, cy+dy, d != 1)
		}
	}
}

// drawFormat записывает обе копии информации о формате и тёмный модуль.
func (c *Code) drawFormat(mask int) {
	bits := bchFormat(c.Level, mask)
	bit := func(i int) bool { return bits>>uint(i)&1 != 0 }

	// Копия у левого верхнего поискового узора.
	for i := 0; i <= 5; i++ {
		c.setFunction(8, i, bit(i))
	}
	c.setFunction(8, 7, bit(6))
	c.setFunction(8, 8, bit(7))
	c.setFunction(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		c.setFunction(14-i, 8, bit(i))
	}

	// Копия, разделённая между правым верхним и левым нижним.
	for i := 0; i < 8; i++ {
		c.setFunction(c.Size-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		c.setFunction(8, c.Size-15+i, bit(i))
	}
	c.setFunction(8, c.Size-8, true) // тёмный модуль
}

// drawVersion — два блока 6×3 с информацией о версии (версии ≥7).
func (c *Code) drawVersion() {
	if c.Version < 7 {
		return
	}
	bits := bchVersion(c.Version)
	for i := 0; i < 18; i++ {
		dark := bits>>uint(i)&1 != 0
		a, b := c.Size-11+i%3, i/3
		c.setFunction(a, b, dark)
		c.setFunction(b, a, dark)
	}
}

// drawCodewords раскладывает биты змейкой по парам столбцов снизу вверх
// и обратно, обходя служебные модули и вертикальную синхролинию.
// Оставшиеся модули (биты-остаток) — светлые.
func (c *Code) drawCodewords(data []byte) {
	i := 0
	for right := c.Size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		upward := (right+1)&2 == 0
		for vert := 0; vert < c.Size; vert++ {
			y := vert
			if upward {
				y = c.Size - 1 - vert
			}
			for j := 0; j < 2; j++ {
				x := right - j
				if c.function[y*c.Size+x] || i >= len(data)*8 {
					continue
				}
				c.modules[y*c.Size+x] = data[i/8]>>uint(7-i%8)&1 != 0
				i++
			}
		}
	}
}

// maskBit — условие маски m для модуля (x — столбец, y — строка).
func maskBit(m, x, y int) bool {
	switch m {
	case 0:
		return (x+y)%2 == 0
	case 1:
		return y%2 == 0
	case 2:
		return x%3 == 0
	case 3:
		return (x+y)%3 == 0
	case 4:
		return (x/3+y/2)%2 == 0
	case 5:
		return x*y%2+x*y%3 == 0
	case 6:
		return (x*y%2+x*y%3)%2 == 0
	default:
		return ((x+y)%2+x*y%3)%2 == 0
	}
}

// applyMask инвертирует модули данных по маске m; повторный вызов
// снимает маску.
func (c *Code) applyMask(m int) {
	for y := 0; y < c.Size; y++ {
		for x := 0; x < c.Size; x++ {
			if !c.function[y*c.Size+x] && maskBit(m, x, y) {
				c.modules[y*c.Size+x] = !c.modules[y*c.Size+x]
			}
		}
	}
}

// Веса штрафов стандарта.
const (
	penaltyN1 = 3
	penaltyN2 = 3
	penaltyN3 = 40
	penaltyN4 = 10
)

// penalty — суммарный штраф символа: длинные одноцветные серии, блоки
// 2×2, узоры, похожие на поисковый, и перекос тёмных/светлых.
func (c *Code) penalty() int {
	n := c.Size
	at := func(x, y int, transpose bool) bool {
		if transpose {
			return c.modules[x*n+y]
		}
		return c.modules[y*n+x]
	}

	total := 0
	for _, tr := range []bool{false, true} {
		for y := 0; y < n; y++ {
			run := 1
			for x := 1; x <= n; x++ {
				if x < n && at(x, y, tr) == at(x-1, y, tr) {
					run++
					continue
				}
				if run >= 5 {
					total += penaltyN1 + run - 5
				}
				run = 1
			}
			for x := 0; x+11 <= n; x++ {
				if finderLike(func(i int) bool { return at(x+i, y, tr) }) {
					total += penaltyN3
				}
			}
		}
	}

	dark := 0
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			v := c.modules[y*n+x]
			if v {
				dark++
			}
			if x+1 < n && y+1 < n &&
				v == c.modules[y*n+x+1] && v == c.modules[(y+1)*n+x] && v == c.modules[(y+1)*n+x+1] {
				total += penaltyN2
			}
		}
	}

	percent := dark * 100 / (n * n)
	total += abs(percent-50) / 5 * penaltyN4
	return total
}

// finderLike — 11 модулей образуют 1:1:3:1:1 с четырьмя светлыми с одной
// из сторон: 10111010000 или 00001011101.
func finderLike(m func(i int) bool) bool {
	const p1 = "10111010000"
	const p2 = "00001011101"
	match := func(p string) bool {
		for i := 0; i < 11; i++ {
			if m(i) != (p[i] == '1') {
				return false
			}
		}
		return true
	}
	return match(p1) || match(p2)
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
