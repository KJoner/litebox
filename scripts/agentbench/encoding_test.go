package main

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/litebox/litebox/internal/agentproto"
	"google.golang.org/protobuf/encoding/protowire"
)

// 仅比较相同动态字段的编码成本。测试用固定合成样本，不给 Agent 引入 protobuf 运行时。
func BenchmarkMetricEncoding(b *testing.B) {
	f := agentproto.Frame{
		Node: 12, Session: 1000000001, Seq: 1000123456, Time: 1800000000000, Period: 5, RSS: 6200,
		CPU: 12.34, Memory: 131072, Used: 32768, Swap: 65536, SwapUsed: 1024, Disk: 1048576, DiskUsed: 524288,
		Load: 0.14, Uptime: 1000000, TCP: 36, UDP: 4, Rx: 234567890123, Tx: 123456789012,
		RxRate: 8192, TxRate: 1048576, RxPeak: 32768, TxPeak: 2097152, Interval: 5001, Degraded: 16,
	}
	for _, codec := range []struct {
		name   string
		encode func(agentproto.Frame) []byte
	}{
		{"json", func(f agentproto.Frame) []byte {
			v, err := json.Marshal(f)
			if err != nil {
				b.Fatal(err)
			}
			return v
		}},
		{"protobuf-wire", func(f agentproto.Frame) []byte {
			out := make([]byte, 0, 160)
			fields := [...]int64{f.Node, f.Session, f.Seq, f.Time, int64(f.Period), f.RSS, f.Memory, f.Used, f.Swap, f.SwapUsed, f.Disk, f.DiskUsed, f.Uptime, f.TCP, f.UDP, f.Rx, f.Tx, f.RxRate, f.TxRate, f.RxPeak, f.TxPeak, f.Interval, int64(f.Degraded)}
			for i, n := range fields {
				out = protowire.AppendTag(out, protowire.Number(i+1), protowire.VarintType)
				out = protowire.AppendVarint(out, uint64(n))
			}
			for i, n := range []float64{f.CPU, f.Load} {
				out = protowire.AppendTag(out, protowire.Number(len(fields)+i+1), protowire.Fixed64Type)
				out = protowire.AppendFixed64(out, math.Float64bits(n))
			}
			return out
		}},
	} {
		b.Run(codec.name, func(b *testing.B) {
			b.ReportAllocs()
			var v []byte
			for b.Loop() {
				v = codec.encode(f)
			}
			b.ReportMetric(float64(len(v)), "bytes/frame")
		})
	}
}
