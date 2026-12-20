package ksmux

import (
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/kamalshkeir/lg"
)

const proxyBufferSize = 32 * 1024

type proxyBufPool struct {
	pool sync.Pool
}

func (p *proxyBufPool) Get() []byte {
	if bp, ok := p.pool.Get().(*[]byte); ok {
		return *bp
	}
	return make([]byte, proxyBufferSize)
}

func (p *proxyBufPool) Put(b []byte) {
	if cap(b) >= proxyBufferSize {
		b = b[:proxyBufferSize]
		p.pool.Put(&b)
	}
}

var defaultProxyBufferPool = &proxyBufPool{}

func newConfiguredProxy(urll *url.URL) *httputil.ReverseProxy {
	proxy := httputil.NewSingleHostReverseProxy(urll)
	proxy.BufferPool = defaultProxyBufferPool
	proxy.Transport = &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}

	proxy.Director = func(r *http.Request) {
		originalHost := r.Host
		originalScheme := r.Header.Get("X-Forwarded-Proto")
		if originalScheme == "" {
			if r.TLS != nil {
				originalScheme = "https"
			} else {
				originalScheme = "http"
			}
		}

		r.URL.Host = urll.Host
		r.URL.Scheme = urll.Scheme

		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/*path")
		if r.URL.Path == "" {
			r.URL.Path = "/"
		}

		r.Host = urll.Host
		r.Header.Set("X-Forwarded-Host", originalHost)
		r.Header.Set("X-Forwarded-Proto", originalScheme)
		if r.Header.Get("X-Real-IP") == "" {
			if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
				r.Header.Set("X-Real-IP", ip)
			} else {
				r.Header.Set("X-Real-IP", r.RemoteAddr)
			}
		}
	}

	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.Error(w, "Proxy Error", http.StatusBadGateway)
	}

	proxy.ModifyResponse = func(r *http.Response) error {
		if r.Header.Get("X-Content-Type-Options") == "" {
			r.Header.Set("X-Content-Type-Options", "nosniff")
		}
		r.Header.Set("X-Proxied-By", "KSMUX")
		return nil
	}

	return proxy
}

func proxyMid(router *Router) func(http.Handler) http.Handler {
	return func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host := r.Host
			if hostWithoutPort, _, err := net.SplitHostPort(host); err == nil {
				host = hostWithoutPort
			}
			host = strings.TrimSuffix(host, ":")

			targetRouter := router
			if targetRouter == nil {
				targetRouter = GetFirstRouter()
			}

			if targetRouter != nil {
				if v, ok := targetRouter.proxies.Get(host); ok {
					if rtr, ok := v.(*Router); ok {
						var h http.Handler = rtr
						if len(rtr.middlewares) > 0 {
							for i := range rtr.middlewares {
								if i == 0 {
									h = rtr.middlewares[0](rtr)
								} else {
									h = rtr.middlewares[i](h)
								}
							}
						}
						h.ServeHTTP(w, r)
						return
					}
					v.ServeHTTP(w, r)
					return
				}
			}
			h.ServeHTTP(w, r)
		})
	}
}

// ReverseProxy reverse proxy to host and url
// like ReverseProxy("subdomain.domain.com", "http://127.0.0.1:18379")
// like ReverseProxy("subdomain.domain.com", "http://127.0.0.1:18379")
// like ReverseProxy("anotherdomain.com", "http://127.0.0.1:8080")
func (router *Router) ReverseProxy(host, toURL string) (newRouter *Router) {
	urll, err := url.Parse(toURL)
	if lg.CheckError(err) {
		return
	}
	if strings.Contains(host, "*") {
		lg.ErrorC("contain wildcard, Not Allowed", "host", host)
		return
	}

	if strings.Contains(host, "/") {
		lg.ErrorC("contain slash symbol '/', Not Allowed", "host", host)
		return
	}
	if in := strings.Index(host, ":"); in > -1 {
		host = host[:in]
		lg.WarnC("Port is ignored in host")
	}
	proxy := newConfiguredProxy(urll)
	// Appended last on purpose: Handler() wraps in reverse order, so the last
	// registered middleware is the innermost one. proxyMid short-circuits on a
	// matching Host, so it has to sit closest to the router for the global
	// middlewares to still run on proxied hosts.
	if router.proxies.Len() == 0 {
		router.middlewares = append(router.middlewares, proxyMid(router))
	}
	newRouter = New()
	_ = router.proxies.Set(host, newRouter)

	handler := func(c *Context) {
		proxy.ServeHTTP(c.ResponseWriter, c.Request)
	}

	newRouter.Get("/", handler)
	newRouter.Post("/", handler)
	newRouter.Put("/", handler)
	newRouter.Delete("/", handler)
	newRouter.Patch("/", handler)
	newRouter.Options("/", handler)
	newRouter.Head("/", handler)

	newRouter.Get("/*path", handler)
	newRouter.Post("/*path", handler)
	newRouter.Put("/*path", handler)
	newRouter.Delete("/*path", handler)
	newRouter.Patch("/*path", handler)
	newRouter.Options("/*path", handler)
	newRouter.Head("/*path", handler)

	return newRouter
}
