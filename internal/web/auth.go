package web

import (
	"context"
	"crypto/subtle"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	SessionCookieName = "fleet_session"
	dashboardCSP      = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self' ws: wss:; frame-ancestors 'none'; base-uri 'none'"
)

type ctxKey int

const (
	ctxKeyCaller ctxKey = iota + 1
	ctxKeyPeer
)

// UdsPeerInfo carries kernel-verified peer process identity from admin.sock.
type UdsPeerInfo struct {
	UID  *uint32
	PID  *int32
	PGID *int32
}

// WebAuthConfig holds the distinct bearer token and session cookie secret for the TCP dashboard.
type WebAuthConfig struct {
	Token        string // $FLEET_HOME/web.token (Authorization: Bearer and /auth?token=...)
	CookieSecret string // $FLEET_HOME/web.cookie (Cookie only)
	BindHost     string
	AllowedHosts []string // DNS names of HTTPS proxies in front of the loopback listener
}

func (cfg WebAuthConfig) allowsHost(hostHeader string) bool {
	return hostHeaderIsAllowed(hostHeader, cfg.BindHost) || cfg.isProxyHost(hostHeader)
}

func (cfg WebAuthConfig) isProxyHost(hostHeader string) bool {
	host, _, ok := splitHostPortStrict(hostHeader)
	return ok && slices.ContainsFunc(cfg.AllowedHosts, func(allowed string) bool {
		return strings.EqualFold(host, allowed)
	})
}

func withCaller(ctx context.Context, caller fleet.Caller) context.Context {
	return context.WithValue(ctx, ctxKeyCaller, caller)
}

func callerFromRequest(r *http.Request) fleet.Caller {
	if c, ok := r.Context().Value(ctxKeyCaller).(fleet.Caller); ok {
		return c
	}
	return fleet.Caller{}
}

func withUdsPeer(ctx context.Context, peer UdsPeerInfo) context.Context {
	return context.WithValue(ctx, ctxKeyPeer, peer)
}

func udsPeerFromRequest(r *http.Request) (UdsPeerInfo, bool) {
	p, ok := r.Context().Value(ctxKeyPeer).(UdsPeerInfo)
	return p, ok
}

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		if h.Get("Content-Security-Policy") == "" {
			h.Set("Content-Security-Policy", dashboardCSP)
		}
		if h.Get("X-Frame-Options") == "" {
			h.Set("X-Frame-Options", "DENY")
		}
		if h.Get("X-Content-Type-Options") == "" {
			h.Set("X-Content-Type-Options", "nosniff")
		}
		if h.Get("Referrer-Policy") == "" {
			h.Set("Referrer-Policy", "no-referrer")
		}
		next.ServeHTTP(w, r)
	})
}

// remoteLoginPage makes the login a POST. Messaging apps and browsers fetch links to preview
// them, and a GET that logged in would spend the single-use link before the operator opens it.
const remoteLoginPage = `<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Open Fleet</title>
<style>
body { margin: 0; min-height: 100svh; display: grid; place-content: center; font: 17px/1.4 system-ui, sans-serif; background: #F6F5EF; color: #181915; }
button { font: inherit; font-weight: 600; min-height: 50px; padding: 0 28px; border: 0; border-radius: 4px; background: #181915; color: #F6F5EF; }
</style>
<form method="post"><button>Open Fleet</button></form>
`

func authExchangeHandler(d *daemon.Daemon, cfg WebAuthConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !cfg.allowsHost(r.Host) {
			writeError(w, fleet.Forbidden("disallowed Host header"))
			return
		}
		remote := cfg.isProxyHost(r.Host)
		if r.Method == http.MethodHead || (r.Method == http.MethodPost && !remote) {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		if remote && r.Method == http.MethodGet {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, remoteLoginPage)
			return
		}
		authed := false
		if nonce := q.Get("nonce"); nonce != "" {
			authed = d.ConsumeWebAuthNonce(nonce)
		} else if tok := q.Get("token"); tok != "" && !remote { // a permanent token in a link could leak; API clients send it as a header
			authed = constantTimeEq(tok, cfg.Token)
		}
		if !authed {
			writeError(w, fleet.Unauthorized("invalid or expired fleet web token"))
			return
		}

		http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: loopback HTTP dashboard enforces Host/Origin/HttpOnly/SameSite=Strict
			Name:     SessionCookieName,
			Value:    cfg.CookieSecret,
			Path:     "/",
			HttpOnly: true,
			Secure:   remote,
			SameSite: http.SameSiteStrictMode,
		})
		redirect := "/"
		if nextPath := q.Get("next"); isSafeRedirectPath(nextPath) {
			redirect = nextPath
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Location", redirect)
		w.WriteHeader(http.StatusSeeOther)
	}
}

func requireWebOperator(cfg WebAuthConfig, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !cfg.allowsHost(r.Host) {
			writeError(w, fleet.Forbidden("disallowed Host header"))
			return
		}
		if !originHeaderIsAllowed(r) {
			writeError(w, fleet.Forbidden("cross-origin request blocked"))
			return
		}

		var authed bool
		if bearer, ok := extractBearer(r); ok {
			authed = constantTimeEq(bearer, cfg.Token)
		} else if cookieVal, ok := extractCookie(r, SessionCookieName); ok {
			authed = constantTimeEq(cookieVal, cfg.CookieSecret)
		} else {
			writeError(w, fleet.Unauthorized("missing fleet session cookie or bearer token (run `fleet open`)"))
			return
		}
		if !authed {
			writeError(w, fleet.Unauthorized("invalid fleet web token or session cookie"))
			return
		}
		next.ServeHTTP(w, r.WithContext(withCaller(r.Context(), fleet.OperatorCaller())))
	})
}

func requireUdsOperator(d *daemon.Daemon, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, ok := udsPeerFromRequest(r)
		if !ok {
			slog.Warn("blocked admin.sock request with missing kernel peer credentials")
			writeError(w, fleet.Forbidden("admin.sock requires kernel-verified peer credentials"))
			return
		}
		euid := os.Geteuid()
		if euid < 0 || uint64(euid) > math.MaxUint32 {
			writeError(w, fleet.Forbidden("admin.sock could not resolve daemon owner UID"))
			return
		}
		expectedUID := uint32(euid)
		if peer.UID == nil || *peer.UID != expectedUID {
			slog.Warn("blocked admin.sock peer with mismatched UID", "expected_uid", expectedUID)
			writeError(w, fleet.Forbidden("admin.sock peer UID does not match daemon owner"))
			return
		}
		if peer.PID == nil || peer.PGID == nil {
			slog.Warn("blocked admin.sock request with unresolvable peer PID/PGID")
			writeError(w, fleet.Forbidden("admin.sock could not verify peer process group"))
			return
		}
		if d.IsActiveSessionPGID(*peer.PGID) {
			slog.Warn("blocked active agent session from accessing operator admin.sock",
				"peer_pid", *peer.PID, "peer_pgid", *peer.PGID)
			writeError(w, fleet.Forbidden("active agent sessions cannot access admin.sock; use FLEET_AGENT_SOCKET with FLEET_RUN_TOKEN"))
			return
		}
		next.ServeHTTP(w, r.WithContext(withCaller(r.Context(), fleet.OperatorCaller())))
	})
}

func requireAgentToken(d *daemon.Daemon, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := extractBearer(r)
		if !ok {
			writeError(w, fleet.Unauthorized("agent socket requires Authorization: Bearer <FLEET_RUN_TOKEN>"))
			return
		}
		auth, valid := d.AuthenticateAgentToken(token)
		if !valid {
			writeError(w, fleet.Unauthorized("invalid or expired FLEET_RUN_TOKEN"))
			return
		}
		next.ServeHTTP(w, r.WithContext(withCaller(r.Context(), fleet.AgentCaller(auth))))
	})
}

func extractBearer(r *http.Request) (string, bool) {
	raw := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(raw, "Bearer ")
	if !ok {
		return "", false
	}
	tok = strings.TrimSpace(tok)
	return tok, tok != ""
}

func extractCookie(r *http.Request, name string) (string, bool) {
	c, err := r.Cookie(name)
	if err != nil || c.Value == "" {
		return "", false
	}
	return c.Value, true
}

func isSafeRedirectPath(path string) bool {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.ContainsRune(path, '\\') {
		return false
	}
	for _, r := range path {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func splitHostPortStrict(hostHeader string) (host, port string, ok bool) {
	if hostHeader == "" || strings.ContainsAny(hostHeader, "@ \t\r\n/") {
		return "", "", false
	}
	if strings.HasPrefix(hostHeader, "[") {
		if h, p, err := net.SplitHostPort(hostHeader); err == nil {
			return "[" + h + "]", p, true
		}
		if strings.HasSuffix(hostHeader, "]") {
			return hostHeader, "", true
		}
		return "", "", false
	}
	if strings.Contains(hostHeader, ":") {
		h, p, err := net.SplitHostPort(hostHeader)
		if err != nil || h == "" || p == "" {
			return "", "", false
		}
		return h, p, true
	}
	return hostHeader, "", true
}

func hostHeaderIsAllowed(hostHeader, bindHost string) bool {
	host, _, ok := splitHostPortStrict(hostHeader)
	if !ok {
		return false
	}
	return strings.EqualFold(host, "127.0.0.1") ||
		strings.EqualFold(host, "localhost") ||
		host == "[::1]" ||
		strings.EqualFold(host, bindHost) ||
		strings.EqualFold(host, fleet.FormatURLHost(bindHost))
}

func originHeaderIsAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	for i := 0; i < len(origin); i++ {
		if origin[i] < 0x20 || origin[i] > 0x7e {
			return false
		}
	}
	if strings.HasSuffix(origin, "/") {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	origHost, origPort, ok1 := splitHostPortStrict(u.Host)
	reqHost, reqPort, ok2 := splitHostPortStrict(r.Host)
	if !ok1 || !ok2 {
		return false
	}
	return strings.EqualFold(origHost, reqHost) && origPort == reqPort
}

func constantTimeEq(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
