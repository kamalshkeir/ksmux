package ksmux

import (
	"html/template"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kamalshkeir/kmap"
)

var (
	firstRouter *Router
	// context templates
	globalRenderHooksMu sync.Mutex
	globalRenderHooks   atomic.Pointer[[]globalRenderHook]
	rawTemplates        = kmap.New[string, *template.Template]()
	// docs
	DocsOutJson           = "."
	DocsEntryFile         = "ksmuxdocs/ksmuxdocs.go"
	OnDocsGenerationReady = func() {}
	// ctx cookies
	COOKIES_Expires  = 30 * 24 * time.Hour
	COOKIES_SameSite = http.SameSiteLaxMode
	COOKIES_HttpOnly = true
	COOKIES_SECURE   = false
)
