package qr

// Арифметика GF(256) с образующим полиномом x^8+x^4+x^3+x^2+1 (0x11D)
// и коды Рида–Соломона над ней.

var gfExp [512]byte // gfExp[i] = α^i (удвоена, чтобы не брать остаток)
var gfLog [256]int

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = byte(x)
		gfLog[x] = i
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11D
		}
	}
	for i := 255; i < len(gfExp); i++ {
		gfExp[i] = gfExp[i-255]
	}
}

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[gfLog[a]+gfLog[b]]
}

// rsGenerator — порождающий полином степени n с корнями α^0…α^(n-1);
// коэффициенты от старшего к младшему, старший (1) опущен.
func rsGenerator(n int) []byte {
	g := make([]byte, n)
	g[n-1] = 1 // полином "1" в младшем разряде
	root := byte(1)
	for i := 0; i < n; i++ {
		// g = g·(x − root)
		for j := 0; j < n; j++ {
			g[j] = gfMul(g[j], root)
			if j+1 < n {
				g[j] ^= g[j+1]
			}
		}
		root = gfMul(root, 2)
	}
	return g
}

// rsRemainder — байты коррекции: остаток от деления data·x^n на
// порождающий полином.
func rsRemainder(data []byte, gen []byte) []byte {
	rem := make([]byte, len(gen))
	for _, b := range data {
		factor := b ^ rem[0]
		copy(rem, rem[1:])
		rem[len(rem)-1] = 0
		for i, g := range gen {
			rem[i] ^= gfMul(g, factor)
		}
	}
	return rem
}

// bchFormat — 15 бит информации о формате: 2 бита уровня и 3 бита маски,
// BCH(15,5) с полиномом 0x537, поверх — маска 0x5412.
func bchFormat(level Level, mask int) int {
	data := level.formatBits()<<3 | mask
	rem := data
	for i := 0; i < 10; i++ {
		rem = rem<<1 ^ (rem>>9)*0x537
	}
	return (data<<10 | rem) ^ 0x5412
}

// bchVersion — 18 бит информации о версии (для версий ≥7): 6 бит версии,
// BCH(18,6) с полиномом 0x1F25.
func bchVersion(version int) int {
	rem := version
	for i := 0; i < 12; i++ {
		rem = rem<<1 ^ (rem>>11)*0x1F25
	}
	return version<<12 | rem
}
