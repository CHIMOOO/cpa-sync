// Package web serves the admin page, its login and shared JSON helpers.
package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed assets/index.html
var assets embed.FS

const (
	cookieName  = "cpa_sync_session"
	sessionTTL  = 12 * time.Hour
	maxBodySize = 4 << 20
)

// Auth checks the admin password and issues signed session cookies.
type Auth struct {
	password func() string
	key      []byte

	mu       sync.Mutex
	failures map[string][]time.Time
}

// NewAuth reads the password through password on every login, so a password
// changed on the page applies at once.
func NewAuth(password func() string) *Auth {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err)
	}
	return &Auth{password: password, key: key, failures: map[string][]time.Time{}}
}

func (a *Auth) sign(expires int64) string {
	mac := hmac.New(sha256.New, a.key)
	mac.Write([]byte(strconv.FormatInt(expires, 10)))
	return strconv.FormatInt(expires, 10) + "." + hex.EncodeToString(mac.Sum(nil))
}

func (a *Auth) valid(token string) bool {
	expiresText, _, ok := strings.Cut(token, ".")
	if !ok {
		return false
	}
	expires, err := strconv.ParseInt(expiresText, 10, 64)
	if err != nil || time.Now().Unix() > expires {
		return false
	}
	return hmac.Equal([]byte(a.sign(expires)), []byte(token))
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// allowAttempt limits password guesses to 10 per 10 minutes per address.
func (a *Auth) allowAttempt(ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	cutoff := time.Now().Add(-10 * time.Minute)
	recent := a.failures[ip][:0]
	for _, at := range a.failures[ip] {
		if at.After(cutoff) {
			recent = append(recent, at)
		}
	}
	a.failures[ip] = recent
	return len(recent) < 10
}

func (a *Auth) fail(ip string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failures[ip] = append(a.failures[ip], time.Now())
}

func (a *Auth) Login(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		Error(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	ip := clientIP(r)
	if !a.allowAttempt(ip) {
		Error(w, http.StatusTooManyRequests, "登录失败次数过多，请 10 分钟后再试")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := ReadJSON(r, &body); err != nil {
		Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if subtle.ConstantTimeCompare([]byte(body.Password), []byte(a.password())) != 1 {
		a.fail(ip)
		time.Sleep(500 * time.Millisecond)
		Error(w, http.StatusUnauthorized, "密码不对。这里要的是 cpa-sync 的登录密码（安装完成时打印过，也在配置文件的 admin_password 里），不是 CPA 的管理密钥")
		return
	}
	expires := time.Now().Add(sessionTTL).Unix()
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: a.sign(expires), Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
		Expires: time.Unix(expires, 0),
	})
	JSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *Auth) Logout(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	JSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// Require wraps an admin handler. Changing requests must come from this page
// (Content-Type JSON plus a same-origin cookie), which stops cross-site forms.
func (a *Auth) Require(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(cookieName)
		if err != nil || !a.valid(cookie.Value) {
			Error(w, http.StatusUnauthorized, "请先登录")
			return
		}
		if r.Method != http.MethodGet && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			Error(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}
		next(w, r)
	}
}

// Page serves the single-page admin interface.
func Page(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	raw, err := assets.ReadFile("assets/index.html")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; img-src 'self' data:")
	_, _ = w.Write(raw)
}

func JSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func Error(w http.ResponseWriter, status int, message string) {
	JSON(w, status, map[string]string{"error": message})
}

func ReadJSON(r *http.Request, value any) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBodySize))
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, value)
}

// RandomToken is used for generated API keys.
func RandomToken(prefix string, n int) string {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(raw)
}
