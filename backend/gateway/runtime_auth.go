// 数据面：网关密钥鉴权。
package gateway

import (
	"errors"
	"strings"

	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/gin-gonic/gin"
)

// Authenticate 鉴权并返回 AuthResult。
func (rt *Runtime) Authenticate(c *gin.Context) (*AuthResult, error) {
	raw := strings.TrimSpace(c.GetHeader("Authorization"))
	if strings.HasPrefix(strings.ToLower(raw), "bearer ") {
		raw = strings.TrimSpace(raw[7:])
	} else {
		raw = strings.TrimSpace(c.GetHeader("x-api-key"))
		if raw == "" {
			// Gemini's official SDK uses this header. It is equivalent to the
			// existing API-key header, without accepting credentials in URLs.
			raw = strings.TrimSpace(c.GetHeader("x-goog-api-key"))
		}
	}
	if raw == "" {
		return nil, errors.New("missing api key")
	}
	key, err := rt.Keys.FindByHash(HashAPIKey(raw))
	if err != nil {
		return nil, errors.New("invalid api key")
	}
	if key.Status != storage.GatewayKeyStatusActive {
		return nil, errors.New("api key disabled")
	}
	if err := rt.checkIPAccess(c.ClientIP(), key.IPWhitelistJSON, key.IPBlacklistJSON); err != nil {
		return nil, err
	}
	group, err := rt.Groups.FindByID(key.GroupID)
	if err != nil {
		return nil, errors.New("gateway group not found")
	}
	if group.Status != storage.GatewayGroupStatusActive {
		return nil, errors.New("gateway group disabled")
	}
	if key.Quota > 0 {
		if key.QuotaUsed >= key.Quota {
			return nil, errors.New("api key quota exceeded")
		}
		// 固定按次计费可以在请求开始前确定金额，余额不足时直接拒绝，
		// 避免先调用上游再发现无法扣费。
		if normalizeBillingMode(group.BillingMode) == BillingModePerRequest &&
			group.PerRequestPrice > 0 && key.QuotaUsed+group.PerRequestPrice > key.Quota+1e-12 {
			return nil, errors.New("api key quota insufficient for one request")
		}
	}
	return &AuthResult{Key: key, Group: group}, nil
}
