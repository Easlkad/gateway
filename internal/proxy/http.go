package proxy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Easlkad/gateway/internal/config"
)

type requestIDKey struct{}

// RequestID returns the request ID the gateway gave the request.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// validRequestID accepts the IDs other proxies commonly send (UUIDs, hex,
// base64url) and nothing that could break a log line or a header.
func validRequestID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func newRequestID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// normalizeHost turns a Host header into the form config hosts are written
// in: lowercase, without a port or a trailing dot. Anything that is not a
// hostname or an IP becomes "", which no route has as a host.
func normalizeHost(h string) string {
	h = strings.ToLower(h)
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	} else if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	h = strings.TrimSuffix(h, ".")
	if !config.ValidHost(h) {
		return ""
	}
	return h
}

// responseWriter remembers the status, size and start of a response, and
// the gateway's decisions about it, for the access log.
type responseWriter struct {
	http.ResponseWriter
	status  int
	bytes   int64
	wroteAt time.Time

	limit       string // the policy that refused the request
	breakerOpen bool
}

func (w *responseWriter) WriteHeader(code int) {
	if w.status == 0 && code >= 200 {
		w.status = code
		w.wroteAt = time.Now()
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
		w.wroteAt = time.Now()
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach Flush and read deadlines.
func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
