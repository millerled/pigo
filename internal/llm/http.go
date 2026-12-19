package llm

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// NewHTTPClient creates an *http.Client honoring proxy mode:
// "direct" (default) bypasses system/env proxies (immune to 127.0.0.1:7897);
// "env" uses http.ProxyFromEnvironment;
// any other non-empty value is parsed as an explicit proxy URL.
func NewHTTPClient(proxyMode string, timeout time.Duration) *http.Client {
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        64,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 15 * time.Second,
	}

	mode := strings.TrimSpace(proxyMode)
	switch strings.ToLower(mode) {
	case "", "direct", "none":
		tr.Proxy = nil
	case "env":
		tr.Proxy = http.ProxyFromEnvironment
	default:
		if u, err := url.Parse(mode); err == nil && u.Scheme != "" {
			tr.Proxy = http.ProxyURL(u)
		} else {
			tr.Proxy = nil
		}
	}

	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
}
