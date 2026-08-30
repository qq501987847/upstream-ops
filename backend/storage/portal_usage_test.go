package storage

import (
	"testing"
	"time"
)

func TestPortalUsageIncludesRolling24HourRequestCount(t *testing.T) {
	db := openTestDB(t)
	usage := NewGatewayUsageLogs(db)
	now := time.Now()
	rows := []GatewayUsageLog{
		{GatewayKeyID: 7, RequestID: "inside", RequestedModel: "model-a", Success: true, CreatedAt: now.Add(-23 * time.Hour)},
		{GatewayKeyID: 7, RequestID: "outside", RequestedModel: "model-a", Success: true, CreatedAt: now.Add(-25 * time.Hour)},
		{GatewayKeyID: 8, RequestID: "other-key", RequestedModel: "model-a", Success: true, CreatedAt: now.Add(-time.Hour)},
	}
	for i := range rows {
		if err := usage.Create(&rows[i]); err != nil {
			t.Fatalf("create usage row %d: %v", i, err)
		}
	}

	got, err := usage.PortalUsage(7, now.Add(-90*24*time.Hour), now, 0)
	if err != nil {
		t.Fatalf("portal usage: %v", err)
	}
	if got.Summary.TotalRequests != 2 {
		t.Fatalf("total requests = %d, want 2", got.Summary.TotalRequests)
	}
	if got.Summary.Last24hRequests != 1 {
		t.Fatalf("last 24h requests = %d, want 1", got.Summary.Last24hRequests)
	}
}
