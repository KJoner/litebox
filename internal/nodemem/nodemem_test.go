package nodemem

import (
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestParseEffectiveLimit(t *testing.T) {
	cases := []struct {
		name, out, source string
		mb                int
	}{
		// 一台正好 128 MiB 的 KVM:MemTotal 已经扣掉内核占的部分,上限要按物理内存算。
		{"KVM 128M", "memtotal_kb 110592\niomem 00001000-0009fbff\niomem 00100000-07fdffff\n", SourcePhysical, 128},
		// LXC:lxcfs 给的 MemTotal 就是限制(商家的 128MB 是 128,000,000 字节),iomem 是宿主机的。
		{"LXC 122M", "memtotal_kb 125000\niomem 00001000-0009ffff\niomem 00100000-3ffdffff\n", SourceMemInfo, 122},
		// Docker / 没有 lxcfs 的容器:MemTotal 与 iomem 都是宿主机的,上限在 cgroup v2。
		{"cgroup v2", "memtotal_kb 16000000\niomem 00000000-00000000\ncgroup 134217728\n", SourceCgroup, 128},
		{"cgroup v2 差一点", "memtotal_kb 16000000\ncgroup 134217727\n", SourceCgroup, 127},
		{"cgroup max", "memtotal_kb 262144\ncgroup max\n", SourceMemInfo, 256},
		// cgroup v1 没限制时是一个接近 2^63 的数。
		{"cgroup v1 无限制", "memtotal_kb 262144\ncgroup 9223372036854771712\n", SourceMemInfo, 256},
		{"服务自己的 MemoryMax 更小", "memtotal_kb 524288\ncgroup max\ncgroup 100663296\n", SourceCgroup, 96},
		{"OpenVZ 6", "memtotal_kb 33554432\nphyspages 32768\n", SourceOpenVZ, 128},
		{"OpenVZ 无限制", "memtotal_kb 262144\nphyspages 9223372036854775807\n", SourceMemInfo, 256},
		{"读不到", "cgroup 134217728\n", "", 0},
		// 非 root 读到的 iomem 全是 0。
		{"iomem 全 0", "memtotal_kb 262144\niomem 00000000-00000000\n", SourceMemInfo, 256},
	}
	for _, c := range cases {
		if got := Parse(c.out); got.MB != c.mb || got.Source != c.source {
			t.Errorf("%s:得到 %+v,应当是 %d / %s", c.name, got, c.mb, c.source)
		}
	}
}

func TestWireGuardInboundBlockBoundary(t *testing.T) {
	for mb, blocked := range map[int]bool{0: false, 64: true, 122: true, 127: true, 128: false, 256: false} {
		if got := WireGuardInboundBlock(mb) != ""; got != blocked {
			t.Errorf("%d MiB:blocked=%v,应当是 %v", mb, got, blocked)
		}
	}
	if msg := WireGuardInboundBlock(64); !strings.Contains(msg, "64 MiB") || !strings.Contains(msg, "128 MiB") {
		t.Errorf("原因里要写清实际值与门槛:%s", msg)
	}
}

// Agent 在本机读的与面板经 SSH 跑脚本读的必须是同一种格式。
func TestCollectMatchesScriptFormat(t *testing.T) {
	files := map[string]string{
		"/proc/meminfo":             "MemTotal:         110592 kB\nMemFree:  1000 kB\nSwapTotal: 999999 kB\n",
		"/proc/iomem":               "00000000-00000fff : Reserved\n00001000-0009fbff : System RAM\n00100000-07fdffff : System RAM\n  01000000-01a00000 : Kernel code\n",
		"/sys/fs/cgroup/memory.max": "max\n",
		"/proc/user_beancounters":   "Version: 2.5\n       physpages  1 2 0 9223372036854775807 0\n",
		"/sys/fs/cgroup/system.slice/litebox-singbox.service/memory.max": "max\n",
	}
	out := Collect(func(p string) ([]byte, error) {
		if s, ok := files[p]; ok {
			return []byte(s), nil
		}
		return nil, errors.New("没有")
	}, "litebox-singbox")
	if got := Parse(out); got.MB != 128 || got.Source != SourcePhysical {
		t.Errorf("得到 %+v(%q)", got, out)
	}
}

// 脚本本身能在 sh 下跑完(语法与引号);在 Linux 上顺带核对读得出本机的内存。
func TestScriptRuns(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("没有 sh")
	}
	out, err := exec.Command(sh, "-c", Script, "litebox-nodemem", "litebox-singbox").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if runtime.GOOS == "linux" && Parse(string(out)).MB <= 0 {
		t.Errorf("读不出本机内存:%s", out)
	}
}
