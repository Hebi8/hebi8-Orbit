package hub

import (
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

var gzipWriters = sync.Pool{New: func() any {
	w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return w
}}

func acceptsGzip(h http.Header) bool {
	for _, line := range h.Values("Accept-Encoding") {
		for token := range strings.SplitSeq(line, ",") {
			name, params, _ := strings.Cut(token, ";")
			if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
				continue
			}
			if key, val, ok := strings.Cut(params, "="); ok && strings.EqualFold(strings.TrimSpace(key), "q") {
				q, _ := strconv.ParseFloat(strings.TrimSpace(val), 64)
				return q > 0
			}
			return true
		}
	}
	return false
}

func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		_, upgrading := r.Header["Upgrade"]
		if r.Method == http.MethodHead || upgrading || strings.HasPrefix(path, "/ws/") ||
			strings.HasPrefix(path, "/api/blobs/") || strings.HasPrefix(path, "/api/v1/blobs/") ||
			strings.HasPrefix(path, "/api/runner/") {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipResponseWriter{ResponseWriter: w, accepted: acceptsGzip(r.Header)}
		next.ServeHTTP(gw, r)
		if gw.writer != nil {
			_ = gw.writer.Close()
			gw.writer.Reset(io.Discard)
			gzipWriters.Put(gw.writer)
		}
	})
}

type gzipResponseWriter struct {
	http.ResponseWriter
	accepted    bool
	wroteHeader bool
	writer      *gzip.Writer
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *gzipResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	if status < 200 {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.wroteHeader = true
	h := w.Header()
	media, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	if status != http.StatusNoContent && status != http.StatusNotModified && h.Get("Content-Encoding") == "" &&
		h.Get("Content-Range") == "" && (strings.HasPrefix(media, "text/") || media == "application/json" ||
		media == "application/javascript" || media == "image/svg+xml") {
		h.Add("Vary", "Accept-Encoding")
		if w.accepted {
			h.Del("Content-Length")
			h.Set("Content-Encoding", "gzip")
			w.writer = gzipWriters.Get().(*gzip.Writer)
			w.writer.Reset(w.ResponseWriter)
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", http.DetectContentType(p))
		}
		w.WriteHeader(http.StatusOK)
	}
	if w.writer != nil {
		return w.writer.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *gzipResponseWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.writer != nil {
		_ = w.writer.Flush()
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}
