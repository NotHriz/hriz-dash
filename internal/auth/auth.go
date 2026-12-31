package auth

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// CookieName is the HttpOnly session cookie storing the signed unlock token.
	CookieName = "hriz_dash_session"

	hashAlgo      = "pbkdf2-sha256"
	hashIters     = 210000
	hashSaltLen   = 16
	hashKeyLen    = 32
	sessionTTL    = 30 * 24 * time.Hour
	rateLimitMax  = 5
	rateLimitWin  = time.Minute
	maxRateBucket = 4096
)

var (
	// ErrReadOnly indicates authentication is disabled because no valid password hash is configured.
	ErrReadOnly = errors.New("dashboard is running in read-only mode")
	// ErrInvalidPassword indicates password verification failed.
	ErrInvalidPassword = errors.New("invalid password")
	// ErrRateLimited indicates too many failed login attempts from the same IP.
	ErrRateLimited = errors.New("too many failed login attempts; try again later")
)

type parsedHash struct {
	iterations int
	salt       []byte
	key        []byte
}

// HashPassword encodes password using the $-free format required for Docker Compose env_file:
// pbkdf2-sha256:210000:<salt-b64url>:<hash-b64url>
func HashPassword(password string) (string, error) {
	if password == "" {
		return "", errors.New("password cannot be empty")
	}
	salt := make([]byte, hashSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, hashIters, hashKeyLen)
	if err != nil {
		return "", fmt.Errorf("derive key: %w", err)
	}
	return fmt.Sprintf("%s:%d:%s:%s",
		hashAlgo,
		hashIters,
		base64.RawURLEncoding.EncodeToString(salt),
		base64.RawURLEncoding.EncodeToString(dk),
	), nil
}

// GenerateSessionSecret creates a random $-free base64url HMAC signing key.
func GenerateSessionSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate session secret: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// ParsePasswordHash validates and decodes the $-free PBKDF2 hash format.
func ParsePasswordHash(encoded string) (parsedHash, error) {
	if strings.Contains(encoded, "$") {
		return parsedHash{}, errors.New("invalid hash format: '$' is not allowed (use colon-delimited pbkdf2-sha256:<iters>:<salt-b64url>:<hash-b64url>)")
	}
	parts := strings.Split(encoded, ":")
	if len(parts) != 4 || parts[0] != hashAlgo {
		return parsedHash{}, fmt.Errorf("invalid hash format: expected %s:<iters>:<salt-b64url>:<hash-b64url>", hashAlgo)
	}
	iters, err := strconv.Atoi(parts[1])
	if err != nil || iters < 10000 || iters > 10000000 {
		return parsedHash{}, fmt.Errorf("invalid PBKDF2 iteration count %q", parts[1])
	}
	salt, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(salt) < 8 {
		return parsedHash{}, errors.New("invalid PBKDF2 salt encoding")
	}
	key, err := base64.RawURLEncoding.DecodeString(parts[3])
	if err != nil || len(key) != hashKeyLen {
		return parsedHash{}, errors.New("invalid PBKDF2 key encoding")
	}
	return parsedHash{iterations: iters, salt: salt, key: key}, nil
}

// Options configures Manager timing and limits for testing.
type Options struct {
	Now          func() time.Time
	SessionTTL   time.Duration
	RateLimitMax int
	RateLimitWin time.Duration
}

// Manager handles password verification, stateless HMAC session cookies, and rate limiting.
type Manager struct {
	readOnly      bool
	hash          parsedHash
	sessionSecret []byte
	now           func() time.Time
	sessionTTL    time.Duration
	rateMax       int
	rateWin       time.Duration

	mu       sync.Mutex
	attempts map[string][]time.Time
}

// NewManager initializes an auth Manager. When hashStr is empty, read-only mode is enabled
// cleanly with nil error. When hashStr is invalid, it returns a read-only Manager alongside
// a descriptive error so callers can log it and continue safely in read-only mode.
func NewManager(hashStr, sessionSecret string, opts Options) (*Manager, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ttl := opts.SessionTTL
	if ttl <= 0 {
		ttl = sessionTTL
	}
	rMax := opts.RateLimitMax
	if rMax <= 0 {
		rMax = rateLimitMax
	}
	rWin := opts.RateLimitWin
	if rWin <= 0 {
		rWin = rateLimitWin
	}

	m := &Manager{
		readOnly:   true,
		now:        nowFn,
		sessionTTL: ttl,
		rateMax:    rMax,
		rateWin:    rWin,
		attempts:   make(map[string][]time.Time),
	}

	hashStr = strings.TrimSpace(hashStr)
	if hashStr == "" {
		return m, nil
	}

	parsed, err := ParsePasswordHash(hashStr)
	if err != nil {
		return m, err
	}

	secret := strings.TrimSpace(sessionSecret)
	if secret == "" {
		generated, err := GenerateSessionSecret()
		if err != nil {
			return m, err
		}
		m.readOnly = false
		m.hash = parsed
		m.sessionSecret = []byte(generated)
		return m, errors.New("DASH_SESSION_SECRET unset; using ephemeral secret (sessions will reset on restart)")
	}
	if strings.Contains(secret, "$") {
		return m, errors.New("invalid DASH_SESSION_SECRET: '$' is not allowed (use hex or base64url)")
	}

	m.readOnly = false
	m.hash = parsed
	m.sessionSecret = []byte(secret)
	return m, nil
}

// ReadOnly reports whether mutating actions and logins are disabled.
func (m *Manager) ReadOnly() bool {
	return m.readOnly
}

// Login checks rate limiting, verifies the password in constant time, and returns a signed cookie.
func (m *Manager) Login(r *http.Request, password string) (*http.Cookie, error) {
	if m.readOnly {
		return nil, ErrReadOnly
	}
	ip := clientIP(r.RemoteAddr)
	if !m.allowAttempt(ip) {
		return nil, ErrRateLimited
	}

	dk, err := pbkdf2.Key(sha256.New, password, m.hash.salt, m.hash.iterations, len(m.hash.key))
	if err != nil || subtle.ConstantTimeCompare(dk, m.hash.key) != 1 {
		m.recordFailure(ip)
		return nil, ErrInvalidPassword
	}

	m.clearFailures(ip)
	return m.makeCookie()
}

// LogoutCookie returns an expired cookie that clears the browser session.
func (m *Manager) LogoutCookie() *http.Cookie {
	return &http.Cookie{
		Name:     CookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}
}

// IsAuthenticated reports whether r carries a valid, unexpired HMAC-signed session cookie.
func (m *Manager) IsAuthenticated(r *http.Request) bool {
	if m.readOnly || len(m.sessionSecret) == 0 {
		return false
	}
	c, err := r.Cookie(CookieName)
	if err != nil || c.Value == "" {
		return false
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 {
		return false
	}
	payload := parts[0] + "." + parts[1]
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	expected := m.sign(payload)
	if !hmac.Equal(sig, expected) {
		return false
	}
	expUnix, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return false
	}
	return m.now().Unix() < expUnix
}

// CheckSameOrigin enforces Origin or Referer matching r.Host to defend against CSRF.
func CheckSameOrigin(r *http.Request) bool {
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if origin == "null" {
			return false
		}
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" {
			return false
		}
		return strings.EqualFold(u.Host, r.Host)
	}
	if referer := strings.TrimSpace(r.Header.Get("Referer")); referer != "" {
		u, err := url.Parse(referer)
		if err != nil || u.Host == "" {
			return false
		}
		return strings.EqualFold(u.Host, r.Host)
	}
	return false
}

func (m *Manager) makeCookie() (*http.Cookie, error) {
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	exp := m.now().Add(m.sessionTTL)
	payload := fmt.Sprintf("%d.%s", exp.Unix(), hex.EncodeToString(nonce))
	sig := base64.RawURLEncoding.EncodeToString(m.sign(payload))
	return &http.Cookie{
		Name:     CookieName,
		Value:    payload + "." + sig,
		Path:     "/",
		MaxAge:   int(m.sessionTTL.Seconds()),
		Expires:  exp,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}, nil
}

func (m *Manager) sign(payload string) []byte {
	mac := hmac.New(sha256.New, m.sessionSecret)
	mac.Write([]byte(payload))
	return mac.Sum(nil)
}

func (m *Manager) allowAttempt(ip string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoff := m.now().Add(-m.rateWin)
	list := pruneTimes(m.attempts[ip], cutoff)
	if len(list) == 0 {
		delete(m.attempts, ip)
		return true
	}
	m.attempts[ip] = list
	return len(list) < m.rateMax
}

func (m *Manager) recordFailure(ip string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	cutoff := now.Add(-m.rateWin)
	if len(m.attempts) >= maxRateBucket {
		for k, v := range m.attempts {
			pruned := pruneTimes(v, cutoff)
			if len(pruned) == 0 {
				delete(m.attempts, k)
			} else {
				m.attempts[k] = pruned
			}
		}
		if len(m.attempts) >= maxRateBucket {
			clear(m.attempts)
		}
	}
	list := pruneTimes(m.attempts[ip], cutoff)
	m.attempts[ip] = append(list, now)
}

func (m *Manager) clearFailures(ip string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.attempts, ip)
}

func pruneTimes(ts []time.Time, cutoff time.Time) []time.Time {
	if len(ts) == 0 {
		return nil
	}
	keep := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			keep = append(keep, t)
		}
	}
	return keep
}

func clientIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err == nil && host != "" {
		return host
	}
	return remoteAddr
}
