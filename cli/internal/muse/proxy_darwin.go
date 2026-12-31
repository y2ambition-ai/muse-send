package muse

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// For GUI launches without shell proxy variables, ask CFNetwork how it
// would route this origin (including system bypass rules). Never log the route.
func init() {
	if os.Getenv("HTTPS_PROXY") == "" && os.Getenv("https_proxy") == "" {
		proxy = macProxy
	}
}
func macProxy(req *http.Request) (*url.URL, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	lib, err := purego.Dlopen("/System/Library/Frameworks/CFNetwork.framework/CFNetwork", purego.RTLD_NOW)
	if err != nil {
		return nil, err
	}
	defer purego.Dlclose(lib)
	type id = objc.ID
	sel := objc.RegisterName
	pool := id(objc.GetClass("NSAutoreleasePool")).Send(sel("new"))
	defer pool.Send(sel("drain"))
	str := func(s string) id { return id(objc.GetClass("NSString")).Send(sel("stringWithUTF8String:"), s) }
	var settings func() id
	var routes func(id, id) id
	purego.RegisterLibFunc(&settings, lib, "CFNetworkCopySystemProxySettings")
	purego.RegisterLibFunc(&routes, lib, "CFNetworkCopyProxiesForURL")
	cfg := settings()
	defer cfg.Send(sel("release"))
	origin := id(objc.GetClass("NSURL")).Send(sel("URLWithString:"), str("https://"+req.URL.Host))
	list := routes(origin, cfg)
	defer list.Send(sel("release"))
	entry := list.Send(sel("firstObject"))
	get := func(key string) id { return entry.Send(sel("objectForKey:"), str(key)) }
	value := func(key string) string {
		v := get(key)
		if v == 0 {
			return ""
		}
		return objc.Send[string](v, sel("UTF8String"))
	}
	var scheme string
	switch value("kCFProxyTypeKey") {
	case "kCFProxyTypeNone":
		return nil, nil
	case "kCFProxyTypeHTTP", "kCFProxyTypeHTTPS":
		scheme = "http"
	case "kCFProxyTypeSOCKS":
		scheme = "socks5"
	default:
		return nil, errors.New("unsupported system proxy; specify HTTPS_PROXY")
	}
	host := value("kCFProxyHostNameKey")
	port := int(get("kCFProxyPortNumberKey").Send(sel("integerValue")))
	if host == "" || port <= 0 || port > 65535 {
		return nil, errors.New("invalid system proxy")
	}
	return &url.URL{Scheme: scheme, Host: net.JoinHostPort(host, strconv.Itoa(port))}, nil
}
