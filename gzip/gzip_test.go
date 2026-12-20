package gzip

import (
	"bytes"
	stdgzip "compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestGZIPCompressesHTTP2StaticTextAndClosesTrailer(t *testing.T) {
	body := strings.Repeat("console.log('hello world');\n", 100)
	h := GZIP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}))

	req := httptest.NewRequest(http.MethodGet, "/static/app.js", nil)
	req.ProtoMajor = 2
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	res := rec.Result()
	if got := res.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("expected Content-Encoding: gzip, got %q", got)
	}
	if got := res.Header.Get("Content-Length"); got != "" {
		t.Fatalf("expected Content-Length to be removed, got %q", got)
	}
	if got := res.Header.Get("Accept-Ranges"); got != "" {
		t.Fatalf("expected Accept-Ranges to be removed, got %q", got)
	}
	if got := res.Header.Get("Vary"); got != "Accept-Encoding" {
		t.Fatalf("expected Vary: Accept-Encoding, got %q", got)
	}

	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if len(raw) >= len(body) {
		t.Fatalf("expected compressed body smaller than %d, got %d", len(body), len(raw))
	}
	gr, err := stdgzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	decompressed, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("gzip stream truncated or corrupt: %v", err)
	}
	if err := gr.Close(); err != nil {
		t.Fatalf("gzip Close (trailer check): %v", err)
	}
	if string(decompressed) != body {
		t.Fatalf("decompressed mismatch")
	}
}

func TestGZIPSkipsNoBodyAndBinaryAndRange(t *testing.T) {
	cases := []struct {
		name    string
		method  string
		path    string
		headers map[string]string
		status  int
		ct      string
		body    []byte
	}{
		{"status_204", http.MethodGet, "/api/ok", nil, http.StatusNoContent, "", nil},
		{"status_304", http.MethodGet, "/static/app.js", nil, http.StatusNotModified, "application/javascript", nil},
		{"head_req", http.MethodHead, "/static/app.js", nil, http.StatusOK, "application/javascript", nil},
		{"range_req", http.MethodGet, "/static/app.js", map[string]string{"Range": "bytes=0-10"}, http.StatusOK, "application/javascript", []byte("01234567890")},
		{"ext_png", http.MethodGet, "/static/img.png", nil, http.StatusOK, "image/png", []byte("fake-png")},
		{"ext_woff2", http.MethodGet, "/static/font.woff2", nil, http.StatusOK, "font/woff2", []byte("fake-woff2")},
		{"ct_image_dynamic", http.MethodGet, "/avatar", nil, http.StatusOK, "image/jpeg", []byte("fake-jpg")},
		{"ct_octet_stream", http.MethodGet, "/download", nil, http.StatusOK, "application/octet-stream", []byte("binary")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := GZIP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.ct != "" {
					w.Header().Set("Content-Type", tc.ct)
				}
				w.WriteHeader(tc.status)
				if len(tc.body) > 0 {
					_, _ = w.Write(tc.body)
				}
			}))

			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.ProtoMajor = 2
			req.Header.Set("Accept-Encoding", "gzip")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			res := rec.Result()
			if got := res.Header.Get("Content-Encoding"); got != "" {
				t.Fatalf("%s: expected no Content-Encoding, got %q", tc.name, got)
			}
			if res.StatusCode != tc.status {
				t.Fatalf("%s: status got %d, want %d", tc.name, res.StatusCode, tc.status)
			}
		})
	}
}

func TestGZIPCompressesSVGAndNoDuplicateVary(t *testing.T) {
	body := `<svg xmlns="http://www.w3.org/2000/svg"><circle cx="10" cy="10" r="5"/></svg>`
	h := GZIP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Add("Vary", "Accept-Encoding")
		_, _ = io.WriteString(w, body)
	}))

	req := httptest.NewRequest(http.MethodGet, "/icon.svg", nil)
	req.ProtoMajor = 2
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	res := rec.Result()
	if res.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected SVG to be gzipped")
	}
	if got := res.Header.Values("Vary"); len(got) != 1 {
		t.Fatalf("expected single Vary header, got %v", got)
	}
}

func TestGZIPCloseOnEmpty200ProducesValidStream(t *testing.T) {
	h := GZIP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/empty", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	res := rec.Result()
	if res.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected Content-Encoding: gzip")
	}
	gr, err := stdgzip.NewReader(res.Body)
	if err != nil {
		t.Fatalf("empty gzip stream invalid: %v", err)
	}
	out, err := io.ReadAll(gr)
	if err != nil || len(out) != 0 {
		t.Fatalf("expected empty decompressed body, got %q err=%v", out, err)
	}
	if err := gr.Close(); err != nil {
		t.Fatalf("empty gzip Close failed: %v", err)
	}
}
