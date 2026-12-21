package ksmux

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kamalshkeir/ksmux/gzip"
)

type fjRole string
type fjUserID int64

type fjAddress struct {
	City    string `json:"city"`
	Zip     string `json:"zip,omitempty"`
	Country string `json:"country"`
}

type fjAuditEmbed struct {
	Version   int    `json:"version"`
	ShadowMe  string `json:"shadow"`
	UpdatedBy string `json:"updated_by,omitempty"`
}

type fjPtrEmbed struct {
	TenantID string `json:"tenant_id"`
	Region   string `json:"region,omitempty"`
}

type fjunexportedEmbed struct {
	PromotedFromUnexported string `json:"promoted_unexported"`
	hiddenField            string
}

type fjAmbA struct {
	Conflict int
	TaggedW  string `json:"winner"`
}

type fjAmbB struct {
	Conflict int
	Winner   string
}

type fjValMarshaler struct {
	Code int
}

func (m fjValMarshaler) MarshalJSON() ([]byte, error) {
	return []byte(`{ "custom_val" : ` + itoaTest(m.Code) + ` }`), nil
}

type fjPtrOnlyMarshaler struct {
	Secret int `json:"secret"`
}

func (m *fjPtrOnlyMarshaler) MarshalJSON() ([]byte, error) {
	if m == nil {
		return []byte("null"), nil
	}
	return []byte(`"ptr:` + itoaTest(m.Secret) + `"`), nil
}

type fjTextVal struct {
	Label string
}

func (t fjTextVal) MarshalText() ([]byte, error) {
	return []byte("txt<" + t.Label + ">"), nil
}

type fjFastCustom struct {
	Tag string
}

func (f fjFastCustom) MarshalKSMUXTo(dst []byte) []byte {
	dst = append(dst, `{"fast":"`...)
	dst = appendEscapedJSONBody(dst, f.Tag)
	return append(dst, `"}`...)
}

type fjDirectPtrStruct struct {
	Addr *fjAddress
}

type fjKormArticle struct {
	fjAuditEmbed
	*fjPtrEmbed
	fjunexportedEmbed
	fjAmbA
	fjAmbB

	ID          fjUserID        `json:"id"`
	Slug        string          `json:"slug"`
	Title     string   `json:"title"`
	Shadow    string   `json:"shadow"`
	Ignored   string   `json:"-"`
	Published   bool            `json:"published"`
	OmitBool    bool            `json:"omit_bool,omitempty"`
	Views       int             `json:"views"`
	Rating      float64         `json:"rating"`
	TinyFloat   float64         `json:"tiny_float"`
	HugeFloat   float64         `json:"huge_float"`
	StrInt      int64           `json:"str_int,string"`
	StrBool     bool            `json:"str_bool,string"`
	StrQuote    string          `json:"str_quote,string"`
	StrPtr      *int            `json:"str_ptr,string"`
	Role        fjRole          `json:"role"`
	Tags        []string        `json:"tags"`
	EmptyTags   []string        `json:"empty_tags"`
	NilTags     []string        `json:"nil_tags"`
	OmitTags    []string        `json:"omit_tags,omitempty"`
	Scores      []int           `json:"scores"`
	Flags       [3]bool         `json:"flags"`
	FixedBytes  [3]byte         `json:"fixed_bytes"`
	Payload     []byte          `json:"payload"`
	Raw         json.RawMessage `json:"raw"`
	Num         json.Number     `json:"num"`
	EmptyNum    json.Number     `json:"empty_num"`
	Address     fjAddress       `json:"address"`
	OptAddress  *fjAddress      `json:"opt_address,omitempty"`
	AuthorNote  *string         `json:"author_note"`
	CreatedAt   time.Time       `json:"created_at"`
	DeletedAt   *time.Time      `json:"deleted_at"`
	ValM        fjValMarshaler  `json:"val_m"`
	TextM       fjTextVal       `json:"text_m"`
	Meta        any             `json:"meta"`
	ErrIface    error           `json:"err_iface,omitempty"`
	Related     []fjAddress     `json:"related"`
	PtrRelated  []*fjAddress    `json:"ptr_related"`
	unexported  int
}

func itoaTest(v int) string {
	var b [20]byte
	return string(appendIntTest(b[:0], int64(v)))
}

func appendIntTest(dst []byte, v int64) []byte {
	if v == 0 {
		return append(dst, '0')
	}
	if v < 0 {
		dst = append(dst, '-')
		v = -v
	}
	var tmp [20]byte
	i := len(tmp)
	for v > 0 {
		i--
		tmp[i] = byte('0' + v%10)
		v /= 10
	}
	return append(dst, tmp[i:]...)
}

func stdMarshalNoEscapeHTML(t *testing.T, v any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatalf("stdlib Encode failed: %v", err)
	}
	s := buf.String()
	return strings.TrimSuffix(s, "\n")
}

func assertFastJSONMatchesStdlib(t *testing.T, label string, v any) {
	t.Helper()
	want := stdMarshalNoEscapeHTML(t, v)
	gotBytes, err := AppendJSON(nil, v)
	if err != nil {
		t.Fatalf("%s: AppendJSON failed: %v", label, err)
	}
	got := string(gotBytes)
	if got != want {
		t.Fatalf("%s: JSON mismatch\n got: %s\nwant: %s", label, got, want)
	}
}

func TestFastJSONParityWithStdlib(t *testing.T) {
	ts := time.Date(2026, 12, 20, 23, 33, 21, 123456789, time.UTC)
	note := "Hello \"KSMUX\" \\ \n\t\r\x00\x1f Café 🚀 مرحبا 你好 <tag> & more!"
	strPtrVal := 77

	art := fjKormArticle{
		fjAuditEmbed: fjAuditEmbed{
			Version:   3,
			ShadowMe:  "should_be_shadowed",
			UpdatedBy: "kamal",
		},
		fjPtrEmbed: &fjPtrEmbed{
			TenantID: "t_99",
		},
		fjunexportedEmbed: fjunexportedEmbed{
			PromotedFromUnexported: "yes_promoted",
			hiddenField:            "secret",
		},
		fjAmbA: fjAmbA{
			Conflict: 1,
			TaggedW:  "tagged_wins_same_depth",
		},
		fjAmbB: fjAmbB{
			Conflict: 2,
			Winner:   "untagged_loses",
		},
		ID:          42,
		Slug:        "ksmux-fast-json",
		Title:     note,
		Shadow:    "outer_wins",
		Ignored:   "never_seen",
		Published:   true,
		OmitBool:    false,
		Views:       128000,
		Rating:      4.95,
		TinyFloat:   1e-9,
		HugeFloat:   1e25,
		StrInt:      -9007199254740991,
		StrBool:     true,
		StrQuote:    `quote"inside\str`,
		StrPtr:      &strPtrVal,
		Role:        "architect",
		Tags:        []string{"go", "zero-alloc", "swar-64bit-scan-test-long-string"},
		EmptyTags:   []string{},
		NilTags:     nil,
		OmitTags:    []string{},
		Scores:      []int{10, 20, 30},
		Flags:       [3]bool{true, false, true},
		FixedBytes:  [3]byte{7, 8, 9},
		Payload:     []byte("binary\x00payload!"),
		Raw:         json.RawMessage(`{ "spaced" : [ 1 , true , "a : b" ] }`),
		Num:         json.Number("12345.6789"),
		EmptyNum:    json.Number(""),
		Address:     fjAddress{City: "Paris", Country: "FR"},
		OptAddress:  nil,
		AuthorNote:  &note,
		CreatedAt:   ts,
		DeletedAt:   nil,
		ValM:        fjValMarshaler{Code: 201},
		TextM:       fjTextVal{Label: "v1"},
		Meta:        &fjAddress{City: "Lyon", Zip: "69000", Country: "FR"},
		Related: []fjAddress{
			{City: "Nice", Country: "FR"},
			{City: "Marseille", Zip: "13000", Country: "FR"},
		},
		PtrRelated: []*fjAddress{
			{City: "Bordeaux", Country: "FR"},
			nil,
		},
		unexported: 999,
	}

	t.Run("full_struct_pointer", func(t *testing.T) {
		assertFastJSONMatchesStdlib(t, "ptr", &art)
	})

	t.Run("full_struct_value", func(t *testing.T) {
		assertFastJSONMatchesStdlib(t, "val", art)
	})

	t.Run("literal_dash_tag", func(t *testing.T) {
		// Constructed via reflect.StructOf so staticcheck SA5008 does not flag `json:"-,"`.
		dashStructType := reflect.StructOf([]reflect.StructField{
			{
				Name: "LiteralDash",
				Type: reflect.TypeFor[string](),
				Tag:  reflect.StructTag(`json:"-,"`),
			},
			{
				Name: "Skipped",
				Type: reflect.TypeFor[string](),
				Tag:  reflect.StructTag(`json:"-"`),
			},
		})
		rv := reflect.New(dashStructType)
		rv.Elem().Field(0).SetString("dash_value")
		rv.Elem().Field(1).SetString("ignored")
		assertFastJSONMatchesStdlib(t, "dash_ptr", rv.Interface())
		assertFastJSONMatchesStdlib(t, "dash_val", rv.Elem().Interface())
	})

	t.Run("nil_embedded_pointer_and_first_field_omitted", func(t *testing.T) {
		type omitFirst struct {
			*fjPtrEmbed
			A string `json:"a,omitempty"`
			B int    `json:"b,omitempty"`
			C bool   `json:"c"`
		}
		assertFastJSONMatchesStdlib(t, "omit_first_false", &omitFirst{C: false})
		assertFastJSONMatchesStdlib(t, "omit_first_true", &omitFirst{B: 5, C: true})
		assertFastJSONMatchesStdlib(t, "all_omitted", &struct {
			A string `json:"a,omitempty"`
			B []int  `json:"b,omitempty"`
		}{})
	})

	t.Run("direct_iface_single_pointer_struct_by_value_and_ptr", func(t *testing.T) {
		box := fjDirectPtrStruct{Addr: &fjAddress{City: "Toulouse", Country: "FR"}}
		assertFastJSONMatchesStdlib(t, "direct_val", box)
		assertFastJSONMatchesStdlib(t, "direct_ptr", &box)
		assertFastJSONMatchesStdlib(t, "direct_nil_val", fjDirectPtrStruct{})
	})

	t.Run("pointer_receiver_marshaler_addressability_parity", func(t *testing.T) {
		type holder struct {
			M fjPtrOnlyMarshaler `json:"m"`
		}
		h := holder{M: fjPtrOnlyMarshaler{Secret: 99}}
		// Addressable (&h): (*fjPtrOnlyMarshaler).MarshalJSON MUST run.
		assertFastJSONMatchesStdlib(t, "holder_ptr", &h)
		// Non-addressable value (h): must encode fjPtrOnlyMarshaler as a plain struct!
		assertFastJSONMatchesStdlib(t, "holder_val", h)
		// Nil *fjPtrOnlyMarshaler must encode as null without panicking.
		var nilPtr *fjPtrOnlyMarshaler
		assertFastJSONMatchesStdlib(t, "top_nil_ptr_marshaler", nilPtr)
		assertFastJSONMatchesStdlib(t, "top_ptr_marshaler", &fjPtrOnlyMarshaler{Secret: 12})
	})

	t.Run("scalars_slices_arrays_and_float_cutoffs", func(t *testing.T) {
		cases := []any{
			nil,
			true,
			false,
			0,
			-42,
			int8(-128),
			int16(32000),
			int32(-2000000),
			int64(9223372036854775807),
			uint(42),
			uint8(255),
			uint16(65535),
			uint32(4000000000),
			uint64(18446744073709551615),
			float32(0),
			float32(1e-7),
			float32(1e22),
			float64(0),
			math.Copysign(0, -1),
			float64(1e-6),
			float64(1e-7),
			float64(1e20),
			float64(1e21),
			"",
			"short",
			"exactly8",
			"sixteen_bytes_ok",
			"quote_at_boundary_7\"after_and_slash\\end",
			[]string(nil),
			[]string{},
			[]string{"a", "b"},
			[]int64{1, -2, 3},
			[]float64{1.5, 2.5},
			[]byte(nil),
			[]byte{},
			[]byte{1, 2, 3, 4},
			[0]int{},
			[2]string{"x", "y"},
			map[string]string(nil),
			map[string]string{"only": "one"},
			map[string]int{"only": 7},
			map[string]int64{"only": 99},
			map[string]bool{"only": true},
			map[string]float64{"only": 3.5},
			map[int]string{1: "one", 2: "two"},
		}
		for i, tc := range cases {
			assertFastJSONMatchesStdlib(t, "case_"+itoaTest(i), tc)
		}
	})

	t.Run("fast_ksmux_appender", func(t *testing.T) {
		got, err := AppendJSON(nil, fjFastCustom{Tag: `v"2`})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(got) != `{"fast":"v\"2"}` {
			t.Fatalf("got %s", got)
		}
	})

	t.Run("time_rfc3339nano_zones_and_fractions", func(t *testing.T) {
		times := []time.Time{
			{},
			time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
			time.Date(2026, 1, 2, 3, 4, 5, 1, time.UTC),
			time.Date(2026, 1, 2, 3, 4, 5, 100000000, time.UTC),
			time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.FixedZone("CET", 2*3600)),
			time.Date(2026, 12, 31, 23, 59, 59, 999999000, time.FixedZone("IST_NEG", -(5*3600+30*60))),
			time.Date(2026, 6, 15, 12, 0, 0, 0, time.FixedZone("CUSTOM_ZERO", 0)),
			time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC),
		}
		for i, tm := range times {
			assertFastJSONMatchesStdlib(t, "time_"+itoaTest(i), tm)
			type wrap struct {
				T time.Time `json:"t"`
			}
			assertFastJSONMatchesStdlib(t, "wrap_time_"+itoaTest(i), &wrap{T: tm})
		}
	})
}

func TestFastJSONErrorsAndCycles(t *testing.T) {
	if _, err := AppendJSON(nil, math.NaN()); err == nil {
		t.Fatal("expected error for NaN")
	}
	if _, err := AppendJSON(nil, math.Inf(1)); err == nil {
		t.Fatal("expected error for +Inf")
	}
	if _, err := AppendJSON(nil, make(chan int)); err == nil {
		t.Fatal("expected error for chan")
	}
	if _, err := AppendJSON(nil, func() {}); err == nil {
		t.Fatal("expected error for func")
	}
	if _, err := AppendJSON(nil, json.RawMessage(`{invalid`)); err == nil {
		t.Fatal("expected error for invalid RawMessage")
	}
	if _, err := AppendJSON(nil, json.Number(`01invalid`)); err == nil {
		t.Fatal("expected error for invalid json.Number")
	}
	if _, err := AppendJSON(nil, time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("expected error for out-of-range time.Time year")
	}

	type node struct {
		Val  int   `json:"val"`
		Next *node `json:"next"`
	}
	n := &node{Val: 1}
	n.Next = n
	if _, err := AppendJSON(nil, n); err == nil {
		t.Fatal("expected cycle depth error on self-referential struct")
	}

	// Mutually recursive structs where one member has an `any` field must never
	// be misclassified as pureReady regardless of map iteration order.
	type mutB struct {
		A    any `json:"a,omitempty"`
		Meta any `json:"meta"`
	}
	type mutA struct {
		Name string `json:"name"`
		Next *mutA  `json:"next,omitempty"`
		B    *mutB  `json:"b"`
	}
	r := New()
	r.Get("/mut", func(c *Context) {
		c.Json(mutA{
			Name: "root",
			B:    &mutB{Meta: map[string]int{"ok": 1}},
		})
	})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mut", nil))
	if rec.Body.String() != "{\"name\":\"root\",\"b\":{\"meta\":{\"ok\":1}}}\n" {
		t.Fatalf("unexpected mutually recursive output: %q", rec.Body.String())
	}
}

func TestContextJsonHelpersAndGzip(t *testing.T) {
	r := New()

	type respPayload struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
		OK   bool   `json:"ok"`
	}

	r.Get("/struct", func(c *Context) {
		c.Json(&respPayload{ID: 7, Name: "Kamal", OK: true})
	})
	r.Get("/val", func(c *Context) {
		c.Json(respPayload{ID: 8, Name: "Carbon", OK: true})
	})
	r.Get("/slice", func(c *Context) {
		c.Json([]respPayload{{ID: 1, Name: "A", OK: true}, {ID: 2, Name: "B", OK: false}})
	})
	r.Get("/err", func(c *Context) {
		c.Error("bad token")
	})
	r.Get("/ok", func(c *Context) {
		c.Status(http.StatusCreated).Success("done")
	})
	r.Get("/ret", func(c *Context) {
		c.Return("k1", "first", "count", 3, "k1", "overwritten")
	})
	r.Get("/ret_bad", func(c *Context) {
		c.Return(123, "bad_key")
	})

	// 1. Struct pointer via c.Json
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/struct", nil))
	wantBody := "{\"id\":7,\"name\":\"Kamal\",\"ok\":true}\n"
	if rec.Code != http.StatusOK || rec.Body.String() != wantBody {
		t.Fatalf("unexpected /struct: code=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("unexpected Content-Type: %q", rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("Content-Length") != itoaTest(len(wantBody)) {
		t.Fatalf("unexpected Content-Length: got %q want %d", rec.Header().Get("Content-Length"), len(wantBody))
	}

	// 2. Value struct via c.Json
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/val", nil))
	if rec.Body.String() != "{\"id\":8,\"name\":\"Carbon\",\"ok\":true}\n" {
		t.Fatalf("unexpected /val body: %q", rec.Body.String())
	}

	// 3. Slice via c.Json
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/slice", nil))
	if rec.Body.String() != "[{\"id\":1,\"name\":\"A\",\"ok\":true},{\"id\":2,\"name\":\"B\",\"ok\":false}]\n" {
		t.Fatalf("unexpected /slice body: %q", rec.Body.String())
	}

	// 4. c.Error
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/err", nil))
	if rec.Code != http.StatusBadRequest || rec.Body.String() != "{\"error\":\"bad token\"}\n" {
		t.Fatalf("unexpected /err: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// 5. c.Success with custom status
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ok", nil))
	if rec.Code != http.StatusCreated || rec.Body.String() != "{\"success\":\"done\"}\n" {
		t.Fatalf("unexpected /ok: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// 6. c.Return duplicate key overwrite semantics
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ret", nil))
	if rec.Body.String() != "{\"count\":3,\"k1\":\"overwritten\"}\n" {
		t.Fatalf("unexpected /ret body: %q", rec.Body.String())
	}

	// 7. GZIP middleware compatibility (Content-Length must be stripped when compressed)
	gzHandler := gzip.GZIP(r)
	req := httptest.NewRequest(http.MethodGet, "/struct", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec = httptest.NewRecorder()
	gzHandler.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip Content-Encoding, got %q", rec.Header().Get("Content-Encoding"))
	}
	if cl := rec.Header().Get("Content-Length"); cl != "" {
		t.Fatalf("expected empty Content-Length under gzip, got %q", cl)
	}
}

// zeroAllocResponseWriter simulates a warm net/http response writer whose
// header map and underlying network buffer are already allocated.
type zeroAllocResponseWriter struct {
	hdr    http.Header
	status int
	n      int
}

func (w *zeroAllocResponseWriter) Header() http.Header {
	return w.hdr
}

func (w *zeroAllocResponseWriter) WriteHeader(code int) {
	w.status = code
}

func (w *zeroAllocResponseWriter) Write(b []byte) (int, error) {
	w.n += len(b)
	return len(b), nil
}

func TestContextJsonZeroAllocations(t *testing.T) {
	type apiUser struct {
		ID        int64     `json:"id"`
		Username  string    `json:"username"`
		Email     string    `json:"email"`
		Active    bool      `json:"active"`
		Score     float64   `json:"score"`
		CreatedAt time.Time `json:"created_at"`
	}

	u := &apiUser{
		ID:        1024,
		Username:  "kamal",
		Email:     "kamal@ksmux.dev",
		Active:    true,
		Score:     99.95,
		CreatedAt: time.Date(2026, 12, 20, 23, 0, 0, 0, time.UTC),
	}
	users := []apiUser{*u, *u}

	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	ctx := &Context{
		ResponseWriter: zw,
		status:         http.StatusOK,
	}

	// Warm plan & sync.Pool once.
	ctx.Json(u)
	ctx.Json(*u)
	ctx.Json(users)
	ctx.Error("denied")
	ctx.Success("ok")

	allocsPtr := testing.AllocsPerRun(200, func() {
		ctx.status = http.StatusOK
		ctx.Json(u)
	})
	if allocsPtr != 0 {
		t.Fatalf("expected 0 allocs/op for c.Json(&struct), got %v", allocsPtr)
	}

	allocsVal := testing.AllocsPerRun(200, func() {
		ctx.status = http.StatusOK
		ctx.Json(*u)
	})
	if allocsVal != 0 {
		t.Fatalf("expected 0 allocs/op for c.Json(structVal), got %v", allocsVal)
	}

	allocsSlice := testing.AllocsPerRun(200, func() {
		ctx.status = http.StatusOK
		ctx.Json(users)
	})
	if allocsSlice != 0 {
		t.Fatalf("expected 0 allocs/op for c.Json(usersSlice), got %v", allocsSlice)
	}

	allocsErr := testing.AllocsPerRun(200, func() {
		ctx.status = http.StatusOK
		ctx.Error("invalid credentials")
	})
	if allocsErr != 0 {
		t.Fatalf("expected 0 allocs/op for c.Error(string), got %v", allocsErr)
	}

	allocsSucc := testing.AllocsPerRun(200, func() {
		ctx.status = http.StatusOK
		ctx.Success("done")
	})
	if allocsSucc != 0 {
		t.Fatalf("expected 0 allocs/op for c.Success(string), got %v", allocsSucc)
	}

	// Verify 0 allocs/op on a ~45 KB payload (32768 < len < 65536), even under -race
	// (where Go's sync.Pool randomly drops 25% of Put calls).
	largeUsers := make([]apiUser, 320)
	for i := range largeUsers {
		largeUsers[i] = *u
	}
	preBuf := make([]byte, 0, 65536)
	out0, _ := AppendJSON(preBuf[:0], &largeUsers)
	if len(out0) <= 32768 || len(out0) >= 65536 {
		t.Fatalf("expected payload between 32KB and 64KB, got %d bytes", len(out0))
	}
	if a := testing.AllocsPerRun(100, func() {
		out, _ := AppendJSON(preBuf[:0], &largeUsers)
		setContentLengthHeader(zw.hdr, len(out))
	}); a != 0 {
		t.Fatalf("expected 0 allocs/op for ~45KB AppendJSON + Content-Length (< 65536), got %v", a)
	}
}

func TestFastJSONConcurrentRace(t *testing.T) {
	type item struct {
		ID    int       `json:"id"`
		Title string    `json:"title"`
		OK    bool      `json:"ok"`
		TS    time.Time `json:"ts"`
	}
	now := time.Now().UTC()

	var wg sync.WaitGroup
	for g := 0; g < 24; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
			ctx := &Context{ResponseWriter: zw, status: http.StatusOK}
			it := &item{ID: id, Title: `Race "check" \ ok`, OK: id%2 == 0, TS: now}
			for i := 0; i < 200; i++ {
				ctx.Json(it)
				ctx.Error("boom")
				ctx.Return("id", id, "i", i)
			}
		}(g)
	}
	wg.Wait()
}

// --- Comparative Benchmarks: stdlib encoding/json vs KSMUX fast_json ---

type benchJSONUser struct {
	ID        int64     `json:"id"`
	Username  string    `json:"username"`
	Email     string    `json:"email"`
	Role      string    `json:"role"`
	Active    bool      `json:"active"`
	Balance   float64   `json:"balance"`
	Tags      []string  `json:"tags"`
	CreatedAt time.Time `json:"created_at"`
}

var benchSingleUser = &benchJSONUser{
	ID:        42198,
	Username:  "kamal_shkeir",
	Email:     "kamal@korm.dev",
	Role:      "admin",
	Active:    true,
	Balance:   14920.75,
	Tags:      []string{"go", "korm", "ksmux", "zero-alloc"},
	CreatedAt: time.Date(2026, 12, 20, 23, 30, 0, 0, time.UTC),
}

var benchUserList = func() []benchJSONUser {
	out := make([]benchJSONUser, 20)
	for i := range out {
		out[i] = *benchSingleUser
		out[i].ID = int64(i + 1)
	}
	return out
}()

func BenchmarkContextJson_StdlibEncoder_SingleStruct(b *testing.B) {
	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	b.ReportAllocs()
	for b.Loop() {
		zw.hdr["Content-Type"] = jsonContentTypeHeader
		zw.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(zw).Encode(benchSingleUser)
	}
}

func BenchmarkContextJson_KSMUX_SingleStruct(b *testing.B) {
	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	ctx := &Context{ResponseWriter: zw, status: http.StatusOK}
	ctx.Json(benchSingleUser)
	b.ReportAllocs()
	for b.Loop() {
		ctx.Json(benchSingleUser)
	}
}

func BenchmarkContextJson_StdlibEncoder_20Structs(b *testing.B) {
	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	b.ReportAllocs()
	for b.Loop() {
		zw.hdr["Content-Type"] = jsonContentTypeHeader
		zw.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(zw).Encode(benchUserList)
	}
}

//go:noinline
func getLocalBenchUsers() []benchJSONUser {
	return benchUserList
}

func BenchmarkContextJson_KSMUX_20Structs_LocalSliceVariants(b *testing.B) {
	b.Run("c.Json(docs)", func(b *testing.B) {
		zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
		ctx := &Context{ResponseWriter: zw, status: http.StatusOK}
		ctx.Json(getLocalBenchUsers())
		b.ReportAllocs()
		for b.Loop() {
			docs := getLocalBenchUsers()
			ctx.Json(docs)
		}
	})
	b.Run("c.Json(&docs)", func(b *testing.B) {
		zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
		ctx := &Context{ResponseWriter: zw, status: http.StatusOK}
		d0 := getLocalBenchUsers()
		ctx.Json(&d0)
		b.ReportAllocs()
		for b.Loop() {
			docs := getLocalBenchUsers()
			ctx.Json(&docs)
		}
	})
}

func BenchmarkContextJson_KSMUX_20Structs_Ptr(b *testing.B) {
	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	ctx := &Context{ResponseWriter: zw, status: http.StatusOK}
	ctx.Json(&benchUserList)
	b.ReportAllocs()
	for b.Loop() {
		ctx.Json(&benchUserList)
	}
}

func BenchmarkContextJson_KSMUX_20Structs_Slice(b *testing.B) {
	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	ctx := &Context{ResponseWriter: zw, status: http.StatusOK}
	ctx.Json(benchUserList)
	b.ReportAllocs()
	for b.Loop() {
		ctx.Json(benchUserList)
	}
}

func BenchmarkContextError_StdlibMap(b *testing.B) {
	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	b.ReportAllocs()
	for b.Loop() {
		zw.hdr["Content-Type"] = jsonContentTypeHeader
		zw.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(zw).Encode(map[string]any{"error": "unauthorized token"})
	}
}

func BenchmarkContextError_KSMUX(b *testing.B) {
	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	ctx := &Context{ResponseWriter: zw, status: http.StatusOK}
	ctx.Error("unauthorized token")
	b.ReportAllocs()
	for b.Loop() {
		ctx.status = http.StatusOK
		ctx.Error("unauthorized token")
	}
}

func BenchmarkContextReturn_StdlibMap(b *testing.B) {
	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	b.ReportAllocs()
	for b.Loop() {
		res := map[string]any{"status": "ok", "id": 42, "admin": true}
		zw.hdr["Content-Type"] = jsonContentTypeHeader
		zw.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(zw).Encode(res)
	}
}

func BenchmarkContextReturn_KSMUX(b *testing.B) {
	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	ctx := &Context{ResponseWriter: zw, status: http.StatusOK}
	ctx.Return("status", "ok", "id", 42, "admin", true)
	b.ReportAllocs()
	for b.Loop() {
		ctx.Return("status", "ok", "id", 42, "admin", true)
	}
}

func BenchmarkAppendJSON_Raw_vs_StdMarshal(b *testing.B) {
	b.Run("stdlib_Marshal", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			by, _ := json.Marshal(benchSingleUser)
			_, _ = io.Discard.Write(by)
		}
	})
	b.Run("KSMUX_AppendJSON", func(b *testing.B) {
		buf := make([]byte, 0, 512)
		buf, _ = AppendJSON(buf[:0], benchSingleUser)
		b.ReportAllocs()
		for b.Loop() {
			buf, _ = AppendJSON(buf[:0], benchSingleUser)
		}
	})
}

func BenchmarkJsonPatterns_MapVsStruct(b *testing.B) {
	type apiResp struct {
		Status string `json:"status"`
		ID     int    `json:"id"`
		Name   string `json:"name"`
		Admin  bool   `json:"admin"`
	}

	b.Run("1_BeforeBump_Stdlib_Map", func(b *testing.B) {
		zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
		n := 1
		b.ReportAllocs()
		for b.Loop() {
			n++
			zw.hdr["Content-Type"] = jsonContentTypeHeader
			zw.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(zw).Encode(map[string]any{
				"status": "ok",
				"id":     n,
				"name":   "Dr. Kamal",
				"admin":  true,
			})
		}
	})

	b.Run("2_AfterBump_c.Json_MapStrAny", func(b *testing.B) {
		zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
		ctx := &Context{ResponseWriter: zw, status: http.StatusOK}
		n := 1
		b.ReportAllocs()
		for b.Loop() {
			n++
			ctx.Json(map[string]any{
				"status": "ok",
				"id":     n,
				"name":   "Dr. Kamal",
				"admin":  true,
			})
		}
	})

	b.Run("3_AfterBump_c.Return_KV", func(b *testing.B) {
		zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
		ctx := &Context{ResponseWriter: zw, status: http.StatusOK}
		n := 1
		b.ReportAllocs()
		for b.Loop() {
			n++
			ctx.Return("status", "ok", "id", n, "name", "Dr. Kamal", "admin", true)
		}
	})

	b.Run("4_AfterBump_c.Json_StructValue_Dynamic", func(b *testing.B) {
		zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
		ctx := &Context{ResponseWriter: zw, status: http.StatusOK}
		n := 1
		ctx.Json(apiResp{Status: "ok", ID: n, Name: "Dr. Kamal", Admin: true})
		b.ReportAllocs()
		for b.Loop() {
			n++
			ctx.Json(apiResp{Status: "ok", ID: n, Name: "Dr. Kamal", Admin: true})
		}
	})

	b.Run("5_AfterBump_c.Json_StructPtr_Dynamic", func(b *testing.B) {
		zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
		ctx := &Context{ResponseWriter: zw, status: http.StatusOK}
		n := 1
		ctx.Json(&apiResp{Status: "ok", ID: n, Name: "Dr. Kamal", Admin: true})
		b.ReportAllocs()
		for b.Loop() {
			n++
			ctx.Json(&apiResp{Status: "ok", ID: n, Name: "Dr. Kamal", Admin: true})
		}
	})
}
