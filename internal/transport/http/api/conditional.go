package api

import (
	"bytes"
	"net/http"
	"time"
)

// ConditionalMiddleware supplies a conservative fallback for existing JSON
// handlers. New handlers should prefer WriteConditionalJSON when they have the
// domain updated-at value, because that produces a stronger version-aware tag.
// This wrapper still gives every main API GET a stable strong tag and honours a
// matching If-None-Match without regenerating a body.
func ConditionalMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead || !isVersionedAPIPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		buffered := newConditionalWriter(w)
		next.ServeHTTP(buffered, r)
		if buffered.logContent {
			return
		}
		body := buffered.body.Bytes()
		etag := buffered.Header().Get("ETag")
		if etag == "" {
			etag = StrongETagBytes(time.Time{}, body)
			buffered.Header().Set("ETag", etag)
		}
		if MatchesETag(r.Header.Get("If-None-Match"), etag) || modifiedFromHeader(r, buffered.Header().Get("Last-Modified")) {
			copyHeaders(w.Header(), buffered.Header())
			w.WriteHeader(http.StatusNotModified)
			return
		}
		copyHeaders(w.Header(), buffered.Header())
		if buffered.status == 0 {
			buffered.status = http.StatusOK
		}
		w.WriteHeader(buffered.status)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	})
}

func isVersionedAPIPath(path string) bool {
	return len(path) >= len("/api/v1/") && path[:len("/api/v1/")] == "/api/v1/"
}

func modifiedFromHeader(r *http.Request, lastModified string) bool {
	if lastModified == "" || r.Header.Get("If-Modified-Since") == "" {
		return false
	}
	last, lastErr := http.ParseTime(lastModified)
	modified, modifiedErr := http.ParseTime(r.Header.Get("If-Modified-Since"))
	return lastErr == nil && modifiedErr == nil && !last.After(modified)
}

type conditionalWriter struct {
	target     http.ResponseWriter
	header     http.Header
	body       bytes.Buffer
	status     int
	logContent bool
}

func newConditionalWriter(target http.ResponseWriter) *conditionalWriter {
	return &conditionalWriter{target: target, header: make(http.Header)}
}

func (w *conditionalWriter) Header() http.Header { return w.header }

func (w *conditionalWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *conditionalWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(body)
}

func copyHeaders(dst, src http.Header) {
	for key, values := range src {
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}
