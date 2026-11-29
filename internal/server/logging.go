package server

import (
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// statusResponseWriter wraps http.ResponseWriter to capture the status code.
type statusResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusResponseWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusResponseWriter) statusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

// requestLogging returns middleware that logs each request's method, path,
// status, duration and client IP. It hides withdraw and verify tokens.
func requestLogging(logger *slog.Logger, clientIP func(*http.Request) string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusResponseWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		logger.Info("request",
			"method", r.Method,
			"path", hideToken(r.URL),
			"status", sw.statusCode(),
			"duration", time.Since(start).Round(time.Millisecond),
			"client", clientIP(r),
		)
	})
}

func hideToken(u *url.URL) string {
	segments := strings.SplitN(u.EscapedPath(), "/", 7)
	if len(segments) >= 6 && segments[0] == "" && segments[3] != "" && segments[5] != "" {
		prefix, _ := url.PathUnescape(segments[1] + "/" + segments[2])
		action, _ := url.PathUnescape(segments[4])
		if prefix == ".well-known/lnurlp" && action == "verify" {
			segments[5] = "{token}"
			path, _ := url.PathUnescape(strings.Join(segments, "/"))
			return path
		}
	}

	path := u.Path
	rest, ok := strings.CutPrefix(path, withdrawPath)
	if !ok || rest == "" {
		return path
	}
	_, tail, found := strings.Cut(rest, "/")
	if found {
		tail = "/" + tail
	}
	return withdrawPath + "{token}" + tail
}
