package routes

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"strings"
)

func (app *App) requireLocalAccess(next http.Handler) http.Handler {
	password := app.Config.AccessPassword
	hash := sha256.Sum256([]byte(password))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if password != "" {
			user, secret, ok := r.BasicAuth()
			provided := sha256.Sum256([]byte(secret))
			if !ok || user != "broll" || subtle.ConstantTimeCompare(hash[:], provided[:]) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="B-Roll Studio", charset="UTF-8"`)
				http.Error(w, "Authentication required", http.StatusUnauthorized)
				return
			}
		} else {
			host := r.Host
			if name, _, err := net.SplitHostPort(host); err == nil {
				host = name
			}
			host = strings.Trim(host, "[]")
			ip := net.ParseIP(host)
			if !strings.EqualFold(host, "localhost") && !ip.IsLoopback() {
				http.Error(w, "Configure an access password for remote access", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
