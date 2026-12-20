package ksmux

import (
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kamalshkeir/kmap"
	"golang.org/x/time/rate"
)

// LimitStrategy defines how we identify requests for rate limiting
type LimitStrategy int

const (
	LimitByIP LimitStrategy = iota
	LimitByPath
	LimitByHeader
	LimitByIPAndPath
)

type limiterClient struct {
	limiter  *rate.Limiter
	lastSeen atomic.Int64 // unix nano
}

type compiledPathConfig struct {
	exact     string
	re        *regexp.Regexp
	rateEvery time.Duration
	burstsN   int
}

var (
	limited          = kmap.New[string, *limiterClient]()
	limiterQuit      chan struct{}
	defCheckEvery    = 5 * time.Minute
	defBlockDuration = 10 * time.Minute
	defRateEvery     = 10 * time.Minute
	defBurstsN       = 100
	defMessage       = "TOO MANY REQUESTS"
)

type PathConfig struct {
	Pattern   string        // Path pattern to match (supports wildcards with *)
	RateEvery time.Duration // Rate limit for this path
	BurstsN   int           // Burst limit for this path
}

type ConfigLimiter struct {
	Message        string           // default "TOO MANY REQUESTS"
	RateEvery      time.Duration    // default 10 min
	BurstsN        int              // default 100
	CheckEvery     time.Duration    // default 5 min
	BlockDuration  time.Duration    // default 10 min
	OnLimitReached func(c *Context) // Custom handler for when limit is reached
	Strategy       LimitStrategy    // Strategy for rate limiting
	HeaderName     string           // Header name for LimitByHeader strategy
	PathConfigs    []PathConfig     // Path-specific configurations
}

func compilePathConfigs(configs []PathConfig) []compiledPathConfig {
	if len(configs) == 0 {
		return nil
	}
	out := make([]compiledPathConfig, 0, len(configs))
	for _, conf := range configs {
		cc := compiledPathConfig{
			rateEvery: conf.RateEvery,
			burstsN:   conf.BurstsN,
		}
		if strings.Contains(conf.Pattern, "*") {
			pattern := "^" + strings.ReplaceAll(regexp.QuoteMeta(conf.Pattern), `\*`, ".*") + "$"
			if re, err := regexp.Compile(pattern); err == nil {
				cc.re = re
				out = append(out, cc)
			}
			continue
		}
		cc.exact = conf.Pattern
		out = append(out, cc)
	}
	return out
}

func matchPathConfig(path string, configs []compiledPathConfig) *compiledPathConfig {
	for i := range configs {
		cc := &configs[i]
		if cc.re != nil {
			if cc.re.MatchString(path) {
				return cc
			}
		} else if cc.exact == path {
			return cc
		}
	}
	return nil
}

func getLimiterKey(c *Context, strategy LimitStrategy, headerName string) string {
	switch strategy {
	case LimitByPath:
		return c.Request.URL.Path
	case LimitByHeader:
		return c.Request.Header.Get(headerName)
	case LimitByIPAndPath:
		ip, _, _ := net.SplitHostPort(c.Request.RemoteAddr)
		return ip + ":" + c.Request.URL.Path
	default: // LimitByIP
		ip, _, _ := net.SplitHostPort(c.Request.RemoteAddr)
		return ip
	}
}

func Limiter(conf *ConfigLimiter) func(http.Handler) http.Handler {
	if conf == nil {
		conf = &ConfigLimiter{
			CheckEvery:    defCheckEvery,
			BlockDuration: defBlockDuration,
			RateEvery:     defRateEvery,
			BurstsN:       defBurstsN,
			Message:       defMessage,
			Strategy:      LimitByIP,
		}
	} else {
		if conf.CheckEvery == 0 {
			conf.CheckEvery = defCheckEvery
		}
		if conf.BlockDuration == 0 {
			conf.BlockDuration = defBlockDuration
		}
		if conf.RateEvery == 0 {
			conf.RateEvery = defRateEvery
		}
		if conf.BurstsN == 0 {
			conf.BurstsN = defBurstsN
		}
		if conf.Message == "" {
			conf.Message = defMessage
		}
	}
	if conf.OnLimitReached == nil {
		msg := conf.Message
		conf.OnLimitReached = func(c *Context) {
			c.Status(http.StatusTooManyRequests).Text(msg)
		}
	}

	compiledPaths := compilePathConfigs(conf.PathConfigs)
	ticker := time.NewTicker(conf.CheckEvery)

	limiterQuit = make(chan struct{})
	go func() {
		var expired []string
		for {
			select {
			case <-ticker.C:
				cutoff := time.Now().Add(-conf.BlockDuration).UnixNano()
				expired = expired[:0]
				limited.Range(func(key string, value *limiterClient) bool {
					if value.lastSeen.Load() < cutoff {
						expired = append(expired, key)
					}
					return true
				})
				for _, key := range expired {
					limited.Delete(key)
				}
			case <-limiterQuit:
				ticker.Stop()
				return
			}
		}
	}()

	return func(handler http.Handler) http.Handler {
		return Handler(func(c *Context) {
			key := getLimiterKey(c, conf.Strategy, conf.HeaderName)
			if key == "" {
				c.SetStatus(http.StatusInternalServerError)
				return
			}

			rateEvery := conf.RateEvery
			burstsN := conf.BurstsN

			if len(compiledPaths) > 0 {
				if pathConf := matchPathConfig(c.Request.URL.Path, compiledPaths); pathConf != nil {
					rateEvery = pathConf.rateEvery
					burstsN = pathConf.burstsN
				}
			}

			now := time.Now().UnixNano()
			var lim *limiterClient
			var found bool
			if lim, found = limited.Get(key); !found {
				lim = &limiterClient{
					limiter: rate.NewLimiter(rate.Every(rateEvery), burstsN),
				}
				lim.lastSeen.Store(now)
				limited.Set(key, lim)
			} else {
				lim.lastSeen.Store(now)
			}

			if !lim.limiter.Allow() {
				conf.OnLimitReached(c)
				return
			}

			handler.ServeHTTP(c.ResponseWriter, c.Request)
		})
	}
}

// // Path-based rate limiting example
// router.Use(ksmux.Limiter(&ksmux.ConfigLimiter{
//     Strategy: ksmux.LimitByPath,
//     PathConfigs: []ksmux.PathConfig{
//         {
//             Pattern: "/api/*",    // All API routes
//             RateEvery: time.Second,
//             BurstsN: 10,         // 10 requests per second
//         },
//         {
//             Pattern: "/static/*", // Static files
//             RateEvery: time.Minute,
//             BurstsN: 1000,       // 1000 requests per minute
//         },
//     },
// }))

// // API key based limiting
// router.Use(ksmux.Limiter(&ksmux.ConfigLimiter{
//     Strategy: ksmux.LimitByHeader,
//     HeaderName: "X-API-Key",
//     RateEvery: time.Hour,
//     BurstsN: 1000,  // 1000 requests per hour per API key
// }))
