package sub2api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/connector"
)

func TestGetUpstreamMonitorsReadsExistingResults(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/channel-monitors", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer access-token" {
			t.Fatalf("authorization = %q", got)
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"items":[{"id":7,"name":"OpenAI 主线","provider":"openai","group_name":"默认","primary_model":"gpt-5","primary_status":"operational","primary_latency_ms":812,"primary_ping_latency_ms":35,"availability_7d":99.8,"extra_models":[{"model":"gpt-4.1","status":"failed","latency_ms":null}],"timeline":[{"status":"operational","latency_ms":812,"ping_latency_ms":35,"checked_at":"2026-08-08T01:02:03Z"}]}]}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	info, err := New().GetUpstreamMonitors(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{AccessToken: "access-token"})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Items) != 1 || info.Items[0].PrimaryStatus != "operational" || info.Items[0].PrimaryLatencyMs == nil || *info.Items[0].PrimaryLatencyMs != 812 {
		t.Fatalf("unexpected info: %#v", info)
	}
	want := time.Date(2026, 8, 8, 1, 2, 3, 0, time.UTC)
	if got := info.Items[0].Timeline[0].CheckedAt; !got.Equal(want) {
		t.Fatalf("checked_at = %v, want %v", got, want)
	}
}
