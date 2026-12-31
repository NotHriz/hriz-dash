package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHashAndSecretContainNoDollarSign(t *testing.T) {
	h, err := HashPassword("s3cr3t-pin-42")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if strings.Contains(h, "$") {
		t.Fatalf("generated hash contains '$': %q", h)
	}
	if !strings.HasPrefix(h, "pbkdf2-sha256:210000:") {
		t.Fatalf("unexpected hash prefix: %q", h)
	}
	if _, err := ParsePasswordHash(h); err != nil {
		t.Fatalf("ParsePasswordHash failed on valid hash: %v", err)
	}

	sec, err := GenerateSessionSecret()
	if err != nil {
		t.Fatalf("GenerateSessionSecret: %v", err)
	}
	if strings.Contains(sec, "$") {
		t.Fatalf("generated session secret contains '$': %q", sec)
	}
	if len(sec) < 32 {
		t.Fatalf("session secret too short: %d", len(sec))
	}
}

func TestReadOnlyAndInvalidHashFormat(t *testing.T) {
	mEmpty, err := NewManager("", "", Options{})
	if err != nil {
		t.Fatalf("empty hash should enter read-only cleanly, got err: %v", err)
	}
	if !mEmpty.ReadOnly() {
		t.Fatal("expected ReadOnly() == true when hash unset")
	}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	if _, err := mEmpty.Login(req, "anything"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("expected ErrReadOnly, got %v", err)
	}

	// Dollar-delimited legacy format MUST be rejected and fall back to read-only.
	mDollar, err := NewManager("pbkdf2-sha256$210000$abcd$efgh", "secret", Options{})
	if err == nil {
		t.Fatal("expected error for '$'-delimited hash")
	}
	if !mDollar.ReadOnly() {
		t.Fatal("expected ReadOnly() == true when hash is invalid")
	}

	// Dollar in session secret MUST also be rejected.
	mBadSec, err := NewManager(mustHash(t, "pw"), "bad$secret", Options{})
	if err == nil {
		t.Fatal("expected error for '$'-containing session secret")
	}
	if !mBadSec.ReadOnly() {
		t.Fatal("expected ReadOnly() == true when session secret contains '$'")
	}
}

func TestLoginCookieExpiryForgingAndRateLimit(t *testing.T) {
	hash := mustHash(t, "correct-horse")
	secret, err := GenerateSessionSecret()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	mgr, err := NewManager(hash, secret, Options{
		Now:        func() time.Time { return now },
		SessionTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	makeReq := func(remoteAddr, spoofedXFF string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
		r.RemoteAddr = remoteAddr
		if spoofedXFF != "" {
			r.Header.Set("X-Forwarded-For", spoofedXFF)
		}
		return r
	}

	// 5 failed attempts from same RemoteAddr (with rotating spoofed X-Forwarded-For headers).
	for i := 0; i < 5; i++ {
		if _, err := mgr.Login(makeReq("10.0.0.5:5000", "1.2.3."+string(rune('1'+i))), "wrong"); !errors.Is(err, ErrInvalidPassword) {
			t.Fatalf("attempt %d: expected ErrInvalidPassword, got %v", i+1, err)
		}
	}
	// 6th attempt must be rate-limited even with correct password and different XFF.
	if _, err := mgr.Login(makeReq("10.0.0.5:5001", "9.9.9.9"), "correct-horse"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("6th attempt: expected ErrRateLimited, got %v", err)
	}

	// Another IP is unaffected.
	cookie, err := mgr.Login(makeReq("10.0.0.6:5000", ""), "correct-horse")
	if err != nil {
		t.Fatalf("login from clean IP failed: %v", err)
	}
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie flags wrong: HttpOnly=%v SameSite=%v", cookie.HttpOnly, cookie.SameSite)
	}

	authedReq := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	authedReq.AddCookie(cookie)
	if !mgr.IsAuthenticated(authedReq) {
		t.Fatal("valid cookie rejected")
	}

	// Forged signature rejected.
	forged := *cookie
	forged.Value = forged.Value + "x"
	forgedReq := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	forgedReq.AddCookie(&forged)
	if mgr.IsAuthenticated(forgedReq) {
		t.Fatal("forged cookie accepted")
	}

	// Expired cookie rejected.
	now = now.Add(25 * time.Hour)
	if mgr.IsAuthenticated(authedReq) {
		t.Fatal("expired cookie accepted")
	}

	// Rate limit window clears after 1 minute.
	if _, err := mgr.Login(makeReq("10.0.0.5:5002", ""), "correct-horse"); err != nil {
		t.Fatalf("login after rate-limit window failed: %v", err)
	}

	// Logout cookie clears session.
	lc := mgr.LogoutCookie()
	if lc.MaxAge != -1 || !lc.HttpOnly || lc.SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected logout cookie: %+v", lc)
	}
}

func TestCheckSameOrigin(t *testing.T) {
	cases := []struct {
		name    string
		host    string
		origin  string
		referer string
		want    bool
	}{
		{"matching origin", "example.test:80", "http://example.test:80", "", true},
		{"matching referer", "example.test", "", "http://example.test/settings", true},
		{"mismatched origin", "example.test", "http://evil.test", "", false},
		{"mismatched referer", "example.test", "", "https://evil.test/page", false},
		{"null origin", "example.test", "null", "", false},
		{"missing both", "example.test", "", "", false},
		{"case insensitive host", "Example.Test", "http://example.test", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
			r.Host = tc.host
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if tc.referer != "" {
				r.Header.Set("Referer", tc.referer)
			}
			if got := CheckSameOrigin(r); got != tc.want {
				t.Errorf("CheckSameOrigin = %v, want %v", got, tc.want)
			}
		})
	}
}

func mustHash(t *testing.T, pw string) string {
	t.Helper()
	h, err := HashPassword(pw)
	if err != nil {
		t.Fatal(err)
	}
	return h
}
