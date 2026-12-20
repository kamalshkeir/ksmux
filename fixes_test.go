package ksmux

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestLimiterNilDoesNotPanic(t *testing.T) {
	mid := Limiter(nil)
	defer close(limiterQuit)

	r := New()
	r.Use(mid)
	r.Get("/limited", func(c *Context) {
		c.Text("ok")
	})
	h := r.Handler()

	// Exceed default burst (100) from the same IP; previously panicked on nil OnLimitReached.
	var got429 bool
	for i := 0; i < 105; i++ {
		req := httptest.NewRequest(http.MethodGet, "/limited", nil)
		req.RemoteAddr = "198.51.100.1:1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("expected HTTP 429 after exceeding default burst")
	}
}

func TestLimiterPrecompiledWildcard(t *testing.T) {
	configs := compilePathConfigs([]PathConfig{
		{Pattern: "/api/v1/health", RateEvery: time.Second, BurstsN: 5},
		{Pattern: "/api/*", RateEvery: time.Second, BurstsN: 10},
	})
	if m := matchPathConfig("/api/v1/health", configs); m == nil || m.burstsN != 5 {
		t.Fatalf("expected exact match burst 5, got %+v", m)
	}
	if m := matchPathConfig("/api/v2/users", configs); m == nil || m.burstsN != 10 {
		t.Fatalf("expected wildcard match burst 10, got %+v", m)
	}
	if m := matchPathConfig("/static/app.js", configs); m != nil {
		t.Fatalf("expected no match, got %+v", m)
	}
}

func TestBasicAuthPrecomputedHashes(t *testing.T) {
	r := New()
	r.Get("/secret", BasicAuth(func(c *Context) {
		c.Text("ok")
	}, "admin", "s3cr3t"))
	r.Get("/empty", BasicAuth(func(c *Context) {
		c.Text("ok")
	}, "", ""))

	reqOK := httptest.NewRequest(http.MethodGet, "/secret", nil)
	reqOK.SetBasicAuth("admin", "s3cr3t")
	recOK := httptest.NewRecorder()
	r.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", recOK.Code)
	}

	reqBad := httptest.NewRequest(http.MethodGet, "/secret", nil)
	reqBad.SetBasicAuth("admin", "wrong")
	recBad := httptest.NewRecorder()
	r.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", recBad.Code)
	}

	reqEmpty := httptest.NewRequest(http.MethodGet, "/empty", nil)
	reqEmpty.SetBasicAuth("", "")
	recEmpty := httptest.NewRecorder()
	r.ServeHTTP(recEmpty, reqEmpty)
	if recEmpty.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for empty configured credentials, got %d", recEmpty.Code)
	}
}

func TestCorsNoArgsSafeDefault(t *testing.T) {
	r := New()
	r.Use(Cors())
	r.Get("/open", func(c *Context) { c.Text("hi") })
	h := r.Handler()

	req := httptest.NewRequest(http.MethodGet, "/open", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("expected wildcard *, got %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("expected no Allow-Credentials on Cors(), got %q", got)
	}
}

func TestResponseWrappersUnwrapAndDefaultStatus(t *testing.T) {
	base := httptest.NewRecorder()
	sr := &StatusRecorder{ResponseWriter: base, Status: http.StatusOK}
	if sr.Unwrap() != base {
		t.Fatal("StatusRecorder.Unwrap mismatch")
	}

	rw := &responseWriterWithStatus{ResponseWriter: base, status: http.StatusOK}
	if rw.Unwrap() != base {
		t.Fatal("responseWriterWithStatus.Unwrap mismatch")
	}
	if rw.status != http.StatusOK {
		t.Fatalf("expected default status 200, got %d", rw.status)
	}
}

func TestContextJsonContentType(t *testing.T) {
	r := New()
	r.Get("/j", func(c *Context) {
		c.Json(map[string]string{"hello": "world"})
	})

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/j", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("unexpected Content-Type: %q", rec.Header().Get("Content-Type"))
	}
	if rec.Body.String() != "{\"hello\":\"world\"}\n" {
		t.Fatalf("unexpected body: %q", rec.Body.String())
	}
}

func TestToSlug(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"Hello World Go", "hello-world-go"},
		{"Café Résumé", "cafe-resume"},
		{"  --Hello,   World!--  ", "hello-world"},
		{"&eacute;cole", "ecole"},
		{"&Eacute;cole", "ecole"},
		{"a &amp; b", "a-b"},
		{"foo&#39;bar", "foo-bar"},
		{"a\tb\nc", "a-b-c"},
		{"100% Pure Go!", "100-pure-go"},
		{"a/b_c", "a-b-c"},
		{"---", ""},
		{"", ""},
	}
	for _, tc := range tests {
		got, err := ToSlug(tc.in)
		if err != nil {
			t.Fatalf("ToSlug(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("ToSlug(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
