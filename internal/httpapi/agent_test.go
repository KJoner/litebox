package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/litebox/litebox/internal/agent"
	"github.com/litebox/litebox/internal/agentproto"
	"github.com/litebox/litebox/internal/crypto"
)

func monitorEnv(t *testing.T) (*testEnv, string) {
	t.Helper()
	e := newTestEnv(t, func(opts *Options, _ *crypto.Cipher) {
		opts.Agent = agent.NewService(agent.NewStore(opts.DB), nil, nil)
	})
	if _, err := e.db.Exec(`INSERT INTO nodes (name,host,proxy_port,reality_dest,reality_privkey_encrypted,reality_pubkey,reality_short_id,created_at,updated_at) VALUES ('demo','192.0.2.1',24443,'example.com','x','y','abcd','t','t')`); err != nil {
		t.Fatal(err)
	}
	token, err := e.api.agent.Store().Prepare(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	return e, token
}
func TestAgentMonitorHTTP(t *testing.T) {
	e, token := monitorEnv(t)
	post := func(body any, contentType string, code int) agentproto.Reply {
		t.Helper()
		b, _ := json.Marshal(body)
		r, _ := http.NewRequest("POST", e.server.URL+agentproto.ReportPath, bytes.NewReader(b))
		r.Header.Set("Content-Type", contentType)
		r.Header.Set("Authorization", "Bearer "+token)
		resp, err := e.client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != code {
			t.Fatalf("上报状态码 %d", resp.StatusCode)
		}
		var reply agentproto.Reply
		if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	v1 := agentproto.Report{NodeID: 1, Protocol: 1, BootID: "boot", Samples: []agentproto.Sample{{Seq: 1, CollectedAt: time.Now().UTC().Format(time.RFC3339)}}}
	if r := post(v1, "application/json", 200); r.Accepted != 1 || r.IntervalSeconds != 60 || r.Compact != 0 {
		t.Fatal(r)
	}
	v1.Offer = agentproto.CompactVersion
	v1.Samples[0].Seq = 2
	if r := post(v1, "application/json", 200); r.Accepted != 1 || r.Compact != 1 {
		t.Fatal(r)
	}
	v1.Offer = 0
	f := agentproto.Frame{Node: 1, Session: 2, Seq: 3, Time: time.Now().UnixMilli(), Period: 5}
	post(f, agentproto.MetricsType, 409)
	v1.Frame = &f
	v1.Info = &agentproto.SystemInfo{Session: 2, Network: "eth0"}
	v1.Samples[0] = f.Sample(3)
	if r := post(v1, "application/json", 200); r.IntervalSeconds != 5 || r.Compact != 1 || r.Watch != 0 {
		t.Fatal(r)
	}
	live := map[string]any{"ids": []int{1}, "viewer": "a", "period": 1, "renew": true}
	endpoint := "/api/agent/live"
	resp := e.do(t, "POST", endpoint, live)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatal("未登录不能订阅")
	}
	e.login(t)
	resp = e.do(t, "POST", endpoint, live)
	var items struct {
		Items []agent.Live `json:"items"`
	}
	err := json.NewDecoder(resp.Body).Decode(&items)
	resp.Body.Close()
	if err != nil || len(items.Items) != 1 || items.Items[0].Frame.Seq != 3 {
		t.Fatal(err, items)
	}
	f.Seq++
	f.Time += 1000
	if r := post(f, agentproto.MetricsType, 200); r.Watch != 1 || r.Handled != 1 {
		t.Fatal(r)
	}
	for _, interval := range []int{0, 61, 10} {
		resp = e.do(t, "PUT", "/api/settings", map[string]any{"agent_monitor": map[string]any{"interval": interval, "dynamic": false}})
		resp.Body.Close()
		if (interval == 10) != (resp.StatusCode == 200) {
			t.Fatal(interval, resp.StatusCode)
		}
	}
	e.api.agentPolicy.Store(nil)
	e.api.loadMonitorPolicy()
	f.Seq++
	f.Time += 1000
	if r := post(f, agentproto.MetricsType, 200); r.Watch != 0 || r.IntervalSeconds != 10 {
		t.Fatal(r)
	}
	f.Node = 2
	post(f, agentproto.MetricsType, 401)
}
