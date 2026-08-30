package connector

import (
	"net/http"
	"net/url"
	"testing"
)

// TestSharedProxyTransportReusesSameKey 相同 (代理, 跳过校验) 组合必须返回同一实例，
// 这是跨调用复用连接池的前提。
func TestSharedProxyTransportReusesSameKey(t *testing.T) {
	a, err := SharedProxyTransport("http://127.0.0.1:7890", false)
	if err != nil {
		t.Fatalf("SharedProxyTransport: %v", err)
	}
	b, err := SharedProxyTransport(" http://127.0.0.1:7890 ", false)
	if err != nil {
		t.Fatalf("SharedProxyTransport: %v", err)
	}
	if a != b {
		t.Fatal("同一 (proxy, insecure) 组合应返回同一 *http.Transport 实例")
	}
}

// TestSharedProxyTransportDistinctKeys 不同组合必须是不同实例：代理与
// InsecureSkipVerify 都是 Transport 级配置，混用会互相污染。
func TestSharedProxyTransportDistinctKeys(t *testing.T) {
	base := SharedTransport(false)
	insecure := SharedTransport(true)
	proxied, err := SharedProxyTransport("http://127.0.0.1:7890", false)
	if err != nil {
		t.Fatalf("SharedProxyTransport: %v", err)
	}
	if base == insecure || base == proxied || insecure == proxied {
		t.Fatal("不同 (proxy, insecure) 组合不应共享同一 Transport 实例")
	}
	if base.TLSClientConfig != nil && base.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("默认组合不应跳过证书校验")
	}
	if insecure.TLSClientConfig == nil || !insecure.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("insecure 组合应设置 InsecureSkipVerify")
	}
}

// TestSharedProxyTransportProxyApplied 渠道代理应生效为固定代理（而非环境变量）。
func TestSharedProxyTransportProxyApplied(t *testing.T) {
	transport, err := SharedProxyTransport("http://127.0.0.1:17890", false)
	if err != nil {
		t.Fatalf("SharedProxyTransport: %v", err)
	}
	req, err := http.NewRequest(http.MethodGet, "https://example.com/", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	proxyURL, err := transport.Proxy(req)
	if err != nil {
		t.Fatalf("Proxy(): %v", err)
	}
	want, _ := url.Parse("http://127.0.0.1:17890")
	if proxyURL == nil || proxyURL.String() != want.String() {
		t.Fatalf("proxy = %v, want %v", proxyURL, want)
	}
}

// TestSharedProxyTransportInvalidProxy 非法代理 URL 必须显式报错而不是被静默丢弃。
func TestSharedProxyTransportInvalidProxy(t *testing.T) {
	if _, err := SharedProxyTransport("://bad-proxy", false); err == nil {
		t.Fatal("非法代理 URL 应返回错误")
	}
}

func TestChannelAPIURL(t *testing.T) {
	tests := []struct {
		name string
		ch   *Channel
		want string
	}{
		{name: "fallback to site", ch: &Channel{SiteURL: "https://site.example/"}, want: "https://site.example"},
		{name: "prefer api endpoint", ch: &Channel{SiteURL: "https://site.example", APIBaseURL: " https://api.example/ "}, want: "https://api.example"},
		{name: "nil channel", ch: nil, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.ch.APIURL(); got != tt.want {
				t.Fatalf("APIURL() = %q, want %q", got, tt.want)
			}
		})
	}
}
