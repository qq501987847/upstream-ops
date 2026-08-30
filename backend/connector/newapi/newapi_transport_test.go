package newapi

import (
	"net/http"
	"net/url"
	"testing"
)

// transportOf 取出 resty 客户端底层的 *http.Transport 便于断言。
func transportOf(t *testing.T, c *Client) *http.Transport {
	t.Helper()
	transport, ok := c.http.GetClient().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("底层 Transport 不是 *http.Transport: %T", c.http.GetClient().Transport)
	}
	return transport
}

// TestClientTransportIsolation 验证每个短命 NewAPI 客户端持有独立连接池。
// 跨采集周期共享 HTTP/2 连接会让某条半失效连接反复承载后续 token 校验，
// 导致所有请求持续卡在 awaiting response headers，直到 Client.Timeout。
func TestClientTransportIsolation(t *testing.T) {
	const proxyA = "http://127.0.0.1:17890"
	const proxyB = "http://127.0.0.1:17891"

	// 默认组合：两个新客户端必须使用不同 Transport。
	c1, c2 := New(), New()
	base := transportOf(t, c1)
	if base == transportOf(t, c2) {
		t.Fatal("默认组合的两个客户端不应跨周期共享 Transport")
	}

	// 相同 (代理, insecure) 配置也只能复用配置模板，不能复用连接池。
	p1, p2 := New(), New()
	p1.SetProxy(proxyA)
	p2.SetProxy(proxyA)
	if transportOf(t, p1) == transportOf(t, p2) {
		t.Fatal("相同代理组合的两个客户端不应共享 Transport")
	}
	if transportOf(t, p1) == base {
		t.Fatal("代理组合不应与默认组合共用 Transport")
	}

	// 不同代理不共享。
	p3 := New()
	p3.SetProxy(proxyB)
	if transportOf(t, p3) == transportOf(t, p1) {
		t.Fatal("不同代理组合不应共享 Transport")
	}

	// insecure 维度独立：代理相同但 insecure 不同也不共享，且设置顺序无关。
	s1, s2 := New(), New()
	s1.SetProxy(proxyA)
	s1.SetTLSInsecureSkipVerify(true)
	s2.SetTLSInsecureSkipVerify(true)
	s2.SetProxy(proxyA)
	if transportOf(t, s1) == transportOf(t, s2) {
		t.Fatal("相同 (代理, insecure) 组合（不同设置顺序）不应共享 Transport")
	}
	if transportOf(t, s1) == transportOf(t, p1) {
		t.Fatal("insecure 不同的组合不应共享 Transport")
	}

	// 行为保真：insecure 组合确实跳过证书校验，代理确实生效。
	insecure := transportOf(t, s1)
	if insecure.TLSClientConfig == nil || !insecure.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("insecure 组合的 Transport 未设置 InsecureSkipVerify")
	}
	if secure := transportOf(t, p1); secure.TLSClientConfig != nil && secure.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("普通组合的 Transport 不应跳过证书校验")
	}
	req, _ := http.NewRequest(http.MethodGet, "https://example.com/", nil)
	got, err := transportOf(t, p1).Proxy(req)
	if err != nil {
		t.Fatalf("解析代理失败: %v", err)
	}
	want, _ := url.Parse(proxyA)
	if got == nil || got.String() != want.String() {
		t.Fatalf("代理未生效: got %v, want %v", got, want)
	}
}

// TestSetProxyInvalidURLKeepsTransport 非法代理地址应被忽略并保持现有 Transport
// （对齐旧实现里 resty.SetProxy 解析失败仅记日志的行为）。
func TestSetProxyInvalidURLKeepsTransport(t *testing.T) {
	c := New()
	before := transportOf(t, c)
	c.SetProxy("http://[::1") // 非法 URL，url.Parse 必然报错
	if transportOf(t, c) != before {
		t.Fatal("非法代理地址不应更换 Transport")
	}
	// 后续 TLS 设置仍按无代理组合工作。
	c.SetTLSInsecureSkipVerify(true)
	tr := transportOf(t, c)
	if tr.TLSClientConfig == nil || !tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("非法代理后 InsecureSkipVerify 设置未生效")
	}
}
