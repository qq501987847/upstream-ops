package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/crypto"
	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/gin-gonic/gin"
)

func TestGatewayKeyConcurrencyCanBeConfigured(t *testing.T) {
	db := openGatewayTestDB(t)
	groups := storage.NewGatewayGroups(db)
	keys := storage.NewGatewayKeys(db)
	group := &storage.GatewayGroup{
		Name:              "key-concurrency-group",
		Status:            storage.GatewayGroupStatusActive,
		RateSortDirection: "asc",
	}
	if err := groups.Create(group); err != nil {
		t.Fatalf("create group: %v", err)
	}
	cipher, err := crypto.NewCipher("key-concurrency-test-secret")
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	svc := NewService(groups, keys, storage.NewGatewayRoutes(db), nil, nil, nil, nil, cipher, nil)

	created, err := svc.CreateKey(CreateKeyInput{
		GroupID: group.ID, Name: "key-concurrency-test", Concurrency: 2,
	})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	if created.Key.Concurrency != 2 {
		t.Fatalf("created concurrency=%d", created.Key.Concurrency)
	}
	nextLimit := 3
	updated, err := svc.UpdateKey(created.Key.ID, UpdateKeyInput{Concurrency: &nextLimit})
	if err != nil {
		t.Fatalf("update key: %v", err)
	}
	if updated.Concurrency != 3 {
		t.Fatalf("updated concurrency=%d", updated.Concurrency)
	}
	invalid := -1
	if _, err := svc.UpdateKey(created.Key.ID, UpdateKeyInput{Concurrency: &invalid}); err == nil {
		t.Fatal("negative concurrency should be rejected")
	}
}

func TestGatewayKeyConcurrencyRejectsSecondInFlightRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	started := make(chan struct{})
	releaseUpstream := make(chan struct{})
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["model"] != "vendor-real" {
			http.Error(w, "unexpected upstream request", http.StatusBadRequest)
			return
		}
		if upstreamCalls.Add(1) == 1 {
			close(started)
			<-releaseUpstream
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl_1","model":"vendor-real","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(upstream.Close)

	svc := newGeminiGatewayTestService(t, upstream.URL)
	key, err := svc.Keys.FindByName("gemini-client")
	if err != nil {
		t.Fatalf("find test key: %v", err)
	}
	key.Concurrency = 1
	if err := svc.Keys.Update(key); err != nil {
		t.Fatalf("set concurrency: %v", err)
	}
	r := gin.New()
	RegisterPublicWithoutRoot(r, svc)

	firstRec := httptest.NewRecorder()
	firstReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"client-alias","messages":[{"role":"user","content":"hello"}]}`))
	firstReq.Header.Set("Authorization", "Bearer "+geminiTestKey)
	firstDone := make(chan struct{})
	go func() {
		r.ServeHTTP(firstRec, firstReq)
		close(firstDone)
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not reach upstream")
	}

	secondRec := httptest.NewRecorder()
	secondReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"client-alias","messages":[{"role":"user","content":"second"}]}`))
	secondReq.Header.Set("Authorization", "Bearer "+geminiTestKey)
	r.ServeHTTP(secondRec, secondReq)
	if secondRec.Code != http.StatusTooManyRequests || !strings.Contains(secondRec.Body.String(), "concurrency limit") {
		t.Fatalf("second request status=%d body=%s", secondRec.Code, secondRec.Body.String())
	}

	close(releaseUpstream)
	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not finish")
	}
	if firstRec.Code != http.StatusOK {
		t.Fatalf("first request status=%d body=%s", firstRec.Code, firstRec.Body.String())
	}

	thirdRec := httptest.NewRecorder()
	thirdReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"client-alias","messages":[{"role":"user","content":"third"}]}`))
	thirdReq.Header.Set("Authorization", "Bearer "+geminiTestKey)
	r.ServeHTTP(thirdRec, thirdReq)
	if thirdRec.Code != http.StatusOK {
		t.Fatalf("released slot status=%d body=%s", thirdRec.Code, thirdRec.Body.String())
	}
}
