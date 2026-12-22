package web

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

func bootTestDaemon(t *testing.T) *daemon.Daemon {
	t.Helper()
	paths := fleet.PathsFromRoot(t.TempDir(), 0)
	d, err := daemon.Boot(context.Background(), paths, fleet.DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	t.Cleanup(func() { d.Shutdown() })
	return d
}

func TestTCPAuthExchangeTokenCookieSeparationAndOriginChecks(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t)
	auth := WebAuthConfig{
		Token:        "super-secret-web-token-0123456789abcdef",
		CookieSecret: "distinct-session-cookie-secret-9876543210",
		BindHost:     "127.0.0.1",
	}
	h := BuildWebHandler(d, auth)

	do := func(req *http.Request) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}

	// Unauthenticated API -> 401.
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7420/api/agents", nil)
	if rr := do(r); rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth, got %d", rr.Code)
	}

	// Cookie secret rejected as Bearer.
	r = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7420/api/agents", nil)
	r.Header.Set("Authorization", "Bearer "+auth.CookieSecret)
	if rr := do(r); rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 cookie-as-bearer, got %d", rr.Code)
	}

	// Raw web token rejected as Cookie.
	r = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7420/api/agents", nil)
	r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: auth.Token})
	if rr := do(r); rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 bearer-as-cookie, got %d", rr.Code)
	}

	// Valid Bearer succeeds.
	r = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7420/api/agents", nil)
	r.Header.Set("Authorization", "Bearer "+auth.Token)
	if rr := do(r); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 valid bearer, got %d body=%s", rr.Code, rr.Body.String())
	}

	// Disallowed Host rejected on /auth (DNS rebinding protection).
	r = httptest.NewRequest(http.MethodGet, "http://evil.example/auth?token="+auth.Token, nil)
	r.Host = "evil.example"
	if rr := do(r); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 bad host, got %d", rr.Code)
	}

	// Static dashboard assets served with exact MIME types.
	r = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7420/assets/app.js", nil)
	if rr := do(r); rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "application/javascript; charset=utf-8" {
		t.Fatalf("unexpected app.js response: %d %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	r = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7420/assets/missing.js", nil)
	if rr := do(r); rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 missing asset, got %d", rr.Code)
	}

	// Deprecated SSE returns 410 Gone.
	r = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7420/api/events", nil)
	if rr := do(r); rr.Code != http.StatusGone {
		t.Fatalf("expected 410 on /api/events, got %d", rr.Code)
	}

	// /auth exchanges token for distinct HttpOnly SameSite=Strict cookie + security headers.
	r = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7420/auth?token="+auth.Token, nil)
	rr := do(r)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on /auth, got %d", rr.Code)
	}
	sc := rr.Header().Get("Set-Cookie")
	if !strings.Contains(sc, auth.CookieSecret) || strings.Contains(sc, auth.Token) {
		t.Fatalf("Set-Cookie leaked token or missed cookie_secret: %q", sc)
	}
	if rr.Header().Get("Cache-Control") != "no-store" || rr.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing no-store/no-referrer headers")
	}

	// Cross-port WebSocket upgrade blocked by Origin check.
	r = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7420/api/live", nil)
	r.Header.Set("Origin", "http://127.0.0.1:3000")
	r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: auth.CookieSecret})
	if rr := do(r); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 cross-port origin, got %d", rr.Code)
	}

	// Cross-origin POST blocked by Origin check.
	r = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7420/api/notify", strings.NewReader(`{"body":"pwn"}`))
	r.Header.Set("Origin", "https://evil.example")
	r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: auth.CookieSecret})
	if rr := do(r); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 cross-origin POST, got %d", rr.Code)
	}

	// Agent socket never falls back to operator.
	agentH := BuildAgentSocketHandler(d)
	rrAgent := httptest.NewRecorder()
	agentH.ServeHTTP(rrAgent, httptest.NewRequest(http.MethodGet, "http://localhost/api/agents", nil))
	if rrAgent.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on agent.sock without bearer, got %d", rrAgent.Code)
	}
}

func TestAllowedHostLogsInWithoutOpeningOtherHosts(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t)
	auth := WebAuthConfig{
		Token:        "super-secret-web-token-0123456789abcdef",
		CookieSecret: "distinct-session-cookie-secret-9876543210",
		BindHost:     "127.0.0.1",
		AllowedHosts: []string{"mac.example.ts.net"},
	}
	h := BuildWebHandler(d, auth)
	exchange := func(method, host, query string) (int, []*http.Cookie) {
		t.Helper()
		r := httptest.NewRequest(method, "/auth?"+query, nil)
		r.Host = host
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, r)
		res := rr.Result()
		_ = res.Body.Close()
		return res.StatusCode, res.Cookies()
	}
	nonce := func() string {
		t.Helper()
		n, err := d.IssueWebAuthNonce(fleet.OperatorCaller())
		if err != nil {
			t.Fatal(err)
		}
		return "nonce=" + n
	}
	login := func(host string) (int, []*http.Cookie) {
		t.Helper()
		return exchange(http.MethodGet, host, nonce())
	}

	link := nonce()
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		if _, cookies := exchange(method, "mac.example.ts.net", link); len(cookies) != 0 {
			t.Fatalf("a %s link preview logged in", method)
		}
	}
	if status, cookies := exchange(http.MethodPost, "mac.example.ts.net", "token="+auth.Token); status != http.StatusUnauthorized || len(cookies) != 0 {
		t.Fatalf("permanent token worked through the proxy: status=%d cookies=%v", status, cookies)
	}
	status, cookies := exchange(http.MethodPost, "mac.example.ts.net", link)
	if status != http.StatusSeeOther || len(cookies) != 1 || !cookies[0].Secure {
		t.Fatalf("proxy login: status=%d cookies=%v", status, cookies)
	}
	cookie := cookies[0]
	// Plain HTTP on loopback would drop a Secure cookie.
	if status, cookies := login("127.0.0.1:7420"); len(cookies) != 1 || cookies[0].Secure {
		t.Fatalf("loopback login: status=%d cookies=%v", status, cookies)
	}

	for _, tc := range []struct {
		host, origin string
		want         int
	}{
		{"mac.example.ts.net", "https://mac.example.ts.net", http.StatusOK},
		{"mac.example.ts.net", "https://evil.example", http.StatusForbidden},
		{"mac.example.ts.net", "https://other.example.ts.net", http.StatusForbidden},
		{"other.example.ts.net", "https://other.example.ts.net", http.StatusForbidden},
		{"mac.example.ts.net.evil.example", "https://mac.example.ts.net.evil.example", http.StatusForbidden},
		{"evil.mac.example.ts.net", "https://evil.mac.example.ts.net", http.StatusForbidden},
	} {
		r := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
		r.Host = tc.host
		r.Header.Set("Origin", tc.origin)
		r.AddCookie(cookie)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, r)
		if rr.Code != tc.want {
			t.Errorf("host=%s origin=%s: got %d, want %d", tc.host, tc.origin, rr.Code, tc.want)
		}
	}
	if status, cookies := login("other.example.ts.net"); status != http.StatusForbidden || len(cookies) != 0 {
		t.Fatalf("unlisted login: status=%d cookies=%v", status, cookies)
	}
}

func TestUnixSocketAtomicBindPermissionsAndPeerCheck(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("/tmp", "flw-*") //nolint:usetesting // short /tmp path required for macOS 104-byte Unix socket sun_path limit
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "admin.sock")
	ln, err := BindUnixSocket(sockPath)
	if err != nil {
		t.Fatalf("BindUnixSocket: %v", err)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}()

	info, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected socket mode 0600, got %04o", info.Mode().Perm())
	}

	d := bootTestDaemon(t)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- ServeBoundUnixSocket(ctx, ln, sockPath, BuildAdminSocketHandler(d))
	}()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(dctx, "unix", sockPath)
			},
		},
		Timeout: 5 * time.Second,
	}
	resp, err := client.Get("http://localhost/api/health")
	if err != nil {
		cancel()
		t.Fatalf("GET /api/health over admin.sock: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("expected 200 over admin.sock, got %d", resp.StatusCode)
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("ServeBoundUnixSocket shutdown error: %v", err)
	}
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected socket unlinked on shutdown, stat err=%v", err)
	}
}
