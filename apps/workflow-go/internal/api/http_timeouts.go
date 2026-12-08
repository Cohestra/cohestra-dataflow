package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// auditExportWriteTimeout bounds the audit CSV download, which streams a
// workspace's whole log.
const auditExportWriteTimeout = 10 * time.Minute

// HTTPServer is the API's http.Server. Without read and idle timeouts a client
// could trickle a request body for as long as it liked, and idle keep-alive
// connections were never closed. There is no server-wide WriteTimeout because
// AI planning legitimately takes minutes; writeDeadlines sets one per request.
func (s *Server) HTTPServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       s.Config.HTTPReadTimeout,
		IdleTimeout:       s.Config.HTTPIdleTimeout,
	}
}

// writeDeadlines gives each response a write deadline: the configured default,
// or longer for the routes that legitimately run for minutes. It must wrap the
// server's own ResponseWriter, before any middleware hides it.
func (s *Server) writeDeadlines(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if timeout := s.writeTimeoutFor(r); timeout > 0 {
			if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
				slog.Warn("set response write deadline", "path", r.URL.Path, "error", err)
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) writeTimeoutFor(r *http.Request) time.Duration {
	if s.Config.HTTPWriteTimeout <= 0 {
		return 0
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/ai/"):
		// One planner request can make two model calls (a repair round), each
		// up to OLLAMA_TIMEOUT_SECONDS; nginx allows the same plus a margin.
		if ai := 2*aiCallTimeout() + time.Minute; ai > s.Config.HTTPWriteTimeout {
			return ai
		}
	case r.URL.Path == "/api/edition/audit-export":
		if auditExportWriteTimeout > s.Config.HTTPWriteTimeout {
			return auditExportWriteTimeout
		}
	}
	return s.Config.HTTPWriteTimeout
}
