package platform

import (
	"crypto/rand"
	"encoding/hex"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)

func Env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func RandomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		log.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func requestScheme(r *http.Request) string {
	if r == nil {
		return "http"
	}
	if r.TLS != nil {
		return "https"
	}
	if TrustProxy() {
		parts := strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")
		for i := len(parts) - 1; i >= 0; i-- {
			if proto := strings.TrimSpace(parts[i]); proto != "" {
				if strings.EqualFold(proto, "https") {
					return "https"
				}
				return "http"
			}
		}
	}
	if r.URL != nil && strings.EqualFold(r.URL.Scheme, "https") {
		return "https"
	}
	return "http"
}

func normalizeOriginHost(host, scheme string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return ""
	}
	if name, port, err := net.SplitHostPort(h); err == nil {
		if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
			if strings.Contains(name, ":") {
				return "[" + name + "]"
			}
			return name
		}
		return net.JoinHostPort(name, port)
	}
	return h
}

// CrossOriginProtect 拦掉浏览器发起的跨站写请求（登录/退出也含在内）；没有 Origin 的本机调用照常放行。
// go.mod 还停在 go 1.24，用不了 http.NewCrossOriginProtection；升到 1.25 后可直接换成它。
func CrossOriginProtect(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			h.ServeHTTP(w, r)
			return
		}
		switch r.Header.Get("Sec-Fetch-Site") {
		case "same-origin", "none":
			// 浏览器已确认同源
		case "":
			if origin := r.Header.Get("Origin"); origin != "" {
				u, err := url.Parse(origin)
				scheme := ""
				if u != nil {
					scheme = strings.ToLower(u.Scheme)
				}
				wantScheme := requestScheme(r)
				if err != nil || u == nil || u.User != nil ||
					(scheme != "http" && scheme != "https") ||
					scheme != wantScheme ||
					normalizeOriginHost(u.Host, scheme) == "" ||
					normalizeOriginHost(u.Host, scheme) != normalizeOriginHost(r.Host, wantScheme) {
					http.Error(w, "跨站请求被拒绝", http.StatusForbidden)
					return
				}
			}
		default:
			http.Error(w, "跨站请求被拒绝", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}
