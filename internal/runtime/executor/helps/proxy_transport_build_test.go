package helps

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// socks5h proxies must build a proxied transport; returning nil used to make
// the caller fall back to a direct connection that skipped the proxy.
func TestBuildProxyTransportSupportsSOCKS5H(t *testing.T) {
	for _, raw := range []string{"socks5h://127.0.0.1:1080", "socks5://127.0.0.1:1080"} {
		for _, noProxy := range [][]string{nil, {"example.internal"}} {
			tr := buildProxyTransport(raw, noProxy, "test")
			if tr == nil {
				t.Fatalf("buildProxyTransport(%q, %v) = nil, want SOCKS transport", raw, noProxy)
			}
			if tr.DialContext == nil {
				t.Fatalf("buildProxyTransport(%q, %v) has no proxy dialer", raw, noProxy)
			}
			if !tr.ForceAttemptHTTP2 {
				t.Fatalf("buildProxyTransport(%q, %v) lost net/http defaults (HTTP/2)", raw, noProxy)
			}
		}
	}
}

// A NO_PROXY-bypassed https target behind an HTTPS proxy must be dialed with a
// normal TLS handshake to the target, not the proxy's TLS dialer.
func TestBuildProxyTransportHTTPSProxyBypassDialsTargetTLS(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()

	// The proxy address is unreachable: any proxied dial fails the request.
	tr := buildProxyTransport("https://127.0.0.1:1", []string{"127.0.0.1"}, "test")
	if tr == nil {
		t.Fatal("buildProxyTransport returned nil for an https proxy")
	}
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	defer tr.CloseIdleConnections()

	resp, errGet := (&http.Client{Transport: tr}).Get(target.URL)
	if errGet != nil {
		t.Fatalf("bypassed request failed: %v", errGet)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("body = %q, want ok", body)
	}
}
