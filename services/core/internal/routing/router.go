package routing

import (
	"cloudforge/core/internal/cloudflare"
	"cloudforge/core/internal/persistence"
	"cloudforge/core/internal/supervisor"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
)

type Router struct {
	Store       persistence.Repository
	Cloud       *cloudflare.Manager
	Supervisor  *supervisor.Supervisor
	Dashboard   http.Handler
	Development bool
	once        sync.Once
	transport   *http.Transport
	mu          sync.RWMutex
	proxies     map[int]*httputil.ReverseProxy
}

func (r *Router) sharedTransport() *http.Transport {
	r.once.Do(func() {
		r.transport = &http.Transport{
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ResponseHeaderTimeout: 60 * time.Second,
			MaxIdleConns:          256,
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
			WriteBufferSize:       32 * 1024,
			ReadBufferSize:        32 * 1024,
		}
	})
	return r.transport
}

func (r *Router) proxyForPort(port int) *httputil.ReverseProxy {
	r.mu.RLock()
	if proxy, ok := r.proxies[port]; ok {
		r.mu.RUnlock()
		return proxy
	}
	r.mu.RUnlock()

	target, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", port))
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = r.sharedTransport()
	proxy.FlushInterval = -1
	original := proxy.Director
	proxy.Director = func(q *http.Request) {
		original(q)
		q.Header.Del("Forwarded")
		q.Header.Del("X-Forwarded-Host")
		q.Header.Del("X-Forwarded-For")
		q.Header.Set("X-Forwarded-Proto", "https")
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, req *http.Request, _ error) {
		r.showError(w, req, "port")
	}

	r.mu.Lock()
	if r.proxies == nil {
		r.proxies = make(map[int]*httputil.ReverseProxy)
	}
	if existing, ok := r.proxies[port]; ok {
		r.mu.Unlock()
		return existing
	}
	r.proxies[port] = proxy
	r.mu.Unlock()
	return proxy
}

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	host := strings.ToLower(req.Host)
	if h, _, e := net.SplitHostPort(host); e == nil {
		host = h
	}
	cfg := r.Cloud.Config()
	if cfg.PanelDisabled {
		if cfg.RetiredAdminHost != "" && host == cfg.RetiredAdminHost {
			r.showError(w, req, "not-found")
			return
		}
	} else if (cfg.AdminHost != "" && host == cfg.AdminHost) || (r.Development && (host == "127.0.0.1" || host == "localhost")) {
		r.Dashboard.ServeHTTP(w, req)
		return
	}
	routes, e := r.Store.Routes()
	if e != nil {
		r.showError(w, req, "service")
		return
	}
	for _, route := range routes {
		if route.Hostname != host {
			continue
		}
		if !r.Supervisor.Online(route.ProjectID) {
			w.Header().Set("Retry-After", "30")
			r.showError(w, req, "offline")
			return
		}
		r.proxyForPort(route.Port).ServeHTTP(w, req)
		return
	}
	r.showError(w, req, "not-found")
}
