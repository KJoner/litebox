package snellprofile

import (
	"context"
	"crypto/rand"
	"errors"
	"math/bits"
	"time"
)

const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// 串行筛选，避免集中创建入口时挤占主控 CPU。排队时间也计入超时。
var slots = make(chan struct{}, 1)

var ErrExhausted = errors.New("Snell PSK 筛选未命中，请重试或选择普通随机")

func Generate(ctx context.Context, ascii bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return search(ctx, ascii, 500000)
}

func search(ctx context.Context, ascii bool, limit int) (string, error) {
	var entropy [4096]byte
	var key [48]byte
	at := len(entropy)
	for attempt := 0; attempt < limit; attempt++ {
		if attempt%128 == 0 && ctx.Err() != nil {
			return "", ctx.Err()
		}
		for i := 0; i < len(key); {
			if at == len(entropy) {
				rand.Read(entropy[:])
				at = 0
			}
			b := entropy[at]
			at++
			if b < 248 {
				key[i] = alphabet[int(b)%len(alphabet)]
				i++
			}
		}
		if l := describe(key[:], ascii); l != nil && l.accept(ascii) {
			return string(key[:]), nil
		}
	}
	return "", ErrExhausted
}

func (l *layout) accept(ascii bool) bool {
	for _, size := range []int{21, 538, 1200} {
		if !ascii && size == 1200 {
			break
		}
		mask := l.sample(size)
		var noise [sampleSize]byte
		for range 20 {
			rand.Read(noise[:len(mask)])
			if !passes(mask, noise[:], size, ascii) {
				return false
			}
		}
	}
	return true
}

func passes(mask, noise []byte, size int, ascii bool) bool {
	sum, run, longest := 0, 0, 0
	for i, v := range mask {
		if !ascii {
			if v == variable {
				v = byte(bits.OnesCount8(noise[i]))
			}
			sum += int(v)
			continue
		}
		if v == 1 || (v == variable && noise[i] >= 32 && noise[i] <= 126) {
			sum++
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	if !ascii {
		return sum*100 <= 295*len(mask) || sum*100 >= 505*len(mask)
	}
	percent, minRun := 65, 24
	if size == 1200 {
		percent, minRun = 58, 22
	}
	return sum*100 >= percent*len(mask) && longest >= minRun
}
