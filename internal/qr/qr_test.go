package qr

import (
	"bufio"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"testing"
)

type refCase struct {
	data    []byte
	level   Level
	mask    int
	version int
	rows    []string
}

// loadReference читает эталонные матрицы, сгенерированные python-библиотекой
// qrcode с фиксированной маской (byte mode, border=0): '#' — тёмный модуль.
func loadReference(t *testing.T) []refCase {
	t.Helper()
	f, err := os.Open("testdata/reference.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var cases []refCase
	var cur *refCase
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "data: "):
			cases = append(cases, refCase{})
			cur = &cases[len(cases)-1]
			cur.data, err = hex.DecodeString(strings.TrimPrefix(line, "data: "))
		case strings.HasPrefix(line, "data:"):
			cases = append(cases, refCase{data: []byte{}})
			cur = &cases[len(cases)-1]
		case strings.HasPrefix(line, "level: "):
			cur.level = Level(strings.Index("LMQH", strings.TrimPrefix(line, "level: ")))
		case strings.HasPrefix(line, "mask: "):
			cur.mask, err = strconv.Atoi(strings.TrimPrefix(line, "mask: "))
		case strings.HasPrefix(line, "version: "):
			cur.version, err = strconv.Atoi(strings.TrimPrefix(line, "version: "))
		case line != "":
			cur.rows = append(cur.rows, line)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(cases) < 10 {
		t.Fatalf("эталонов всего %d", len(cases))
	}
	return cases
}

func TestMatchesReference(t *testing.T) {
	for _, rc := range loadReference(t) {
		c, err := encode(rc.data, rc.level, rc.mask)
		if err != nil {
			t.Fatalf("%q: %v", rc.data, err)
		}
		if c.Version != rc.version {
			t.Errorf("%q уровень %d: версия %d, ожидалась %d", rc.data, rc.level, c.Version, rc.version)
			continue
		}
		if len(rc.rows) != c.Size {
			t.Fatalf("%q: в эталоне %d строк, размер %d", rc.data, len(rc.rows), c.Size)
		}
		diff := 0
		for y, row := range rc.rows {
			for x := 0; x < c.Size; x++ {
				if c.Black(x, y) != (row[x] == '#') {
					diff++
				}
			}
		}
		if diff != 0 {
			t.Errorf("%q уровень %d маска %d версия %d: расходится %d модулей", rc.data, rc.level, rc.mask, c.Version, diff)
		}
	}
}

// Число модулей под данные (всё, что не служебное) должно совпадать с
// табличным числом байт; остаток — 0 или 7 бит по стандарту.
func TestTablesMatchGeometry(t *testing.T) {
	remainder := []int{0, 7, 7, 7, 7, 7, 0, 0, 0, 0}
	for v := 1; v <= maxVersion; v++ {
		c := newCode(v, M)
		c.drawFunctionPatterns()
		free := 0
		for _, f := range c.function {
			if !f {
				free++
			}
		}
		for l := L; l <= H; l++ {
			if got := totalCodewords(v, l); got != free/8 {
				t.Errorf("версия %d уровень %d: в таблице %d байт, по геометрии %d", v, l, got, free/8)
			}
		}
		if free%8 != remainder[v-1] {
			t.Errorf("версия %d: остаток %d бит, ожидалось %d", v, free%8, remainder[v-1])
		}
	}
}

// Пример "HELLO WORLD" 1-M из учебника Thonky (байты данных уже в
// алфавитно-цифровом режиме; здесь проверяется только Рид–Соломон).
func TestRSKnownVector(t *testing.T) {
	data := []byte{32, 91, 11, 120, 209, 114, 220, 77, 67, 64, 236, 17, 236, 17, 236, 17}
	want := []byte{196, 35, 39, 119, 235, 215, 231, 226, 93, 23}
	got := rsRemainder(data, rsGenerator(10))
	if string(got) != string(want) {
		t.Fatalf("коррекция %v, ожидалось %v", got, want)
	}
}

// Порождающий полином степени 7: α^87, α^229, α^146, α^149, α^238,
// α^102, α^21 (таблица ISO/IEC 18004, приложение A).
func TestRSGenerator(t *testing.T) {
	exps := []int{87, 229, 146, 149, 238, 102, 21}
	g := rsGenerator(7)
	for i, e := range exps {
		if g[i] != gfExp[e] {
			t.Fatalf("коэффициент %d: %d, ожидалось α^%d=%d", i, g[i], e, gfExp[e])
		}
	}
}

func TestGF(t *testing.T) {
	if gfExp[8] != 0x1D {
		t.Fatalf("α^8 = %#x, ожидалось 0x1D", gfExp[8])
	}
	if gfMul(0x80, 2) != 0x1D || gfMul(0x53, 0xCA) != gfMul(0xCA, 0x53) {
		t.Fatal("умножение в GF(256)")
	}
}

func TestBCHFormat(t *testing.T) {
	cases := []struct {
		level Level
		mask  int
		want  string
	}{
		{L, 0, "111011111000100"},
		{L, 4, "110011000101111"},
		{M, 0, "101010000010010"},
		{M, 5, "100000011001110"},
		{Q, 0, "011010101011111"},
		{H, 0, "001011010001001"},
		{H, 7, "000100000111011"},
	}
	for _, c := range cases {
		got := strconv.FormatInt(int64(bchFormat(c.level, c.mask)), 2)
		for len(got) < 15 {
			got = "0" + got
		}
		if got != c.want {
			t.Errorf("уровень %d маска %d: %s, ожидалось %s", c.level, c.mask, got, c.want)
		}
	}
}

func TestBCHVersion(t *testing.T) {
	want := map[int]int{7: 0x07C94, 8: 0x085BC, 9: 0x09A99, 10: 0x0A4D3}
	for v, w := range want {
		if got := bchVersion(v); got != w {
			t.Errorf("версия %d: %#x, ожидалось %#x", v, got, w)
		}
	}
}

func TestCapacity(t *testing.T) {
	cases := []struct {
		level Level
		max   int
	}{{L, 271}, {M, 213}, {Q, 151}, {H, 119}}
	for _, c := range cases {
		code, err := Encode(make([]byte, c.max), c.level)
		if err != nil || code.Version != 10 {
			t.Errorf("уровень %d, %d байт: %v", c.level, c.max, err)
		}
		if _, err := Encode(make([]byte, c.max+1), c.level); err != ErrTooLong {
			t.Errorf("уровень %d, %d байт: ошибка %v, ожидалась ErrTooLong", c.level, c.max+1, err)
		}
	}
	if _, err := Encode(nil, Level(7)); err == nil {
		t.Error("неизвестный уровень принят")
	}
}

// Автовыбор маски берёт вариант с наименьшим штрафом и даёт ту же
// матрицу, что и явная маска.
func TestAutoMask(t *testing.T) {
	data := []byte("https://www.twitch.tv/activate?device-code=NVSRGPMP")
	auto, err := Encode(data, M)
	if err != nil {
		t.Fatal(err)
	}
	best := -1
	for m := 0; m < 8; m++ {
		c, _ := encode(data, M, m)
		if p := c.penalty(); best < 0 || p < best {
			best = p
		}
	}
	fixed, _ := encode(data, M, auto.Mask)
	if fixed.penalty() != best {
		t.Fatalf("маска %d со штрафом %d, минимум %d", auto.Mask, fixed.penalty(), best)
	}
	for y := 0; y < auto.Size; y++ {
		for x := 0; x < auto.Size; x++ {
			if auto.Black(x, y) != fixed.Black(x, y) {
				t.Fatalf("модуль (%d,%d) отличается от явной маски", x, y)
			}
		}
	}
	if auto.Black(-1, 0) || auto.Black(0, auto.Size) {
		t.Fatal("тихая зона должна быть светлой")
	}
}

// Штрафы на маленьких известных матрицах: правила 1 (серия из 5),
// 2 (блок 2×2), 4 (все модули одного цвета).
func TestPenaltyRules(t *testing.T) {
	c := &Code{Size: 21, modules: make([]bool, 21*21)}
	// Сплошь светлая 21×21: в каждой строке и столбце серия 21 →
	// 3+16=19; блоков 2×2 — 20·20; тёмных 0 % → 10·10.
	want := 2*21*19 + 20*20*3 + 100
	if got := c.penalty(); got != want {
		t.Fatalf("штраф %d, ожидалось %d", got, want)
	}
	// Узор 1:1:3:1:1 с четырьмя светлыми справа.
	pattern := "10111010000"
	if !finderLike(func(i int) bool { return pattern[i] == '1' }) {
		t.Fatal("узор 10111010000 не распознан")
	}
	if finderLike(func(i int) bool { return "10111011000"[i] == '1' }) {
		t.Fatal("ложное срабатывание на 10111011000")
	}
}

func TestImage(t *testing.T) {
	c, err := Encode([]byte("https://www.twitch.tv/activate"), M)
	if err != nil {
		t.Fatal(err)
	}
	const scale = 3
	img := c.Image(scale)
	side := (c.Size + 2*QuietZone) * scale
	if b := img.Bounds(); b.Dx() != side || b.Dy() != side {
		t.Fatalf("размер %v, ожидалось %d", b, side)
	}
	for y := 0; y < side; y++ {
		for x := 0; x < side; x++ {
			want := c.Black(x/scale-QuietZone, y/scale-QuietZone)
			if got := img.GrayAt(x, y).Y == 0; got != want {
				t.Fatalf("пиксель (%d,%d): тёмный=%v, ожидалось %v", x, y, got, want)
			}
		}
	}
	// Левый верхний угол поискового узора — сразу за тихой зоной.
	if img.GrayAt(QuietZone*scale, QuietZone*scale).Y != 0 || img.GrayAt(QuietZone*scale-1, QuietZone*scale).Y != 0xFF {
		t.Fatal("тихая зона или поисковый узор не на месте")
	}
}
