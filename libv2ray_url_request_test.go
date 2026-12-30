package libv2ray

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coredns "github.com/xtls/xray-core/app/dns/types"
	corenet "github.com/xtls/xray-core/common/net"
)

type assetObserverFunc func() bool

func (f assetObserverFunc) IsActive() bool { return f() }

func TestStopLoopCancelsActiveRequests(t *testing.T) {
	controller := testHTTPController(t)
	dir := t.TempDir()
	asset := filepath.Join(dir, "asset")
	if err := os.WriteFile(asset, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 3)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2")
		_, _ = io.WriteString(w, "a")
		w.(http.Flusher).Flush()
		started <- struct{}{}
		<-release
	}))
	defer server.Close()
	defer close(release)

	results := make(chan error, 3)
	go func() {
		_, err := controller.GetUrlContent(server.URL, "proxy")
		results <- err
	}()
	go func() {
		results <- controller.DownloadUrlToFile(server.URL, "proxy", "", filepath.Join(dir, "subscription"), 15000)
	}()
	go func() {
		results <- controller.DownloadAssetToFile(server.URL, "proxy", "", asset, 15000, assetObserverFunc(func() bool { return true }))
	}()
	for range 3 {
		select {
		case <-started:
		case err := <-results:
			t.Fatalf("request ended before stop: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("requests did not reach the server")
		}
	}
	if err := controller.StopLoop(); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		select {
		case err := <-results:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("request error = %v, want cancellation", err)
			}
		case <-time.After(time.Second):
			t.Fatal("request outlived core shutdown")
		}
	}
	if got, err := os.ReadFile(asset); err != nil || string(got) != "previous" {
		t.Fatalf("installed asset = %q, error = %v", got, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected files after shutdown: %v, error = %v", entries, err)
	}
}

func TestAssetFallbackRequiresNotFound(t *testing.T) {
	controller := testHTTPController(t)
	observer := assetObserverFunc(func() bool { return true })
	path := filepath.Join(t.TempDir(), "geoip.dat")
	if err := os.WriteFile(path, []byte("installed"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusPartialContent, http.StatusOK} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, "download")
		}))
		found, err := controller.DownloadAssetIfAvailable(server.URL, "proxy", "", path, 1000, observer)
		server.Close()
		if found != (status == http.StatusOK) || (err == nil) != (status == http.StatusOK || status == http.StatusNotFound) {
			t.Fatalf("status %d: found = %v, error = %v", status, found, err)
		}
		want := "installed"
		if found {
			want = "download"
		}
		if body, err := os.ReadFile(path); err != nil || string(body) != want {
			t.Fatalf("status %d: body = %q, error = %v", status, body, err)
		}
	}
}

func TestAssetDownloadKeepsReadingWhileBytesArrive(t *testing.T) {
	controller := testHTTPController(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "8")
		for i := range 8 {
			if i > 0 {
				time.Sleep(90 * time.Millisecond)
			}
			_, _ = io.WriteString(w, "a")
			w.(http.Flusher).Flush()
		}
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "geosite.dat")
	start := time.Now()
	if err := controller.DownloadAssetToFile(server.URL, "proxy", "", path, 400, assetObserverFunc(func() bool { return true })); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) <= 400*time.Millisecond {
		t.Fatal("test transfer did not outlast the stall window")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "aaaaaaaa" {
		t.Fatalf("download = %q, error = %v", got, err)
	}
}

func TestAssetDownloadPreservesTheInstalledFileOnStallOrCancellation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cancel  bool
		wantErr error
	}{
		{"stalled", false, errAssetDownloadStalled},
		{"canceled", true, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller := testHTTPController(t)
			var active atomic.Bool
			active.Store(true)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "2")
				_, _ = io.WriteString(w, "a")
				w.(http.Flusher).Flush()
				if tc.cancel {
					active.Store(false)
				}
				select {
				case <-r.Context().Done():
				case <-time.After(time.Second):
				}
			}))
			defer server.Close()

			dir := t.TempDir()
			path := filepath.Join(dir, "geosite.dat")
			if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
				t.Fatal(err)
			}
			err := controller.DownloadAssetToFile(server.URL, "proxy", "", path, 400, assetObserverFunc(active.Load))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("download error = %v, want %v", err, tc.wantErr)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != "previous" {
				t.Fatalf("installed asset = %q, error = %v", got, err)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
				t.Fatalf("unexpected files after cancellation: %v, error = %v", entries, err)
			}
		})
	}
}

func TestConnectionEndpointLookupUsesTheConfiguredRoute(t *testing.T) {
	controller := testHTTPControllerWithConfig(t, `{
		"log":{"loglevel":"none"},
		"outbounds":[{"protocol":"freedom","settings":{"firewall":[{"action":"block"}]},"tag":"blocked"},{"protocol":"freedom","tag":"actual-route"}],
		"routing":{"rules":[{"type":"field","ip":["127.0.0.1"],"outboundTag":"actual-route"}]}
	}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != "v2rayNG/test" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, `{"country_code":"US","ip":"203.0.113.8"}`)
	}))
	defer server.Close()

	if _, err := controller.GetUrlContent(server.URL, "proxy"); err == nil {
		t.Fatal("explicit request unexpectedly found an outbound tagged proxy")
	}
	got, err := controller.GetRoutedUrlContent(server.URL, `{"User-Agent":"v2rayNG/test"}`)
	if err != nil || got != `{"country_code":"US","ip":"203.0.113.8"}` {
		t.Fatalf("routed endpoint response = %q, error = %v", got, err)
	}
}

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
	configured := controller.instance.DNS
	implicit := testHTTPController(t).instance.DNS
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
		resolved, err := resolvePublicCoreRedirect(t.Context(), corenet.ParseAddress(tc.host), tc.resolver)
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
	if err := saveCoreResponseFile(context.Background(), resp, path, 8); err == nil {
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
			{"protocol":"freedom","settings":{"firewall":[{"action":"block"}]},"tag":"blocked"},
			{"protocol":"freedom","settings":{"firewall":[{"action":"block"}]},"tag":"member"},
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
	return testHTTPControllerWithConfig(t, `{"log":{"loglevel":"none"},"outbounds":[{"protocol":"freedom","settings":{"firewall":[{"action":"block"}]},"tag":"blocked"},{"protocol":"freedom","tag":"proxy"}]}`)
}

func testHTTPControllerWithConfig(t *testing.T, content string) *CoreController {
	t.Helper()
	controller := new(CoreController)
	if err := controller.StartLoop(content, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = controller.StopLoop() })
	return controller
}
