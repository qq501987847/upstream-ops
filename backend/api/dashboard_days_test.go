package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/gin-gonic/gin"
)

// trendResponseLen 请求趋势接口并返回 data 数组长度。
func trendResponseLen(t *testing.T, r *gin.Engine, path string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
	return len(resp.Data)
}

// TestDashboardTrendDaysClamped days 参数超上限时收敛到 365，非法值回退默认 7 天，
// 防止恶意/误传的超大 days 触发全表聚合并撑爆响应。
func TestDashboardTrendDaysClamped(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openTestDB(t)
	rates := storage.NewRates(db)

	// 各埋一条今天的采样：趋势非空时才会按窗口补齐每天一条
	now := time.Now()
	if err := rates.AppendBalance(&storage.BalanceSnapshot{ChannelID: 1, Balance: 12.5, SampledAt: now}); err != nil {
		t.Fatalf("seed balance: %v", err)
	}
	if err := rates.AppendCost(&storage.CostSnapshot{ChannelID: 1, TodayCost: 3.25, SampledAt: now}); err != nil {
		t.Fatalf("seed cost: %v", err)
	}

	r := gin.New()
	api := r.Group("/api")
	registerDashboard(api, &Deps{Rates: rates})

	for _, endpoint := range []string{"balance-trend", "cost-trend"} {
		base := fmt.Sprintf("/api/dashboard/%s", endpoint)
		if got := trendResponseLen(t, r, base+"?days=999999"); got != maxTrendDays {
			t.Errorf("%s days=999999 应收敛为 %d 天，实际 %d", endpoint, maxTrendDays, got)
		}
		if got := trendResponseLen(t, r, base+"?days=366"); got != maxTrendDays {
			t.Errorf("%s days=366 应收敛为 %d 天，实际 %d", endpoint, maxTrendDays, got)
		}
		if got := trendResponseLen(t, r, base+"?days=30"); got != 30 {
			t.Errorf("%s days=30 应保持 30 天，实际 %d", endpoint, got)
		}
		if got := trendResponseLen(t, r, base+"?days=-3"); got != 7 {
			t.Errorf("%s days=-3 应回退 7 天，实际 %d", endpoint, got)
		}
		if got := trendResponseLen(t, r, base); got != 7 {
			t.Errorf("%s 缺省应为 7 天，实际 %d", endpoint, got)
		}
	}
}
