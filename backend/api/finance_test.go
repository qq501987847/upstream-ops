package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/gin-gonic/gin"
)

func TestFinanceLedgerSummarizesEntriesByPlatform(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	finance := storage.NewFinance(db)
	totalCost := 12.5
	if err := channels.Create(&storage.Channel{
		Name: "platform-a", Type: storage.ChannelTypeSub2API, SiteURL: "https://a.example.com",
		Username: "user", PasswordCipher: "cipher", TotalCost: &totalCost,
	}); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	entries := []storage.FinanceEntry{
		{ChannelID: ptrUint(1), Kind: storage.FinanceEntryRecharge, Amount: 100, Currency: "CNY", OccurredAt: time.Now()},
		{ChannelID: ptrUint(1), Kind: storage.FinanceEntryIncome, Amount: 25, Currency: "CNY", OccurredAt: time.Now()},
		{ChannelID: ptrUint(1), Kind: storage.FinanceEntryExpense, Amount: 5, Currency: "CNY", OccurredAt: time.Now()},
		{Kind: storage.FinanceEntryRefund, Amount: 10, Currency: "CNY", OccurredAt: time.Now()},
	}
	for i := range entries {
		if err := finance.Create(&entries[i]); err != nil {
			t.Fatalf("create entry: %v", err)
		}
	}

	r := gin.New()
	registerFinance(r.Group("/api"), &Deps{Channels: channels, Finance: finance})
	req := httptest.NewRequest(http.MethodGet, "/api/finance", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var response struct {
		Data struct {
			Entries  []storage.FinanceEntry  `json:"entries"`
			Summary  financeSummary          `json:"summary"`
			Channels []financeChannelSummary `json:"channels"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Data.Entries) != 4 {
		t.Fatalf("entries = %d, want 4", len(response.Data.Entries))
	}
	if got := response.Data.Summary; got.Recharge != 100 || got.Income != 25 || got.Expense != 5 || got.Refund != 10 || got.NetCashFlow != -70 || got.TotalCost != 12.5 {
		t.Fatalf("summary = %#v", got)
	}
	if len(response.Data.Channels) != 2 || response.Data.Channels[0].ChannelName != "platform-a" || response.Data.Channels[0].Recharge != 100 || response.Data.Channels[0].TotalCost != 12.5 {
		t.Fatalf("channel summaries = %#v", response.Data.Channels)
	}
}

func TestCreateFinanceRejectsInvalidAmount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openTestDB(t)
	r := gin.New()
	registerFinance(r.Group("/api"), &Deps{Channels: storage.NewChannels(db), Finance: storage.NewFinance(db)})
	req := httptest.NewRequest(http.MethodPost, "/api/finance", bytes.NewBufferString(`{"kind":"recharge","amount":0}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestCreateFinanceStoresWeChatPaymentMethod(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	if err := channels.Create(&storage.Channel{Name: "platform-a", Type: storage.ChannelTypeSub2API, SiteURL: "https://a.example.com", Username: "user", PasswordCipher: "cipher"}); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	r := gin.New()
	registerFinance(r.Group("/api"), &Deps{Channels: channels, Finance: storage.NewFinance(db)})
	req := httptest.NewRequest(http.MethodPost, "/api/finance", bytes.NewBufferString(`{"channel_id":1,"kind":"income","amount":88.5,"currency":"CNY","payment_method":"wechat"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var response struct {
		Data storage.FinanceEntry `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Data.Kind != storage.FinanceEntryIncome || response.Data.PaymentMethod != storage.FinancePaymentWeChat {
		t.Fatalf("entry = %#v", response.Data)
	}
}
