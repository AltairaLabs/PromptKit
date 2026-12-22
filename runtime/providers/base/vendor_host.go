package base

import (
	"net/url"
	"strings"
)

// IsVendorHost reports whether baseURL's host is one of domains or a
// subdomain of one: the vendor's own API, which always needs a key. A provider
// refuses to start without a key only there. Any other host may be a server
// that needs none, so it is called with no credential header, and one that
// does need a key says so itself.
func IsVendorHost(baseURL string, domains ...string) bool {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	for _, d := range domains {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}
