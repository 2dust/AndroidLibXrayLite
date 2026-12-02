package libv2ray

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corenet "github.com/xtls/xray-core/common/net"
	core "github.com/xtls/xray-core/core"
	coredns "github.com/xtls/xray-core/features/dns"
	coreserial "github.com/xtls/xray-core/infra/conf/serial"
)

func TestApplyRequestHeaders(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
	if err != nil {
		t.Fatal(err)
	}

	applyRequestHeaders(req, map[string]string{
		"host":   "origin.example",
		"X-Test": "value",
	})

	if req.Host != "origin.example" {
		t.Fatalf("Host = %q, want %q", req.Host, "origin.example")
	}
	if got := req.Header.Get("Host"); got != "" {
		t.Fatalf("Header[Host] = %q, want empty", got)
	}
	if got := req.Header.Get("X-Test"); got != "value" {
		t.Fatalf("X-Test = %q, want %q", got, "value")
	}
}

func TestCoreRequestRedirectOriginPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		keepHeaders    bool
		checkPublic    bool
	}{
		{"same origin", "https://origin.invalid/source", "https://ORIGIN.invalid:443/next", true, true},
		{"same IP origin", "http://127.0.0.1/source", "http://127.0.0.1/next", true, false},
		{"unrelated origin", "https://origin.invalid/source", "https://other.invalid/next", false, true},
		{"subdomain", "https://origin.invalid/source", "https://child.origin.invalid/next", false, true},
		{"different port", "https://origin.invalid/source", "https://origin.invalid:8443/next", false, true},
		{"scheme upgrade", "http://origin.invalid/source", "https://origin.invalid/next", false, true},
		{"cross-origin userinfo", "https://origin.invalid/source", "https://placeholder@other.invalid/next", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := redirectTestRequest(t, tc.from)
			original.Header.Set("Authorization", "test-only")
			original.Header.Set("X-Subscription-Key", "test-only")
			original.Host = "custom.invalid"

			next := redirectTestRequest(t, tc.to)
			next.Header = original.Header.Clone()
			next.Header.Set("Referer", original.URL.String())
			next.Host = original.Host

			if err := checkCoreRequestRedirect(next, []*http.Request{original}); err != nil {
				t.Fatal(err)
			}
			if tc.keepHeaders {
				if next.Header.Get("Authorization") != "test-only" ||
					next.Header.Get("X-Subscription-Key") != "test-only" || next.Host != original.Host {
					t.Fatal("redirect to the original origin lost its request headers")
				}
			} else if len(next.Header) != 0 || next.Host != next.URL.Host || next.URL.User != nil {
				t.Fatal("redirect to a different origin retained request headers or userinfo")
			}
			if next.Header.Get("Referer") != "" {
				t.Fatal("redirect retained an automatically generated Referer")
			}
			if got := next.Context().Value(publicCoreRedirectKey{}) == true; got != tc.checkPublic {
				t.Fatalf("check public destination = %v, want %v", got, tc.checkPublic)
			}
		})
	}
}

func TestCoreRequestRedirectRejectsDowngradeAndExcessHops(t *testing.T) {
	secure := redirectTestRequest(t, "https://origin.invalid/path")
	insecure := redirectTestRequest(t, "http://origin.invalid/path")
	if err := checkCoreRequestRedirect(insecure, []*http.Request{secure}); err != errInsecureCoreRedirect {
		t.Fatalf("downgrade error = %v, want %v", err, errInsecureCoreRedirect)
	}
	via := make([]*http.Request, 10)
	for i := range via {
		via[i] = secure
	}
	if err := checkCoreRequestRedirect(secure, via); err == nil {
		t.Fatal("accepted a redirect beyond the hop limit")
	}
}

func redirectTestRequest(t *testing.T, target string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestPublicCoreRedirectIP(t *testing.T) {
	for _, address := range []string{
		"0.0.0.1", "10.0.0.1", "100.64.0.1", "127.0.0.1", "169.254.1.1", "198.18.0.1",
		"::1", "::ffff:192.168.1.1", "fc00::1", "fe80::1", "64:ff9b::a00:1", "2002:a00:1::1",
	} {
		if isPublicCoreRedirectIP(net.ParseIP(address)) {
			t.Errorf("%s was treated as a public address", address)
		}
	}
	for _, address := range []string{"1.1.1.1", "2606:4700:4700::1111"} {
		if !isPublicCoreRedirectIP(net.ParseIP(address)) {
			t.Errorf("%s was rejected as a public address", address)
		}
	}
}

func TestResolvePublicCoreRedirect(t *testing.T) {
	controller := testHTTPControllerWithConfig(t, `{
		"log":{"loglevel":"none"},
		"dns":{"hosts":{"public.invalid":["192.168.1.1","1.1.1.1"],"private.invalid":"192.168.1.1"}},
		"outbounds":[{"protocol":"freedom","tag":"proxy"}]
	}`)
	configured := controller.coreInstance.GetFeature(coredns.ClientType()).(coredns.Client)
	implicit := testHTTPController(t).coreInstance.GetFeature(coredns.ClientType()).(coredns.Client)
	for _, tc := range []struct {
		host, want string
		resolver   coredns.Client
		wantError  error
	}{
		{"1.1.1.1", "1.1.1.1", nil, nil},
		{"192.168.1.1", "", nil, errPrivateCoreRedirect},
		{"public.invalid", "1.1.1.1", configured, nil},
		{"private.invalid", "", configured, errPrivateCoreRedirect},
		{"public.invalid", "", implicit, errUnresolvedCoreRedirect},
	} {
		resolved, err := resolvePublicCoreRedirect(corenet.ParseAddress(tc.host), tc.resolver)
		if err != tc.wantError {
			t.Errorf("resolve %s: error = %v, want %v", tc.host, err, tc.wantError)
		} else if err == nil && (!resolved.Family().IsIP() || resolved.String() != tc.want) {
			t.Errorf("resolve %s: address = %v, want IP %s", tc.host, resolved, tc.want)
		}
	}
}

func TestDownloadUrlToFileWithHeaders(t *testing.T) {
	controller := testHTTPController(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			w.Header().Set("Profile-Title", "intermediate")
			http.Redirect(w, r, "/subscription", http.StatusFound)
			return
		}
		if r.Header.Get("X-Test") != "request" || r.Referer() != "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Subscription-Userinfo", "upload=1; download=2; total=100; expire=2000000000")
		w.Header().Set("Profile-Title", "base64:dGVzdA==")
		w.Header().Set("Support-Url", "https://example.com/support")
		w.Header().Set("Profile-Web-Page-Url", "https://example.com/account")
		w.Header().Add("X-Repeated", "first")
		w.Header().Add("X-Repeated", "second")
		_, _ = w.Write([]byte("subscription body"))
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "subscription")
	headersJSON, err := controller.DownloadUrlToFileWithHeaders(server.URL+"/redirect", "proxy", `{"X-Test":"request"}`, path, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var headers http.Header
	if err := json.Unmarshal([]byte(headersJSON), &headers); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"Subscription-Userinfo": "upload=1; download=2; total=100; expire=2000000000",
		"Profile-Title":         "base64:dGVzdA==",
		"Support-Url":           "https://example.com/support",
		"Profile-Web-Page-Url":  "https://example.com/account",
	} {
		if got := headers.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if got := headers.Values("X-Repeated"); len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Errorf("repeated headers = %v", got)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "subscription body" {
		t.Fatalf("body = %q, error = %v", body, err)
	}
	// The original API still downloads the same body without returning metadata.
	if err := controller.DownloadUrlToFile(server.URL, "proxy", `{"X-Test":"request"}`, path, 1000); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadUrlToFileFailureDoesNotPublishHeadersOrBody(t *testing.T) {
	controller := testHTTPController(t)
	for _, status := range []int{http.StatusForbidden, http.StatusPartialContent, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Profile-Title", "must not escape")
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(status)
				_, _ = w.Write([]byte("truncated"))
			}))
			defer server.Close()
			directory := t.TempDir()
			path := filepath.Join(directory, "subscription")
			if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			headers, err := controller.DownloadUrlToFileWithHeaders(server.URL, "proxy", "", path, 1000)
			if err == nil || headers != "" {
				t.Fatalf("headers = %q, error = %v", headers, err)
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != "original" {
				t.Fatalf("previous body = %q, error = %v", body, err)
			}
			files, err := os.ReadDir(directory)
			if err != nil || len(files) != 1 {
				t.Fatalf("temporary files leaked: %v, error = %v", files, err)
			}
		})
	}
}

func TestCopyCoreResponseBodyLimit(t *testing.T) {
	const limit = 8
	for _, tc := range []struct {
		name, body, want string
		length           int64
		wantError        bool
	}{
		{"exact limit", "12345678", "12345678", -1, false},
		{"unknown length over limit", "123456789", "12345678", -1, true},
		{"declared length over limit", "123456789", "", 9, true},
		{"truncated response", "123", "123", 4, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				Body:          io.NopCloser(strings.NewReader(tc.body)),
				ContentLength: tc.length,
			}
			var dst strings.Builder
			if err := copyCoreResponseBody(&dst, resp, limit); (err != nil) != tc.wantError || dst.String() != tc.want {
				t.Fatalf("body = %q, error = %v", dst.String(), err)
			}
		})
	}
}

func TestOversizedCoreDownloadPreservesDestination(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "asset")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{Body: io.NopCloser(strings.NewReader("123456789")), ContentLength: -1}
	if err := saveCoreResponseFile(resp, path, 8); err == nil {
		t.Fatal("accepted an oversized download")
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "original" {
		t.Fatalf("previous body = %q, error = %v", body, err)
	}
	if files, err := os.ReadDir(directory); err != nil || len(files) != 1 {
		t.Fatalf("temporary files leaked: %v, error = %v", files, err)
	}
}

func TestAppRequestsUseConfiguredBalancerFallback(t *testing.T) {
	controller := testHTTPControllerWithConfig(t, `{
		"log":{"loglevel":"none"},
		"outbounds":[
			{"protocol":"blackhole","tag":"blocked"},
			{"protocol":"blackhole","tag":"member"},
			{"protocol":"freedom","tag":"group-fallback"}
		],
		"observatory":{"subjectSelector":["unobserved"]},
		"routing":{"balancers":[
			{"tag":"group","selector":["member"],"strategy":{"type":"leastPing"},"fallbackTag":"group-fallback"},
			{"tag":"without-fallback","selector":["member"],"strategy":{"type":"leastPing"}}
		]}
	}`)
	if target, err := controller.GetBalancerPrincipleTarget("group"); err != nil || target != "" {
		t.Fatalf("expected no observed target, got %q, error = %v", target, err)
	}
	tag, err := controller.GetBalancerOutbound("group")
	if err != nil || tag != "group-fallback" {
		t.Fatalf("resolved outbound = %q, error = %v", tag, err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("through the fallback"))
	}))
	defer server.Close()
	if body, err := controller.GetUrlContent(server.URL, tag); err != nil || body != "through the fallback" {
		t.Fatalf("body = %q, error = %v", body, err)
	}
	for _, group := range []string{"without-fallback", "unknown"} {
		if tag, err := controller.GetBalancerOutbound(group); err == nil || tag != "" {
			t.Errorf("unexpected outbound %q for %s, error = %v", tag, group, err)
		}
	}
}

func testHTTPController(t *testing.T) *CoreController {
	t.Helper()
	// A blocked default outbound makes successful downloads prove that the
	// requested outbound is selected, including after an HTTP redirect.
	return testHTTPControllerWithConfig(t, `{"log":{"loglevel":"none"},"outbounds":[{"protocol":"blackhole","tag":"blocked"},{"protocol":"freedom","tag":"proxy"}]}`)
}

func testHTTPControllerWithConfig(t *testing.T, content string) *CoreController {
	t.Helper()
	config, err := coreserial.LoadJSONConfig(strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	inst, err := core.New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	if err := inst.Start(); err != nil {
		t.Fatal(err)
	}
	return &CoreController{coreInstance: inst, IsRunning: true, balancerFallbacks: configuredBalancerFallbacks(config)}
}
