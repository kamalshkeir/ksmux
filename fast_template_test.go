package ksmux

import (
	"bytes"
	"html/template"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type ftUser struct {
	Username string
	Email    string
	Admin    bool
	Score    int
}

func (u ftUser) RoleLabel() string {
	if u.Admin {
		return "admin:" + u.Username
	}
	return "user:" + u.Username
}

func (u ftUser) Badge(prefix string) string {
	return prefix + " " + u.Username
}

func (u *ftUser) PtrBadge(prefix string) string {
	if u == nil {
		return "nil"
	}
	return prefix + "*" + u.Username
}

type ftEmbedVal struct {
	Embedded string
}

type ftEmbedPtr struct {
	PtrField string
}

type ftComplex struct {
	ftEmbedVal
	*ftEmbedPtr
	Title string
	Count int
	Price float64
}

type ftDirectIfaceBox struct {
	User *ftUser
}

type ftItem struct {
	ID    int
	Name  string
	Price int
	Tags  []string
	Show  bool
}

func assertFastMatchesHTML(t *testing.T, name, tmplSrc string, data map[string]any) {
	t.Helper()
	std := template.Must(template.New(name).Funcs(functions).Parse(tmplSrc))
	ft, ok := compileFastTemplate(std)
	if !ok {
		t.Fatalf("%s: expected template to compile to fast bytecode, got fallback", name)
	}

	var stdBuf bytes.Buffer
	if err := std.Execute(&stdBuf, data); err != nil {
		t.Fatalf("%s: html/template execute failed: %v", name, err)
	}

	vm := ft.render(data)
	got := string(vm.buf)
	releaseFastVM(vm)

	want := stdBuf.String()
	if got != want {
		t.Fatalf("%s: output mismatch\n got: %q\nwant: %q", name, got, want)
	}
}

func TestFastTemplateParity(t *testing.T) {
	items := []ftItem{
		{ID: 1, Name: `Alpha <script>&"1"</script> 'ok'`, Price: 10, Tags: []string{"a", "b"}, Show: true},
		{ID: 2, Name: "Beta", Price: 25, Tags: nil, Show: false},
		{ID: 3, Name: "Gamma & Delta", Price: 100, Tags: []string{"x"}, Show: true},
	}
	ptrItems := []*ftItem{&items[0], &items[2]}

	t.Run("escaping_and_loop", func(t *testing.T) {
		src := `<!DOCTYPE html><html><head><meta charset="utf-8"><title>{{.Title}}</title></head><body><h1>{{.Title}}</h1><ul>{{range .Items}}<li data-id="{{.ID}}" class="item">{{.Name}} ({{.Price}})</li>{{end}}</ul></body></html>`
		assertFastMatchesHTML(t, "escaping_and_loop", src, map[string]any{
			"Title": `KSMUX <Bench> & "Demo" 'test'`,
			"Items": items,
		})
	})

	t.Run("pointer_slice_and_nested_range", func(t *testing.T) {
		src := `<ul>{{range .Items}}{{if .Show}}<li data-id="{{.ID}}">{{.Name}}:{{range .Tags}}[{{.}}]{{else}}(none){{end}}</li>{{end}}{{end}}</ul>`
		assertFastMatchesHTML(t, "ptr_slice", src, map[string]any{
			"Items": ptrItems,
		})
	})

	t.Run("empty_range_else", func(t *testing.T) {
		src := `<ul>{{range .Items}}<li>{{.Name}}</li>{{else}}<li>empty</li>{{end}}</ul>`
		assertFastMatchesHTML(t, "empty_range_else", src, map[string]any{
			"Items": []ftItem{},
		})
		assertFastMatchesHTML(t, "nonempty_range_else", src, map[string]any{
			"Items": items[:1],
		})
	})

	t.Run("nested_struct_and_nil_ptr", func(t *testing.T) {
		src := `{{if .User}}{{.User.Username}}|{{.User.Email}}|{{.User.Score}}|{{if .User.Admin}}ADMIN{{else}}USER{{end}}{{else}}ANON{{end}}`
		assertFastMatchesHTML(t, "user_present", src, map[string]any{
			"User": &ftUser{Username: "kamal", Email: "k@example.com", Admin: true, Score: 42},
		})
		assertFastMatchesHTML(t, "user_nil", src, map[string]any{
			"User": (*ftUser)(nil),
		})
	})

	t.Run("direct_iface_single_pointer_struct", func(t *testing.T) {
		src := `{{if .Box.User}}{{.Box.User.Username}}{{else}}none{{end}}`
		assertFastMatchesHTML(t, "direct_iface_nonnil", src, map[string]any{
			"Box": ftDirectIfaceBox{User: &ftUser{Username: "direct"}},
		})
		assertFastMatchesHTML(t, "direct_iface_nil", src, map[string]any{
			"Box": ftDirectIfaceBox{User: nil},
		})
	})

	t.Run("embedded_value_and_pointer_struct", func(t *testing.T) {
		src := `{{.C.Title}}|{{.C.Embedded}}|{{.C.PtrField}}|{{.C.Count}}|{{.C.Price}}`
		assertFastMatchesHTML(t, "embedded", src, map[string]any{
			"C": ftComplex{
				ftEmbedVal: ftEmbedVal{Embedded: "ev"},
				ftEmbedPtr: &ftEmbedPtr{PtrField: "ep"},
				Title:      "T",
				Count:      7,
				Price:      12.5,
			},
		})
	})

	t.Run("layout_define_and_template_inlining", func(t *testing.T) {
		src := `{{define "base"}}<html><title>{{template "title" .}}</title><body>{{template "main" .}}</body></html>{{end}}{{define "title"}}{{.Title}}{{end}}{{define "main"}}<h1>{{$.Title}}</h1>{{range .Items}}<span>{{.Name}}</span>{{end}}{{end}}{{template "base" .}}`
		assertFastMatchesHTML(t, "layout", src, map[string]any{
			"Title": "Admin",
			"Items": items,
		})
	})

	t.Run("mapKV_inlined_partial", func(t *testing.T) {
		src := `{{define "nav"}}<nav>{{.User.Username}}|{{if .IsDoc}}DOC{{else}}USER{{end}}|{{.Label}}</nav>{{end}}{{template "nav" mapKV "User" .docUser "IsDoc" .isDoc "Label" "Home"}}|{{template "nav" (mapKV "User" .docUser "IsDoc" false "Label" "Paren")}}`
		assertFastMatchesHTML(t, "mapKV", src, map[string]any{
			"docUser": ftUser{Username: "dr_kamal"},
			"isDoc":   true,
		})
	})

	t.Run("mapKV_var_virtualized_and_dot_change", func(t *testing.T) {
		src := `{{define "nav"}}<nav>[{{.Label}}:{{.User.Username}}:{{if .IsDoc}}DOC{{else}}USR{{end}}:{{.LeakTest}}:{{range .Tags}}({{$.Label}}={{.}}){{end}}]</nav>{{end}}` +
			`{{$reqData := (mapKV "User" .User "PtrUser" .PtrUser "IsDoc" .IsDoc "Label" "TopNav" "Tags" .NavTags)}}` +
			`{{$plain := mapKV "User" .User "IsDoc" false "Label" "SubNav"}}` +
			`{{template "nav" $reqData}}|` +
			`{{template "nav" $plain}}|` +
			`{{if $reqData.IsDoc}}IS_DOC{{end}}|` +
			`{{$reqData.User.Username}}|` +
			`{{$reqData.Missing}}|{{$reqData.Missing.Sub}}|` +
			`{{$reqData.User.RoleLabel}}|{{$reqData.User.Badge "Dr."}}|{{$reqData.PtrUser.PtrBadge "Prof."}}|` +
			`{{range .Items}}<item name="{{.Name}}" doc="{{$reqData.User.Username}}">{{template "nav" $reqData}}</item>{{end}}`

		u := ftUser{Username: "kamal", Admin: true}
		assertFastMatchesHTML(t, "mapKV_var", src, map[string]any{
			"User":     u,
			"PtrUser":  &u,
			"IsDoc":    true,
			"NavTags":  []string{"a", "b"},
			"LeakTest": "MUST_NOT_LEAK_INTO_OVERLAY",
			"Items": []ftItem{
				{ID: 1, Name: "First"},
				{ID: 2, Name: "Second"},
			},
		})
	})

	t.Run("mapKV_var_eager_eval_and_dup_keys", func(t *testing.T) {
		seq := 0
		prev := functions["testNextSeq"]
		functions["testNextSeq"] = func() int {
			seq++
			return seq
		}
		defer func() {
			if prev == nil {
				delete(functions, "testNextSeq")
			} else {
				functions["testNextSeq"] = prev
			}
		}()

		src := `{{define "show"}}{{.N}}:{{.Dup}}{{end}}` +
			`{{$m := (mapKV "N" (testNextSeq) "Dup" (testNextSeq) "Dup" (testNextSeq))}}` +
			`{{$m.N}}|{{$m.Dup}}|{{range .Items}}[{{template "show" $m}}]{{end}}`

		std := template.Must(template.New("mapKV_seq").Funcs(functions).Parse(src))
		ft, ok := compileFastTemplate(std)
		if !ok {
			t.Fatal("expected mapKV_seq template to compile to fast bytecode")
		}
		data := map[string]any{"Items": []int{1, 2, 3}}

		seq = 0
		var stdBuf bytes.Buffer
		if err := std.Execute(&stdBuf, data); err != nil {
			t.Fatalf("html/template execute failed: %v", err)
		}
		seq = 0
		vm := ft.render(data)
		got := string(vm.buf)
		releaseFastVM(vm)

		if got != stdBuf.String() {
			t.Fatalf("eager eval mismatch\n got: %q\nwant: %q", got, stdBuf.String())
		}
	})

	t.Run("mapKV_var_non_virtualized_fallbacks", func(t *testing.T) {
		u := ftUser{Username: "dr_house", Admin: false}

		// 1. Whole-map passed to json
		assertFastMatchesHTML(t, "mapKV_json",
			`{{$reqData := (mapKV "Label" "Nav" "Active" true)}}{{json $reqData}}|{{$reqData.Label}}`,
			map[string]any{},
		)

		// 2. Whole-map passed to len
		assertFastMatchesHTML(t, "mapKV_len",
			`{{$reqData := (mapKV "A" 1 "B" 2 "C" 3)}}{{len $reqData}}|{{$reqData.B}}`,
			map[string]any{},
		)

		// 3. Variable reassigned with = inside an {{if}} branch
		srcAssign := `{{define "nav"}}<span>{{.Label}}:{{.User.Username}}</span>{{end}}` +
			`{{$reqData := (mapKV "User" .User "Label" "Guest")}}` +
			`{{if .IsDoc}}{{$reqData = (mapKV "User" .User "Label" "Doctor")}}{{end}}` +
			`{{template "nav" $reqData}}|{{$reqData.Label}}`
		assertFastMatchesHTML(t, "mapKV_assign_true", srcAssign, map[string]any{
			"User":  u,
			"IsDoc": true,
		})
		assertFastMatchesHTML(t, "mapKV_assign_false", srcAssign, map[string]any{
			"User":  u,
			"IsDoc": false,
		})
	})

	t.Run("builtins_and_ksmux_funcs", func(t *testing.T) {
		src := `{{$n := len .Items}}{{$n}}|{{if eq $n 3}}EQ{{end}}|{{if ne $n 1}}NE{{end}}|{{if gt $n 2}}GT{{end}}|{{if lt $n 5}}LT{{end}}|{{if and true (not false)}}AND{{end}}|{{if or false true}}OR{{end}}|{{index .Labels 1}}|{{add $n 10}}|{{safe .Raw}}|{{if contains .Text "hello"}}HAS{{end}}|{{if startWith .Text "hel"}}SW{{end}}|{{if finishWith .Text "rld"}}FW{{end}}|{{printf "%s=%d" "n" $n}}|{{json .Meta}}`
		assertFastMatchesHTML(t, "builtins", src, map[string]any{
			"Items":  items,
			"Labels": []string{"x", "y", "z"},
			"Raw":    "<b>ok</b>",
			"Text":   "Hello World",
			"Meta":   map[string]any{"k": "v"},
		})
	})

	t.Run("with_node", func(t *testing.T) {
		src := `{{with .User}}<span>{{.Username}}</span>{{else}}<span>guest</span>{{end}}`
		assertFastMatchesHTML(t, "with_set", src, map[string]any{
			"User": ftUser{Username: "alice"},
		})
		assertFastMatchesHTML(t, "with_nil", src, map[string]any{
			"User": nil,
		})
	})

	t.Run("pipes_and_builtin_formatters", func(t *testing.T) {
		now := time.Date(2026, 12, 20, 14, 30, 0, 0, time.UTC)
		src := `<div>{{.Title | slug}}|{{.Raw | safe}}|{{date .At}}|{{jsTime .At}}|{{truncate .Long 5}}|{{.Items | len}}|{{.Items | len | add 1}}</div>`
		assertFastMatchesHTML(t, "pipes_formatters", src, map[string]any{
			"Title": "Hello World Go",
			"Raw":   "<em>hi</em>",
			"At":    now,
			"Long":  "abcdefghij",
			"Items": items,
		})
	})

	t.Run("range_var_decls_and_shadowing", func(t *testing.T) {
		src := `<ul>{{range $i, $it := .Items}}<li data-i="{{$i}}">{{$it.Name}}{{range $j, $t := $it.Tags}}[{{$j}}:{{$t}}]{{end}}</li>{{end}}</ul>`
		assertFastMatchesHTML(t, "range_decls", src, map[string]any{
			"Items": items,
		})

		srcShadow := `{{range $i, $it := .Items}}[{{$i}}{{range $i, $t := $it.Tags}}:{{$i}}={{$t}}{{end}}:{{$i}}]{{end}}`
		assertFastMatchesHTML(t, "range_shadow", srcShadow, map[string]any{
			"Items": items,
		})
	})

	t.Run("custom_funcmap_and_pipe", func(t *testing.T) {
		prev := functions["testAddOne"]
		functions["testAddOne"] = func(n int) int { return n + 1 }
		defer func() {
			if prev == nil {
				delete(functions, "testAddOne")
			} else {
				functions["testAddOne"] = prev
			}
		}()

		src := `<ul>{{range $i, $it := .Items}}<li>{{$i | testAddOne}}. {{$it.Name}}</li>{{end}}</ul>`
		assertFastMatchesHTML(t, "custom_func_pipe", src, map[string]any{
			"Items": items,
		})
	})

	t.Run("safe_url_attributes", func(t *testing.T) {
		src := `<link rel="stylesheet" href="{{.Base}}/main.css"><script src="{{.Base}}/app.js"></script><a href="{{.Safe}}">ok</a><a href="{{.Bad}}">bad</a><a href="/post/{{.Slug}}">post</a>`
		assertFastMatchesHTML(t, "url_attrs", src, map[string]any{
			"Base": "/static",
			"Safe": "https://example.com?a=1&b=2",
			"Bad":  "javascript:alert(1)",
			"Slug": "hello-world",
		})
	})

	t.Run("script_string_literal_escaping", func(t *testing.T) {
		src := `<script>var p = "{{.Path}}"; var q = '{{.Msg}}';</script>`
		tmpl := template.Must(template.New("script_str").Funcs(functions).Parse(src))
		ft, ok := compileFastTemplate(tmpl)
		if !ok {
			t.Fatal("expected script string literal template to compile to fast bytecode")
		}
		vm := ft.render(map[string]any{
			"Path": "/admin",
			"Msg":  "a\"b'</script>\n\u2028\\",
		})
		got := string(vm.buf)
		releaseFastVM(vm)

		if !strings.Contains(got, `var p = "\/admin";`) {
			t.Fatalf("unexpected script path output: %q", got)
		}
		if strings.Contains(got, "</script>\n") || !strings.Contains(got, `\u003c\/script\u003e`) {
			t.Fatalf("expected </script> to be escaped safely, got: %q", got)
		}
		if !strings.Contains(got, `\'`) || !strings.Contains(got, `\"`) || !strings.Contains(got, `\n`) || !strings.Contains(got, `\u2028`) || !strings.Contains(got, `\\`) {
			t.Fatalf("expected JS string metacharacters to be escaped, got: %q", got)
		}
	})

	t.Run("call_builtin_and_method_with_args", func(t *testing.T) {
		at := time.Date(2026, 12, 20, 14, 30, 0, 0, time.UTC)
		type entry struct {
			Name      string
			UpdatedAt time.Time
			Fn        func() string
		}
		src := `<div>{{call .Entry.Fn | safe}}|{{.Entry.UpdatedAt.Format "Jan 02, 15:04"}}|{{call .Sum 4 5}}</div>`
		assertFastMatchesHTML(t, "call_and_method", src, map[string]any{
			"Entry": entry{
				Name:      "test",
				UpdatedAt: at,
				Fn:        func() string { return "<b>42</b>" },
			},
			"Sum": func(a, b int) int { return a + b },
		})
	})

	t.Run("boolean_html_attr_in_if", func(t *testing.T) {
		src := `<select>{{range .DBs}}<option value="{{.}}" {{if eq . $.Selected}}selected{{end}}>{{.}}</option>{{end}}</select><input type="text" {{if .Disabled}}disabled{{else}}autofocus{{end}}>`
		assertFastMatchesHTML(t, "bool_attr_if", src, map[string]any{
			"DBs":      []string{"main", "analytics"},
			"Selected": "analytics",
			"Disabled": true,
		})
		assertFastMatchesHTML(t, "bool_attr_else", src, map[string]any{
			"DBs":      []string{"main", "analytics"},
			"Selected": "main",
			"Disabled": false,
		})
	})

	t.Run("event_attr_js_string_escaping", func(t *testing.T) {
		src := `<img src="/a.png" onerror="this.onerror=null;this.src='{{.Fallback}}';"><button onclick='open("{{.ID}}")'>go</button>`
		tmpl := template.Must(template.New("event_attr").Funcs(functions).Parse(src))
		ft, reason := compileFastTemplateWithReason(tmpl)
		if reason != "" || ft == nil {
			t.Fatalf("expected event attr JS string template to compile fast, got reason=%q", reason)
		}
		vm := ft.render(map[string]any{
			"Fallback": `/img/x.png'"><` + "\n\\",
			"ID":       `42"'`,
		})
		got := string(vm.buf)
		releaseFastVM(vm)

		if !strings.Contains(got, `\u0027\u0022\u003e\u003c\n\\`) {
			t.Fatalf("expected double-safe unicode JS/HTML escaping in onerror, got: %q", got)
		}
		if !strings.Contains(got, `open("42\u0022\u0027")`) {
			t.Fatalf("expected double-safe unicode JS/HTML escaping in onclick, got: %q", got)
		}
	})
}

func TestFastTemplateFallback(t *testing.T) {
	prevJS := functions["testJS"]
	functions["testJS"] = func(s string) template.JS { return template.JS(s) }
	defer func() {
		if prevJS == nil {
			delete(functions, "testJS")
		} else {
			functions["testJS"] = prevJS
		}
	}()

	fallbacks := []struct {
		name string
		src  string
	}{
		{"script_bare_expr", `<script>const x = {{.Val}};</script>`},
		{"script_safe_expr", `<script>const x = "{{.Val | safe}}";</script>`},
		{"style_ctx", `<style>.a { color: {{.Color}}; }</style>`},
		{"onclick_bare_js", `<button onclick="{{.JS}}">click</button>`},
		{"onclick_safe_js_str", `<button onclick="fn('{{.JS | safe}}')">click</button>`},
		{"blocked_bool_attr_if", `<button {{if .Flag}}onclick{{end}}="x">click</button>`},
		{"style_attr", `<div style="{{.S}}">x</div>`},
		{"unquoted_attr", `<div id={{.ID}}>x</div>`},
		{"comment_ctx", `<!-- {{.Note}} -->`},
		{"safe_in_url_attr", `<a href="{{.URL | safe}}">go</a>`},
		{"js_return_func", `<div>{{testJS .Val}}</div>`},
		{"recursive_template", `{{define "rec"}}{{template "rec" .}}{{end}}{{template "rec" .}}`},
		{"divergent_if_ctx", `{{if .Flag}}<div class="{{end}}{{.Val}}`},
	}

	for _, tc := range fallbacks {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := template.Must(template.New(tc.name).Funcs(functions).Parse(tc.src))
			if ft, reason := compileFastTemplateWithReason(tmpl); reason == "" || ft != nil {
				t.Fatalf("%s: expected fallback to html/template with reason, got ft=%v reason=%q", tc.name, ft, reason)
			}
		})
	}
}

func TestBeforeRenderHtmlFastAndFallback(t *testing.T) {
	type docUser struct {
		Name string
	}
	type appGlobals struct {
		Request     *http.Request
		DocUser     *docUser
		IsDoc       bool
		HasAIAccess bool
		Shared      string
		Secret      string
	}
	type extraGlobals struct {
		KormVersion string
	}
	type reqOnlyGlobals struct {
		OnlyReq *http.Request
	}
	type pageBase struct {
		Title string
		Items []ftItem
	}
	type pageOverride struct {
		Title  string
		Shared string
		Items  []ftItem
	}

	const (
		hookApp  = "test-struct-app"
		hookKorm = "test-struct-korm"
		hookReq  = "test-struct-reqonly"
	)
	BeforeRenderHtml(hookApp, func(c *Context, g *appGlobals) {
		g.Request = c.Request
		g.Shared = "from-global"
		if c.Request.URL.Query().Get("doc") == "1" {
			g.IsDoc = true
			g.HasAIAccess = true
			g.DocUser = &docUser{Name: "Kamal"}
			g.Secret = "set-only-for-doc"
		}
	})
	BeforeRenderHtml(hookKorm, func(c *Context, g *extraGlobals) {
		g.KormVersion = "korm-v1"
	})
	BeforeRenderHtml(hookReq, func(c *Context, g *reqOnlyGlobals) {
		g.OnlyReq = c.Request
	})
	defer deleteBeforeRenderHtml(hookApp)
	defer deleteBeforeRenderHtml(hookKorm)
	defer deleteBeforeRenderHtml(hookReq)

	srcFast := `<div>{{.Title}}|{{.Shared}}|{{.KormVersion}}|{{.Secret}}|{{.OnlyReq.URL.Path}}|{{if .IsDoc}}{{.DocUser.Name}}{{end}}{{range .Items}}[{{.Name}}:{{$.HasAIAccess}}]{{end}}</div>`
	fastTmpl := template.Must(template.New("struct_fast.html").Funcs(functions).Parse(srcFast))
	cachedTemplates.Set("struct_fast.html", fastTmpl)
	ft, ok := compileFastTemplate(fastTmpl)
	if !ok {
		t.Fatal("expected struct_fast.html to compile fast")
	}
	cachedFastTemplates.Set("struct_fast.html", ft)
	defer cachedTemplates.Delete("struct_fast.html")
	defer cachedFastTemplates.Delete("struct_fast.html")

	srcFB := `<script>var x = {{.Shared}}; var k = {{.KormVersion}}; var t = {{.Title}};</script>`
	fbTmpl := template.Must(template.New("struct_fb.html").Funcs(functions).Parse(srcFB))
	cachedTemplates.Set("struct_fb.html", fbTmpl)
	cachedFastTemplates.Delete("struct_fb.html")
	defer cachedTemplates.Delete("struct_fb.html")

	SaveRawHtml(`<p>{{.Title}}|{{.Shared}}|{{.KormVersion}}</p>`, "struct_raw")
	defer rawTemplates.Delete("struct_raw")

	items := []ftItem{{Name: "A"}}
	r := New()
	r.Get("/base", func(c *Context) {
		c.Html("struct_fast.html", &pageBase{Title: "Base", Items: items})
	})
	r.Get("/override", func(c *Context) {
		c.Html("struct_fast.html", &pageOverride{Title: "Over", Shared: "from-page", Items: items})
	})
	r.Get("/map-nil", func(c *Context) {
		c.Html("struct_fast.html", nil)
	})
	r.Get("/map-override", func(c *Context) {
		c.Html("struct_fast.html", map[string]any{"Title": "Map", "Shared": "from-map", "Items": items})
	})
	r.Get("/fb", func(c *Context) {
		c.Html("struct_fb.html", &pageBase{Title: "FB"})
	})
	r.Get("/raw-named", func(c *Context) {
		_ = c.NamedRawHtml("struct_raw", map[string]any{"Title": "Named"})
	})
	r.Get("/raw", func(c *Context) {
		_ = c.RawHtml(`<p>{{.Title}}|{{.Shared}}|{{.KormVersion}}</p>`, map[string]any{"Title": "Inline"})
	})

	cases := []struct {
		url  string
		want string
	}{
		{"/base?doc=1", "<div>Base|from-global|korm-v1|set-only-for-doc|/base|Kamal[A:true]</div>"},
		// Second request without doc=1 verifies pooled struct fields were zeroed.
		{"/base", "<div>Base|from-global|korm-v1||/base|[A:false]</div>"},
		// Polymorphic struct root overriding a global field on the same template.
		{"/override?doc=1", "<div>Over|from-page|korm-v1|set-only-for-doc|/override|Kamal[A:true]</div>"},
		// Back to pageBase verifies inline cache still resolves global correctly.
		{"/base?doc=1", "<div>Base|from-global|korm-v1|set-only-for-doc|/base|Kamal[A:true]</div>"},
		// c.Html with nil (pooled map) and explicit map override.
		{"/map-nil?doc=1", "<div>|from-global|korm-v1|set-only-for-doc|/map-nil|Kamal</div>"},
		{"/map-override?doc=1", "<div>Map|from-map|korm-v1|set-only-for-doc|/map-override|Kamal[A:true]</div>"},
		// html/template fallback path.
		{"/fb", `<script>var x = "from-global"; var k = "korm-v1"; var t = "FB";</script>`},
		{"/raw-named", `<p>Named|from-global|korm-v1</p>`},
		{"/raw", `<p>Inline|from-global|korm-v1</p>`},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
		if rec.Body.String() != tc.want {
			t.Fatalf("url=%s got %q, want %q", tc.url, rec.Body.String(), tc.want)
		}
	}

	// Replacing a hook by uniqueName updates subsequent renders.
	BeforeRenderHtml(hookKorm, func(c *Context, g *extraGlobals) {
		g.KormVersion = "korm-v2"
	})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/base", nil))
	if want := "<div>Base|from-global|korm-v2||/base|[A:false]</div>"; rec.Body.String() != want {
		t.Fatalf("after replace got %q, want %q", rec.Body.String(), want)
	}

	// Concurrent stress test under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				u := "/base"
				want := "<div>Base|from-global|korm-v2||/base|[A:false]</div>"
				if (id+j)%2 == 0 {
					u = "/base?doc=1"
					want = "<div>Base|from-global|korm-v2|set-only-for-doc|/base|Kamal[A:true]</div>"
				}
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
				if rec.Body.String() != want {
					t.Errorf("concurrent url=%s got %q, want %q", u, rec.Body.String(), want)
					return
				}
			}
		}(i)
	}
	wg.Wait()

	// Non-struct T must panic.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic when registering non-struct type")
			}
		}()
		BeforeRenderHtml("bad", func(c *Context, g *int) {})
	}()
}

func TestContextHtmlParityAndFallback(t *testing.T) {
	type page struct {
		Title string
		Items []ftItem
	}
	data := &page{
		Title: `Demo <tag> & "q"`,
		Items: []ftItem{{ID: 1, Name: "One"}, {ID: 2, Name: "Two"}},
	}

	fastTmpl := template.Must(template.New("hd_fast.html").Funcs(functions).Parse(`<h1>{{.Title}}</h1><ul>{{range .Items}}<li data-id="{{.ID}}">{{.Name}}</li>{{end}}</ul>`))
	cachedTemplates.Set("hd_fast.html", fastTmpl)
	ft, ok := compileFastTemplate(fastTmpl)
	if !ok {
		t.Fatal("expected hd_fast.html to compile fast")
	}
	cachedFastTemplates.Set("hd_fast.html", ft)
	defer cachedTemplates.Delete("hd_fast.html")
	defer cachedFastTemplates.Delete("hd_fast.html")

	fbTmpl := template.Must(template.New("hd_fb.html").Funcs(functions).Parse(`<script>const x = {{.Title}};</script>`))
	cachedTemplates.Set("hd_fb.html", fbTmpl)
	cachedFastTemplates.Delete("hd_fb.html")
	defer cachedTemplates.Delete("hd_fb.html")

	r := New()
	r.Get("/fast", func(c *Context) {
		c.Html("hd_fast.html", data)
	})
	r.Get("/html", func(c *Context) {
		c.Html("hd_fast.html", map[string]any{"Title": data.Title, "Items": data.Items})
	})
	r.Get("/fallback", func(c *Context) {
		c.Html("hd_fb.html", data)
	})
	r.Get("/gzipped", func(c *Context) {
		c.SetHeader("Content-Encoding", "gzip")
		c.Html("hd_fast.html", data)
	})
	r.Get("/missing", func(c *Context) {
		c.Html("does_not_exist.html", data)
	})

	recFast := httptest.NewRecorder()
	r.ServeHTTP(recFast, httptest.NewRequest(http.MethodGet, "/fast", nil))
	recHTML := httptest.NewRecorder()
	r.ServeHTTP(recHTML, httptest.NewRequest(http.MethodGet, "/html", nil))

	if recFast.Body.String() != recHTML.Body.String() {
		t.Fatalf("Html body mismatch:\n got=%q\nwant=%q", recFast.Body.String(), recHTML.Body.String())
	}
	if recFast.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("unexpected Content-Type: %q", recFast.Header().Get("Content-Type"))
	}
	if recFast.Header().Get("Content-Length") != recHTML.Header().Get("Content-Length") {
		t.Fatalf("Content-Length mismatch: %q vs %q", recFast.Header().Get("Content-Length"), recHTML.Header().Get("Content-Length"))
	}

	recFB := httptest.NewRecorder()
	r.ServeHTTP(recFB, httptest.NewRequest(http.MethodGet, "/fallback", nil))
	if recFB.Code != http.StatusOK || !strings.Contains(recFB.Body.String(), "const x =") {
		t.Fatalf("fallback failed: code=%d body=%q", recFB.Code, recFB.Body.String())
	}

	recGZ := httptest.NewRecorder()
	r.ServeHTTP(recGZ, httptest.NewRequest(http.MethodGet, "/gzipped", nil))
	if got := recGZ.Header().Get("Content-Length"); got != "" {
		t.Fatalf("expected no Content-Length when Content-Encoding is set, got %q", got)
	}

	recMiss := httptest.NewRecorder()
	r.ServeHTTP(recMiss, httptest.NewRequest(http.MethodGet, "/missing", nil))
	if recMiss.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for missing template, got %d", recMiss.Code)
	}
}

func TestFastTemplateConcurrentRace(t *testing.T) {
	src := `<div>{{.Title}}{{range .Items}}<span data-id="{{.ID}}">{{.Name}}</span>{{end}}</div>`
	tmpl := template.Must(template.New("race").Funcs(functions).Parse(src))
	ft, ok := compileFastTemplate(tmpl)
	if !ok {
		t.Fatal("expected race template to compile")
	}
	data := map[string]any{
		"Title": "Race <Test>",
		"Items": []ftItem{
			{ID: 1, Name: "One"},
			{ID: 2, Name: "Two & Three"},
		},
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				vm := ft.render(data)
				if len(vm.buf) == 0 {
					t.Error("empty output")
				}
				releaseFastVM(vm)
			}
		}()
	}
	wg.Wait()
}

type benchHTMLPage struct {
	Title string
	Items []ftItem
}

var benchHTMLData = &benchHTMLPage{
	Title: "KSMUX Zero-Alloc Dashboard",
	Items: []ftItem{
		{ID: 1, Name: "Alpha Service", Price: 120, Show: true},
		{ID: 2, Name: "Beta Gateway", Price: 250, Show: true},
		{ID: 3, Name: "Gamma Proxy", Price: 89, Show: true},
		{ID: 4, Name: "Delta Storage", Price: 410, Show: true},
	},
}

const benchHTMLSrc = `<!DOCTYPE html><html><head><meta charset="utf-8"><title>{{.Title}}</title></head><body><h1>{{.Title}}</h1><ul>{{range .Items}}{{if .Show}}<li data-id="{{.ID}}">{{.Name}} - ${{.Price}}</li>{{end}}{{end}}</ul></body></html>`

// BenchmarkContextHtml_StdlibHtmlTemplate measures standard html/template + previous writeHTMLResponse headers.
func BenchmarkContextHtml_StdlibHtmlTemplate(b *testing.B) {
	tmpl := template.Must(template.New("bench_std.html").Funcs(functions).Parse(benchHTMLSrc))
	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	c := &Context{ResponseWriter: zw, status: http.StatusOK}

	b.ReportAllocs()
	for b.Loop() {
		buff := htmlBufPool.Get().(*bytes.Buffer)
		buff.Reset()
		_ = tmpl.Execute(buff, benchHTMLData)
		buf := buff.Bytes()

		h := c.ResponseWriter.Header()
		h["Content-Type"] = htmlContentTypeHeader
		if h.Get("Content-Encoding") == "" {
			c.SetHeader("Content-Length", strconv.Itoa(len(buf)))
		}
		c.SetStatus(http.StatusOK)
		_, _ = c.ResponseWriter.Write(buf)

		buff.Reset()
		htmlBufPool.Put(buff)
	}
}

// BenchmarkContextHtml_FastTemplate_OldWriteHTML simulates fast_template with the previous writeHTMLResponse
// (h.Get("Content-Encoding") + c.SetHeader("Content-Length", strconv.Itoa(len(buf)))).
func BenchmarkContextHtml_FastTemplate_OldWriteHTML(b *testing.B) {
	tmpl := template.Must(template.New("bench_old.html").Funcs(functions).Parse(benchHTMLSrc))
	ft, ok := compileFastTemplate(tmpl)
	if !ok {
		b.Fatal("expected template to compile")
	}
	cachedFastTemplates.Set("bench_old.html", ft)
	defer cachedFastTemplates.Delete("bench_old.html")

	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	c := &Context{ResponseWriter: zw, status: http.StatusOK}

	// Warm pool
	vm0 := ft.render(benchHTMLData)
	releaseFastVM(vm0)

	b.ReportAllocs()
	for b.Loop() {
		ftCached, _ := cachedFastTemplates.Get("bench_old.html")
		vm := ftCached.render(benchHTMLData)
		buf := vm.buf

		h := c.ResponseWriter.Header()
		h["Content-Type"] = htmlContentTypeHeader
		if h.Get("Content-Encoding") == "" {
			c.SetHeader("Content-Length", strconv.Itoa(len(buf)))
		}
		c.SetStatus(http.StatusOK)
		_, _ = c.ResponseWriter.Write(buf)

		releaseFastVM(vm)
	}
}

// BenchmarkContextHtml_FastTemplate_Current measures the real c.Html(...) path after the zero-alloc Content-Length optimization.
func BenchmarkContextHtml_FastTemplate_Current(b *testing.B) {
	tmpl := template.Must(template.New("bench_cur.html").Funcs(functions).Parse(benchHTMLSrc))
	ft, ok := compileFastTemplate(tmpl)
	if !ok {
		b.Fatal("expected template to compile")
	}
	cachedFastTemplates.Set("bench_cur.html", ft)
	defer cachedFastTemplates.Delete("bench_cur.html")

	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	c := &Context{ResponseWriter: zw, status: http.StatusOK}
	c.Html("bench_cur.html", benchHTMLData)

	b.ReportAllocs()
	for b.Loop() {
		c.Html("bench_cur.html", benchHTMLData)
	}
}

type benchMapKVPage struct {
	Title       string
	Request     *http.Request
	DocUser     *ftUser
	IsDoc       bool
	HasAIAccess bool
	Items       []ftItem
}

const benchMapKVVarSrc = `{{define "doctonav"}}<nav data-path="{{.Request.URL.Path}}"><span>{{.User.Username}}</span>{{if .IsDoc}}<b>DOC</b>{{end}}{{if .hasAIAccess}}<i>AI</i>{{end}}</nav>{{end}}` +
	`<!DOCTYPE html><html><body>` +
	`{{$reqData := (mapKV "Request" .Request "User" .DocUser "IsDoc" .IsDoc "hasAIAccess" .HasAIAccess)}}` +
	`{{template "doctonav" $reqData}}` +
	`{{if $reqData.IsDoc}}<h1>Dr. {{$reqData.User.Username}} - {{.Title}}</h1>{{end}}` +
	`<ul>{{range .Items}}{{if .Show}}<li data-doc="{{$reqData.User.Username}}">{{.Name}} - ${{.Price}}</li>{{end}}{{end}}</ul>` +
	`</body></html>`

var benchMapKVData = func() *benchMapKVPage {
	req, _ := http.NewRequest(http.MethodGet, "/dashboard/patients", nil)
	return &benchMapKVPage{
		Title:       "Patient Portal",
		Request:     req,
		DocUser:     &ftUser{Username: "dr_kamal", Admin: true, Score: 99},
		IsDoc:       true,
		HasAIAccess: true,
		Items:       benchHTMLData.Items,
	}
}()

func TestContextHtmlMapKVVarZeroAlloc(t *testing.T) {
	tmpl := template.Must(template.New("test_mapkv_var_zero.html").Funcs(functions).Parse(benchMapKVVarSrc))
	ft, ok := compileFastTemplate(tmpl)
	if !ok {
		t.Fatal("expected benchMapKVVarSrc to compile to fast bytecode")
	}
	cachedFastTemplates.Set("test_mapkv_var_zero.html", ft)
	defer cachedFastTemplates.Delete("test_mapkv_var_zero.html")

	var stdBuf bytes.Buffer
	if err := tmpl.Execute(&stdBuf, benchMapKVData); err != nil {
		t.Fatalf("html/template execute failed: %v", err)
	}

	rec := httptest.NewRecorder()
	cCheck := &Context{ResponseWriter: rec, status: http.StatusOK}
	cCheck.Html("test_mapkv_var_zero.html", benchMapKVData)
	if rec.Body.String() != stdBuf.String() {
		t.Fatalf("output mismatch\n got: %q\nwant: %q", rec.Body.String(), stdBuf.String())
	}

	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	c := &Context{ResponseWriter: zw, status: http.StatusOK}
	c.Html("test_mapkv_var_zero.html", benchMapKVData)

	allocs := testing.AllocsPerRun(200, func() {
		c.Html("test_mapkv_var_zero.html", benchMapKVData)
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op for virtualized mapKV variable c.Html, got %v", allocs)
	}
}

func BenchmarkContextHtml_MapKV_Var_PtrStruct(b *testing.B) {
	tmpl := template.Must(template.New("bench_mapkv_var.html").Funcs(functions).Parse(benchMapKVVarSrc))
	ft, ok := compileFastTemplate(tmpl)
	if !ok {
		b.Fatal("expected benchMapKVVarSrc to compile to fast bytecode")
	}
	cachedFastTemplates.Set("bench_mapkv_var.html", ft)
	defer cachedFastTemplates.Delete("bench_mapkv_var.html")

	zw := &zeroAllocResponseWriter{hdr: make(http.Header, 4)}
	c := &Context{ResponseWriter: zw, status: http.StatusOK}
	c.Html("bench_mapkv_var.html", benchMapKVData)

	b.ReportAllocs()
	for b.Loop() {
		c.Html("bench_mapkv_var.html", benchMapKVData)
	}
}
