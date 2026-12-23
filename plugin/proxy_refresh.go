package main

import (
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"
	_ "unsafe"

	"github.com/syncthing/syncthing/lib/dialer"
	"golang.org/x/net/proxy"
)

// 与 golang.org/x/net/proxy/proxy.go 中 envOnce 字段布局保持一致，
// 用于在 GOOS=android c-shared 运行时通过 applyEnv() 注入代理变量后重置 init() 阶段缓存的空值。
type xnetProxyEnvOnce struct {
	names []string
	once  sync.Once
	val   string
}

//go:linkname xnetAllProxyEnv golang.org/x/net/proxy.allProxyEnv
var xnetAllProxyEnv *xnetProxyEnvOnce

//go:linkname xnetNoProxyEnv golang.org/x/net/proxy.noProxyEnv
var xnetNoProxyEnv *xnetProxyEnvOnce

//go:linkname syncthingDialerNoFallback github.com/syncthing/syncthing/lib/dialer.noFallback
var syncthingDialerNoFallback bool

//go:linkname stdHTTPEnvProxyOnce net/http.envProxyOnce
var stdHTTPEnvProxyOnce sync.Once

//go:linkname stdHTTPEnvProxyFuncValue net/http.envProxyFuncValue
var stdHTTPEnvProxyFuncValue func(*url.URL) (*url.URL, error)

var origDefaultHTTPTransport = http.DefaultTransport

// refreshProxyFromEnv 在 applyEnv() 更新进程环境变量后刷新代理相关包级缓存：
//   - GOOS=android c-shared 入口固定传入空 envv，dlopen 触发 dialer.init() 时
//     golang.org/x/net/proxy.allProxyEnv 已通过 sync.Once 永久缓存为空字符串，
//     dialer.noFallback 也已固定为 false，导致后续 os.Setenv("all_proxy", ...) 完全失效。
//   - 重置缓存后同步更新 dialer.noFallback 与 http.DefaultTransport，确保 TCP/Relay/Discovery 均生效。
func refreshProxyFromEnv() (usingProxy bool, noFallback bool) {
	if xnetAllProxyEnv != nil {
		xnetAllProxyEnv.once = sync.Once{}
		xnetAllProxyEnv.val = ""
	}
	if xnetNoProxyEnv != nil {
		xnetNoProxyEnv.once = sync.Once{}
		xnetNoProxyEnv.val = ""
	}
	stdHTTPEnvProxyOnce = sync.Once{}
	stdHTTPEnvProxyFuncValue = nil

	noFallback = os.Getenv("ALL_PROXY_NO_FALLBACK") != ""
	syncthingDialerNoFallback = noFallback

	if proxy.FromEnvironment() != proxy.Direct {
		usingProxy = true
		http.DefaultTransport = &http.Transport{
			DialContext:         dialer.DialContext,
			Proxy:               http.ProxyFromEnvironment,
			TLSHandshakeTimeout: 10 * time.Second,
		}
		slog.Info("Proxy settings detected")
		if noFallback {
			slog.Info("Proxy fallback disabled")
		}
	} else {
		http.DefaultTransport = origDefaultHTTPTransport
	}
	return usingProxy, noFallback
}
