package snellprofile

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestLimits(t *testing.T) {
	if key, err := search(t.Context(), true, 0); key != "" || !errors.Is(err, ErrExhausted) {
		t.Fatal("应拒绝回退")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Generate(ctx, true); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestThresholds(t *testing.T) {
	for _, tc := range []struct {
		ones, size int
		ok         bool
	}{{64, 538, false}, {65, 538, true}, {58, 1200, true}, {57, 1200, false}} {
		data := make([]byte, 100)
		for i := range tc.ones {
			data[i] = 1
		}
		if passes(data, nil, tc.size, true) != tc.ok {
			t.Fatalf("ASCII %d/%d", tc.size, tc.ones)
		}
	}
	for _, tc := range []struct {
		value byte
		ok    bool
	}{{2, true}, {3, false}, {5, false}, {6, true}} {
		if passes([]byte{tc.value}, nil, 21, false) != tc.ok {
			t.Fatal("置位数阈值错误")
		}
	}
	for _, size := range []int{21, 538, 1200} {
		mask := make([]byte, 100)
		for i := range mask {
			if i%5 != 4 {
				mask[i] = 1
			}
		}
		if passes(mask, nil, size, true) {
			t.Fatal("缺少连续可打印区间")
		}
	}
}

func TestGenerate(t *testing.T) {
	for _, ascii := range []bool{true, false} {
		k, err := Generate(t.Context(), ascii)
		if err != nil || len(k) != 48 || strings.Trim(k, alphabet) != "" {
			t.Fatal("筛选失败", err)
		}
		l := describe([]byte(k), ascii)
		if l == nil {
			t.Fatal("未通过预筛选")
		}
		if ascii {
			for _, v := range l.lead[:6] {
				if v != 1 {
					t.Fatal("首部不满足 6 个固定可打印字节")
				}
			}
		}
	}
}

func BenchmarkGenerate(b *testing.B) {
	for _, ascii := range []bool{true, false} {
		name := "popcount"
		if ascii {
			name = "ascii"
		}
		b.Run(name, func(b *testing.B) {
			misses := 0
			for b.Loop() {
				k, err := Generate(b.Context(), ascii)
				if errors.Is(err, ErrExhausted) {
					misses++
					continue
				}
				if err != nil || len(k) != 48 || strings.Trim(k, alphabet) != "" || describe([]byte(k), ascii) == nil {
					b.Fatal("错误的筛选结果", err)
				}
			}
			b.ReportMetric(float64(misses), "misses")
		})
	}
}
