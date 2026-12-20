package gzip

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"net"
	"net/http"
	"path"
	"strings"
	"sync"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(nil)
	},
}

func isSSEConnection(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}

func isWebSocket(r *http.Request) bool {
	for _, header := range r.Header["Upgrade"] {
		if strings.EqualFold(header, "websocket") {
			return true
		}
	}
	return false
}

func isPreCompressedExt(urlPath string) bool {
	switch strings.ToLower(path.Ext(urlPath)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".ico",
		".woff", ".woff2",
		".mp4", ".webm", ".mp3", ".ogg", ".flac", ".m4a",
		".pdf", ".zip", ".gz", ".br", ".zst", ".7z", ".rar", ".tgz":
		return true
	default:
		return false
	}
}

func isPreCompressedContentType(ct string) bool {
	if ct == "" {
		return false
	}
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = ct[:semi]
	}
	ct = strings.ToLower(strings.TrimSpace(ct))
	if ct == "image/svg+xml" {
		return false
	}
	if strings.HasPrefix(ct, "image/") || strings.HasPrefix(ct, "video/") || strings.HasPrefix(ct, "audio/") {
		return true
	}
	switch ct {
	case "font/woff", "font/woff2",
		"application/pdf", "application/zip", "application/gzip",
		"application/x-gzip", "application/x-brotli", "application/zstd",
		"application/x-7z-compressed", "application/x-rar-compressed",
		"application/octet-stream":
		return true
	default:
		return false
	}
}

func addVaryAcceptEncoding(h http.Header) {
	for _, v := range h.Values("Vary") {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}

// GZIP compresses eligible HTTP responses (including HTTP/2 text assets such as
// JS, CSS, SVG, JSON, and HTML) when the client sends Accept-Encoding: gzip.
// It skips pre-compressed binary formats, 1xx/204/304 responses, HEAD, Range
// requests, SSE, and WebSockets; removes Content-Length/Accept-Ranges when
// compressing; adds Vary: Accept-Encoding; pools gzip.Writer instances; and
// closes the gzip stream so the final DEFLATE block and trailer are always sent.
func GZIP(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead ||
			r.Header.Get("Range") != "" ||
			!strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") ||
			strings.Contains(r.URL.Path, "metrics") ||
			strings.Contains(r.URL.Path, "trac") ||
			strings.Contains(r.URL.Path, "monitor") ||
			isSSEConnection(r) ||
			isWebSocket(r) ||
			isPreCompressedExt(r.URL.Path) {
			handler.ServeHTTP(w, r)
			return
		}

		gwriter := NewWrappedResponseWriter(w)
		defer gwriter.Close()
		handler.ServeHTTP(gwriter, r)
	})
}

type WrappedResponseWriter struct {
	w           http.ResponseWriter
	gwriter     *gzip.Writer
	wroteHeader bool
	compress    bool
}

func NewWrappedResponseWriter(w http.ResponseWriter) *WrappedResponseWriter {
	return &WrappedResponseWriter{w: w}
}

func (wrw *WrappedResponseWriter) Header() http.Header {
	return wrw.w.Header()
}

func (wrw *WrappedResponseWriter) decide(statusCode int, firstChunk []byte) {
	if wrw.wroteHeader {
		return
	}
	wrw.wroteHeader = true

	h := wrw.w.Header()
	// Skip responses without a body, already-encoded responses, or binary content.
	if statusCode < 200 || statusCode == http.StatusNoContent || statusCode == http.StatusNotModified ||
		h.Get("Content-Encoding") != "" {
		return
	}

	ct := h.Get("Content-Type")
	if ct == "" && len(firstChunk) > 0 {
		ct = http.DetectContentType(firstChunk)
	}
	if isPreCompressedContentType(ct) {
		return
	}

	// Remove uncompressed Content-Length and Accept-Ranges before sending headers.
	h.Del("Content-Length")
	h.Del("Accept-Ranges")
	h.Set("Content-Encoding", "gzip")
	addVaryAcceptEncoding(h)

	gw := gzipWriterPool.Get().(*gzip.Writer)
	gw.Reset(wrw.w)
	wrw.gwriter = gw
	wrw.compress = true
}

func (wrw *WrappedResponseWriter) WriteHeader(statusCode int) {
	if wrw.wroteHeader {
		return
	}
	wrw.decide(statusCode, nil)
	wrw.w.WriteHeader(statusCode)
}

func (wrw *WrappedResponseWriter) Write(d []byte) (int, error) {
	if !wrw.wroteHeader {
		wrw.decide(http.StatusOK, d)
		wrw.w.WriteHeader(http.StatusOK)
	}
	if wrw.compress && wrw.gwriter != nil {
		return wrw.gwriter.Write(d)
	}
	return wrw.w.Write(d)
}

func (wrw *WrappedResponseWriter) Flush() {
	if wrw.gwriter != nil {
		_ = wrw.gwriter.Flush()
	}
	if fl, ok := wrw.w.(http.Flusher); ok {
		fl.Flush()
	}
}

func (wrw *WrappedResponseWriter) Close() error {
	if wrw.gwriter == nil {
		return nil
	}
	gw := wrw.gwriter
	wrw.gwriter = nil
	wrw.compress = false
	err := gw.Close()
	gw.Reset(nil)
	gzipWriterPool.Put(gw)
	return err
}

func (wrw *WrappedResponseWriter) Unwrap() http.ResponseWriter {
	return wrw.w
}

func (wrw *WrappedResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := wrw.w.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, fmt.Errorf("http.Hijacker interface is not supported")
}
