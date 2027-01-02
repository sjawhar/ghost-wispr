package natscred

import (
	"strings"

	"github.com/nats-io/nkeys"
)

const seedTextLength = 58

const pqSeedTextLength = 61

const maxPercentDecodes = 3

func HoldsSeed(text string) bool {
	var work uint64
	return holdsSeed(text, &work)
}

func holdsSeed(text string, work *uint64) bool {
	for decodes := 0; ; decodes++ {
		if seedInRuns(text, work) {
			return true
		}
		if decodes == maxPercentDecodes {
			return false
		}
		decoded, changed := percentDecoded(text, work)
		if !changed {
			return false
		}
		text = decoded
	}
}

func seedInRuns(text string, work *uint64) bool {
	var run [2 * pqSeedTextLength]byte
	var read uint64
	n := 0
	found := false
	for i := 0; i < len(text) && !found; i++ {
		read++
		c := text[i]
		switch {
		case 'a' <= c && c <= 'z':
			c -= 'a' - 'A'
			fallthrough
		case 'A' <= c && c <= 'Z', '2' <= c && c <= '7':
			if n == len(run) {
				n = copy(run[:], run[n-pqSeedTextLength+1:])
			}
			run[n] = c
			n++
			found = n >= seedTextLength && run[n-seedTextLength] == 'S' &&
				windowIsSeed(run[n-seedTextLength:n], work) ||
				n >= pqSeedTextLength && run[n-pqSeedTextLength] == 'S' &&
					windowIsPQSeed(run[n-pqSeedTextLength:n], work)
		case c == '.', c == '-', c == '_', c == ' ', c == '\t', c == '\r', c == '\n':
		default:
			n = 0
		}
	}
	clear(run[:])
	*work += read
	return found
}

func windowIsSeed(window []byte, work *uint64) bool {
	if window[0] != 'S' || strings.IndexByte("ONCAUX", window[1]) < 0 ||
		window[2] < 'A' || window[2] > 'D' {
		return false
	}
	return checksumHolds(window, 34*8, work)
}

func windowIsPQSeed(window []byte, work *uint64) bool {
	if window[0] != 'S' || strings.IndexByte("ONCAUX", window[1]) < 0 ||
		window[2] != 'P' || window[3] != 'Q' || window[5] != 'A' || !checksumHolds(window, 36*8, work) {
		return false
	}
	_, alg, seed, err := nkeys.DecodeSeedWithAlg(window)
	clear(seed)
	return err == nil && alg.IsPostQuantum()
}

var crcTable = [32]uint16{
	0x0000, 0x1021, 0x2042, 0x3063, 0x4084, 0x50a5, 0x60c6, 0x70e7,
	0x8108, 0x9129, 0xa14a, 0xb16b, 0xc18c, 0xd1ad, 0xe1ce, 0xf1ef,
	0x1231, 0x0210, 0x3273, 0x2252, 0x52b5, 0x4294, 0x72f7, 0x62d6,
	0x9339, 0x8318, 0xb37b, 0xa35a, 0xd3bd, 0xc39c, 0xf3ff, 0xe3de,
}

func checksumHolds(window []byte, checked int, work *uint64) bool {
	var crc uint16
	var read uint64
	full := checked / 5
	for _, c := range window[:full] {
		read++
		crc = crc<<5 ^ crcTable[crc>>11^uint16(base32Value(c))]
	}
	for bit := full * 5; bit < checked; bit++ {
		read++
		crc = crc<<1 ^ 0x1021*(crc>>15^bitAt(window, bit))
	}
	var stored uint16
	for bit := checked; bit < checked+16; bit++ {
		read++
		stored = stored<<1 | bitAt(window, bit)
	}
	*work += read
	return crc == stored>>8|stored<<8
}

func bitAt(window []byte, i int) uint16 {
	return uint16(base32Value(window[i/5]) >> (4 - i%5) & 1)
}

func base32Value(c byte) byte {
	if c < 'A' {
		return c - '2' + 26
	}
	return c - 'A'
}

func percentDecoded(text string, work *uint64) (string, bool) {
	var read uint64
	first := -1
	for i := 0; i+2 < len(text); i++ {
		read++
		if _, ok := unhex(text[i+1], text[i+2]); ok && text[i] == '%' {
			first = i
			break
		}
	}
	if first < 0 {
		*work += read
		return text, false
	}
	var b strings.Builder
	b.Grow(len(text))
	b.WriteString(text[:first])
	for i := first; i < len(text); i++ {
		read++
		if text[i] == '%' && i+2 < len(text) {
			if v, ok := unhex(text[i+1], text[i+2]); ok {
				b.WriteByte(v)
				i += 2
				continue
			}
		}
		b.WriteByte(text[i])
	}
	*work += read
	return b.String(), true
}

func unhex(hi, lo byte) (byte, bool) {
	h, okH := hexDigit(hi)
	l, okL := hexDigit(lo)
	return h<<4 | l, okH && okL
}

func hexDigit(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}
