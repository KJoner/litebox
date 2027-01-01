// Package snellprofile 仅估算 Snell v6 default 首次写入时的填充统计。
// 对照 sing-snell 408285b2f496 的 profile、salt、mixing 与 shaped 布局。
// 不生成报文。每个位置只记对统计量的贡献，随机位置留待抽样。
package snellprofile

import (
	"encoding/binary"
	"math/bits"

	"golang.org/x/crypto/blake2b"
)

const (
	step       uint64 = 0x9e3779b97f4a7c15
	domain     uint64 = 0xd6e8feb86659fd93
	maxPad            = 730
	sampleSize        = 1440
	variable   byte   = 255
)

// 序号按协议使用 uint32，-1 表示首部的保留序号。
type space uint64

func mix(x uint64) uint64 {
	x = (x ^ x>>30) * 0xbf58476d1ce4e5b9
	x = (x ^ x>>27) * 0x94d049bb133111eb
	return x ^ x>>31
}

func (s space) pick(label, seq, slot, lo, hi int) int {
	x := uint64(s) ^ (uint64(label) * step)
	x ^= uint64(uint32(seq))*0xe7037ed1a0b428db + 0x8f3907f7b2b80c35
	x ^= uint64(slot)*0x589965cc75374cc3 + 0x33a213ec50ffe2e9
	y := mix(x)
	return lo + int(uint64(uint32(y^y>>32))%uint64(hi-lo+1))
}

func (s space) field(label, lo, hi int) int { return s.pick(label, 0, 0, lo, hi) }

type layout struct {
	gap, swaps, chunks, writes space
	low, high                  int
	printable, total           int
	few, many                  int
	lead                       []byte
}

func (l *layout) weight(seq int) int {
	return (8*l.gap.pick(1, seq, 0, l.few, l.many) + 50) / 100
}

// 概率模型只需要知道填充字节是否可打印，或其中有几个 1。
// 旋转不改变置位数，因此 Popcount 模式不必构造字节表。
func (l *layout) fill(seq, n int) []byte {
	v := make([]byte, n)
	if l.total == 0 {
		w := byte(l.weight(seq))
		for i := range v {
			v[i] = w
		}
		return v
	}
	state := uint64(l.gap) ^ (uint64(uint32(seq))*domain + 0xb57de1f3f82cb33f) ^ (uint64(n)*0x165667b19e3779f9 + 0x0d4cd3e7b14a36d7)
	for i := 0; i < n; i += 8 {
		state += step
		word := mix(state)
		for j := i; j < min(i+8, n); j++ {
			if int(byte(word))%l.total < l.printable {
				v[j] = 1
			}
			word >>= 8
		}
	}
	return v
}

func describe(key []byte, ascii bool) *layout {
	const tag = "\x8d\x41\xa7\x13\x5c\xe2\x09\xbb\x70\x2f\xd6\x94\x33\x18\xc0\x6e\x4a\x91\x25\xfd\xb8\x03\x77\xac"
	var input [len(tag) + 48]byte
	copy(input[:], tag)
	copy(input[len(tag):], key)
	digest := blake2b.Sum256(input[:len(tag)+len(key)])
	u := binary.LittleEndian.Uint64
	base := u(digest[:]) ^ (u(digest[8:]) + step) ^ bits.RotateLeft64(u(digest[16:]), 17) ^ bits.RotateLeft64(u(digest[24:]), -11)
	ns := func(label, seed uint64) space {
		return space(mix(base ^ (label * domain) ^ (seed + 0xa0761d6478bd642f)))
	}
	g := ns(5, 0xb46c2e7d9a1538f1)
	family := g.field(6, 0, 3)
	if ascii && family != 1 || !ascii && family != 0 {
		return nil
	}
	low := g.field(7, 24, 160)
	high := min(maxPad, low+g.field(8, 160, 960))
	if high < 350 {
		return nil
	}
	l := layout{low: low, high: high, gap: ns(0, 0x5d9217c083e64ab9)}
	if ascii {
		l.printable = g.pick(6, 0, 1, 24, 128)
		l.total = l.printable + g.pick(6, 0, 2, 16, 96) + g.pick(6, 0, 3, 16, 96)
		if (256/l.total)*l.printable+min(256%l.total, l.printable) < 200 {
			return nil
		}
	} else {
		l.few, l.many = g.field(12, 24, 41), g.field(13, 58, 76)
		a, b := l.weight(-1), l.weight(0)
		if max(a, b) > 2 && min(a, b) < 6 {
			return nil
		}
	}
	l.swaps = ns(16, 0xc9f4260b7d1e835a)
	l.markLead(ns(3, 0x3e8a91b52740f6cd))
	if ascii {
		for _, v := range l.lead[:6] {
			if v != 1 {
				return nil
			}
		}
	}
	l.chunks = ns(21, 0x62d0b5e19c4a783f)
	l.writes = ns(28, 0x917b3c48e6a205d4)
	return &l
}

func (l *layout) prefix(seq, slot, lo, hi int) int {
	a := l.gap.pick(14, 0, slot, lo, hi)
	b := min(128, a+l.gap.pick(15, 0, slot, 16, 160))
	return l.gap.pick(33, seq, slot, a, b)
}

func (l *layout) markLead(s space) {
	n := 16 + l.prefix(0, 0x7053, 16, 96)
	l.lead = l.fill(-1, n)
	var order [144]byte
	for i := range n {
		order[i] = byte(i)
	}
	shuffle := s ^ 0xdaa66d2c7ddf743f
	for r := range l.swaps.pick(17, 0, 0x51a7, 1, 4) {
		for i := range n {
			j := shuffle.pick(0, 0x51a7+r, i, i, n-1)
			order[i], order[j] = order[j], order[i]
		}
	}
	for _, i := range order[:16] {
		l.lead[i] = variable
	}
}

func (l *layout) firstSize() int {
	c := l.chunks
	initial := c.field(22, 512, 1460)
	limit := min(initial, c.pick(22, 0, 0xf17c, 256, 768))
	if c.field(21, 0, 2) == 2 {
		d := min(182, c.field(25, 16, 192))
		limit = min(limit, initial+c.pick(39, 0, initial, -d, d))
	}
	return limit
}

func (l *layout) extra(seq, length int) int {
	if length >= 1460 {
		return 0
	}
	w := l.writes
	target := w.pick(31, 0, seq, 360, 1460)
	if w.field(28, 0, 2) == 2 {
		d := w.field(32, 8, 96)
		target += w.pick(36, seq, 0, -d, d)
	}
	delta := min(maxPad, length*w.pick(28, 0, 0x504c, 8, 48)/100)
	if w.pick(35, seq, delta, 0, 1) == 0 {
		target += delta
	} else if target > delta/2 {
		target -= delta / 2
	}
	for target < length {
		next := w.pick(30, 0, w.pick(37, seq, target, 0, 7), 320, 1460)
		if next <= target {
			target += l.high
		} else {
			target = next
		}
	}
	return min(maxPad, target-length)
}

func (l *layout) assign(seq int, pad, data []byte) {
	s := l.swaps
	mode := s.field(16, 0, 2)
	block := s.field(20, 8, 64)
	end := min(len(pad), len(data))
	for r := range s.field(17, 1, 3) {
		stride := s.field(18, 2, 13) + r
		offset := s.field(19, 0, 15)
		if mode == 2 {
			offset += s.pick(3, seq, r, 0, stride-1)
		}
		for i := range end {
			flip := i%stride == offset%stride
			if mode == 1 {
				flip = i/block < end/block && (i/block)%2 == r%2
			}
			if flip {
				pad[i], data[i] = data[i], pad[i]
			}
		}
	}
}

func (l *layout) sample(size int) []byte {
	out := append([]byte(nil), l.lead...)
	// 三个规定长度最多占两个记录，后续字节不在采样窗口内。
	first := min(size, l.firstSize())
	for seq, n := range []int{first, size - first} {
		if n == 0 || len(out) >= sampleSize {
			break
		}
		prefix := l.prefix(seq, 0, 8, 80)
		pad := l.gap.pick(34, seq, n, l.low, l.high)
		cost := prefix + 23 + pad + n + 16
		if seq == 0 {
			cost += len(l.lead)
		}
		pad += l.extra(seq, cost)
		if seq == 0 {
			pad = max(pad, max(192, (n+57)/3)+16-len(l.lead)-prefix)
		}
		out = append(out, l.fill(seq, prefix)...)
		for range 23 {
			out = append(out, variable)
		}
		counts := l.fill(seq, pad)
		body := make([]byte, n+16)
		for i := range body {
			body[i] = variable
		}
		l.assign(seq, counts, body)
		out = append(out, counts...)
		out = append(out, body...)
	}
	return out[:min(len(out), sampleSize)]
}
