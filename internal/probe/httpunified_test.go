package probe

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/litebox/litebox/internal/netprobe"
)

// HTTP(S) 统一延迟:目标库的身份与校验、交给辅助程序的参数、统计口径与预算。
// 全部对着真 SQLite + 假执行器跑,不连任何节点、不连任何外部地址。

func unifiedIn(name, url string) PublicInput {
	return PublicInput{Name: name, Protocol: ProtoHTTP, HTTPMode: HTTPUnified, URL: url, Family: FamilyV4}
}

func TestUnifiedPublicTargetIdentity(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// 没填地址用默认的 generate_204;口径与方式都跟着走。
	u := e.addPublic(t, unifiedIn("统一延迟", ""))
	if u.URL != netprobe.DefaultUnifiedURL || u.HTTPMode != HTTPUnified || u.Metric != MetricHTTPUnified ||
		u.Host != "www.gstatic.com" || u.Port != 443 {
		t.Fatalf("%+v", u)
	}
	// 同一个 URL 两种方式各登记一个:量的不是同一个东西,不算重复。
	r := e.addPublic(t, httpIn("请求响应", netprobe.DefaultUnifiedURL))
	if r.HTTPMode != HTTPRequest || r.Metric != MetricHTTP {
		t.Fatalf("%+v", r)
	}
	if _, err := e.store.CreatePublic(ctx, unifiedIn("又一个", netprobe.DefaultUnifiedURL)); !errors.Is(err, ErrPublicDuplicate) {
		t.Fatalf("同 URL 同方式应当重复: %v", err)
	}
	// 方式创建后不可改;编辑时不带方式表示保持原样。
	in := httpIn("统一延迟", netprobe.DefaultUnifiedURL)
	in.HTTPMode = HTTPRequest
	if _, err := e.store.UpdatePublic(ctx, u.ID, in); !errors.Is(err, ErrPublicImmutable) {
		t.Fatalf("改方式应当被拒绝: %v", err)
	}
	in.HTTPMode = ""
	in.IntervalSec = 120
	got, err := e.store.UpdatePublic(ctx, u.ID, in)
	if err != nil || got.HTTPMode != HTTPUnified || got.IntervalSec != 120 {
		t.Fatalf("保持方式: %v %+v", err, got)
	}
	if _, err := e.store.CreatePublic(ctx, PublicInput{Name: "x", Protocol: ProtoHTTP, HTTPMode: "FAST",
		URL: "https://www.example.com/", Family: FamilyV4}); err == nil || !strings.Contains(err.Error(), "HTTP 方式") {
		t.Fatalf("不认识的方式: %v", err)
	}
	// 非 HTTP 目标的方式恒为 REQUEST(迁移里的 CHECK 也只放这一种)。
	tcp, err := e.store.CreatePublic(ctx, PublicInput{Name: "tcp", Protocol: ProtoTCP, HTTPMode: HTTPUnified,
		Host: "www.example.com", Port: 443, Family: FamilyV4})
	if err != nil || tcp.HTTPMode != HTTPRequest || tcp.Metric != MetricConnect {
		t.Fatalf("TCP: %v %+v", err, tcp)
	}
	// 数据库那一层同样拦着:非 HTTP 的序列写不进 UNIFIED。
	if _, err := e.store.db.ExecContext(ctx, `UPDATE probe_public_targets SET http_mode = 'UNIFIED' WHERE id = ?`, tcp.ID); err == nil {
		t.Fatal("CHECK 应当拦下非 HTTP 目标的统一延迟")
	}
}

// 交给辅助程序的是统一延迟;不支持连接复用记成没测出来(进失败率、写明原因),不退回成请求响应耗时。
func TestUnifiedOutboundRun(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	n := e.addNode(t, "n1", "192.0.2.1")
	p := e.addPublic(t, unifiedIn("gstatic", ""))
	if err := e.store.SetPublicScope(ctx, p.ID, ScopeAll, nil); err != nil {
		t.Fatal(err)
	}
	s := e.series(t, n, p.ID)
	if s == nil || s.HTTPMode != HTTPUnified || s.Metric != MetricHTTPUnified {
		t.Fatalf("序列: %+v", s)
	}
	answers := []netprobe.Result{
		{Status: netprobe.StatusOK, Sent: 1, Received: 1, RTTUs: 3400, MinUs: 3200, MaxUs: 4100, HTTPStatus: 204, WarmUs: 26100},
		{Status: netprobe.StatusError, Sent: 1, Error: "第 1 次采样:目标不支持连接复用:服务端在第一次响应之后关闭了连接"},
		{Status: netprobe.StatusOK, Sent: 1, Received: 1, RTTUs: 3600, MinUs: 3300, MaxUs: 3900, HTTPStatus: 204, WarmUs: 25000},
	}
	i := 0
	var sent []netprobe.Target
	en := e.outbound(&fakeRunner{answer: func(tg netprobe.Target) netprobe.Result {
		sent = append(sent, tg)
		return answers[i]
	}})
	for i = 0; i < len(answers); i++ {
		en.RunOnce(ctx)
		e.clock = e.clock.Add(time.Minute)
	}
	if len(sent) != len(answers) || sent[0].Protocol != netprobe.ProtoHTTP || sent[0].HTTPMode != netprobe.HTTPModeUnified ||
		sent[0].URL != netprobe.DefaultUnifiedURL {
		t.Fatalf("交给辅助程序的目标不对: %+v", sent)
	}
	sums, err := e.store.Summaries(ctx, mustList(t, e), SummaryContext{Config: e.cfg, Gate: mustGate(t, e.store)}, e.clock)
	if err != nil {
		t.Fatal(err)
	}
	h := sums[0].H1
	if sums[0].Target.Metric != MetricHTTPUnified || h.Attempts != 3 || h.Failures != 1 ||
		h.RTTAvgMs == nil || *h.RTTAvgMs != 3.5 {
		t.Fatalf("统计: %+v rtt=%v", h, deref(h.RTTAvgMs))
	}
	hist, err := e.store.History(ctx, sums[0].Target, Range24h, e.clock)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist.Failures) != 1 || hist.Failures[0].Label != "没测出统一延迟" ||
		!strings.Contains(hist.Failures[0].Error, "不支持连接复用") {
		t.Fatalf("历史异常: %+v", hist.Failures)
	}
}

func TestUnifiedBudgetAndLabels(t *testing.T) {
	u := PublicTarget{Protocol: ProtoHTTP, HTTPMode: HTTPUnified, TCPMode: TCPConnect, Count: 4}
	// 对方实际收到的是预热加三次采样:预算按 4 次预占、按 4 次结算,没发起的一次都不算。
	if attemptsOf(u) != 1+netprobe.UnifiedSamples ||
		spentOf(u, Result{Status: StatusOK, Sent: 1, Received: 1}) != 1+netprobe.UnifiedSamples ||
		spentOf(u, Result{Status: StatusTimeout, Sent: 1}) != 1+netprobe.UnifiedSamples ||
		spentOf(u, Result{Status: StatusDNSError}) != 0 {
		t.Fatal("统一延迟的预算")
	}
	if spentOf(PublicTarget{Protocol: ProtoHTTP, HTTPMode: HTTPRequest}, Result{Status: StatusOK, Sent: 1, Received: 1}) != 1 {
		t.Fatal("请求响应仍按一次算")
	}
	if MetricHTTPUnified.RateName() != "统一延迟失败率" || MetricHTTPUnified.MethodLabel() != "HTTP(S) 统一延迟" ||
		StatusOK.LabelFor(MetricHTTPUnified) != "测出统一延迟" {
		t.Fatal("口径名")
	}
	if MetricOf(ProtoHTTP, TCPConnect, HTTPRequest) != MetricHTTP || MetricOf(ProtoHTTP, TCPConnect, "") != MetricHTTP ||
		MetricOf(ProtoTCP, TCPConnect, HTTPUnified) != MetricConnect {
		t.Fatal("MetricOf")
	}
	if ht := helperTarget(7, PublicTarget{Protocol: ProtoHTTP, HTTPMode: HTTPRequest, URL: "https://www.example.com/"}); ht.HTTPMode != "" {
		t.Fatalf("请求响应不带方式(旧辅助程序也认): %+v", ht)
	}
	r := fromHelper(netprobe.Result{Status: netprobe.StatusOK, Sent: 1, Received: 1, RTTUs: 3400, MinUs: 3000, MaxUs: 4000,
		HTTPStatus: 204, WarmUs: 26100})
	if r.Warm != 26100*time.Microsecond || r.RTT != 3400*time.Microsecond {
		t.Fatalf("%+v", r)
	}
	state, detail := verifyOfTrial(r, MetricHTTPUnified, "n1")
	if state != "OK" || !strings.Contains(detail, "3.4 ms") || !strings.Contains(detail, "首次请求含建连 26.1 ms") {
		t.Fatalf("试测: %s %s", state, detail)
	}
}

func TestImportUnifiedRows(t *testing.T) {
	e := newEnv(t)
	lib := NewLibrary(e.store, nil, nil)
	text := "http_mode,url\nUNIFIED,\nunified,https://www.example.com/a\n,https://www.example.com/a\n"
	res, err := lib.Import(context.Background(), text, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Created != 3 {
		t.Fatalf("%+v", res)
	}
	modes := map[string]HTTPMode{}
	pubs, _ := e.store.ListPublic(context.Background())
	for _, p := range pubs {
		modes[p.URL+"|"+string(p.HTTPMode)] = p.HTTPMode
	}
	for _, k := range []string{netprobe.DefaultUnifiedURL + "|UNIFIED", "https://www.example.com/a|UNIFIED", "https://www.example.com/a|REQUEST"} {
		if _, ok := modes[k]; !ok {
			t.Errorf("少了 %s: %v", k, modes)
		}
	}
	res, err = lib.Import(context.Background(), text, false)
	if err != nil || res.Dups != 3 {
		t.Fatalf("再导入一次应当全部重复: %v %+v", err, res)
	}
}
