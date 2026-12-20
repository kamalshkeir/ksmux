package ksmux

import (
	"bytes"
	"html/template"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

type ftUser struct {
	Username string
	Email    string
	Admin    bool
	Score    int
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
		src := `{{define "nav"}}<nav>{{.User.Username}}|{{if .IsDoc}}DOC{{else}}USER{{end}}|{{.Label}}</nav>{{end}}{{template "nav" mapKV "User" .docUser "IsDoc" .isDoc "Label" "Home"}}`
		assertFastMatchesHTML(t, "mapKV", src, map[string]any{
			"docUser": ftUser{Username: "dr_kamal"},
			"isDoc":   true,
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
}

func TestFastTemplateFallback(t *testing.T) {
	customFuncs := template.FuncMap{
		"customShout": func(s string) string { return s + "!" },
	}
	mergedFuncs := template.FuncMap{}
	for k, v := range functions {
		mergedFuncs[k] = v
	}
	for k, v := range customFuncs {
		mergedFuncs[k] = v
	}

	fallbacks := []struct {
		name string
		src  string
	}{
		{"script_ctx", `<script>const x = {{.Val}};</script>`},
		{"style_ctx", `<style>.a { color: {{.Color}}; }</style>`},
		{"href_attr", `<a href="{{.URL}}">go</a>`},
		{"src_attr", `<img src="{{.URL}}">`},
		{"onclick_attr", `<button onclick="{{.JS}}">click</button>`},
		{"style_attr", `<div style="{{.S}}">x</div>`},
		{"unquoted_attr", `<div id={{.ID}}>x</div>`},
		{"comment_ctx", `<!-- {{.Note}} -->`},
		{"custom_func", `<div>{{customShout .Val}}</div>`},
		{"recursive_template", `{{define "rec"}}{{template "rec" .}}{{end}}{{template "rec" .}}`},
		{"divergent_if_ctx", `{{if .Flag}}<div class="{{end}}{{.Val}}`},
	}

	for _, tc := range fallbacks {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := template.Must(template.New(tc.name).Funcs(mergedFuncs).Parse(tc.src))
			if ft, ok := compileFastTemplate(tmpl); ok || ft != nil {
				t.Fatalf("%s: expected fallback to html/template, but compiled to fast bytecode", tc.name)
			}
		})
	}
}

func TestBeforeRenderHtmlWithPooledNilMap(t *testing.T) {
	const hookName = "test-pooled-hook"
	BeforeRenderHtml(hookName, func(c *Context, data *map[string]any) {
		(*data)["Global"] = "from-hook"
	})
	defer beforeRenderHtml.Delete(hookName)

	const swapHook = "test-swap-hook"
	BeforeRenderHtml(swapHook, func(c *Context, data *map[string]any) {
		if c.Request.URL.Query().Get("swap") == "1" {
			*data = map[string]any{"Global": "swapped"}
		}
	})
	defer beforeRenderHtml.Delete(swapHook)

	tmpl := template.Must(template.New("pool_test.html").Funcs(functions).Parse(`<p>{{.Global}}</p>`))
	cachedTemplates.Set("pool_test.html", tmpl)
	ft, ok := compileFastTemplate(tmpl)
	if !ok {
		t.Fatal("expected pool_test.html to compile fast")
	}
	cachedFastTemplates.Set("pool_test.html", ft)
	defer cachedTemplates.Delete("pool_test.html")
	defer cachedFastTemplates.Delete("pool_test.html")

	r := New()
	r.Get("/p", func(c *Context) {
		c.Html("pool_test.html", nil)
	})

	for _, q := range []struct {
		url  string
		want string
	}{
		{"/p", "<p>from-hook</p>"},
		{"/p?swap=1", "<p>swapped</p>"},
		{"/p", "<p>from-hook</p>"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, q.url, nil)
		r.ServeHTTP(rec, req)
		if rec.Body.String() != q.want {
			t.Fatalf("url=%s got %q, want %q", q.url, rec.Body.String(), q.want)
		}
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
