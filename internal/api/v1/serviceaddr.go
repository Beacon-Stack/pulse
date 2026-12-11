package v1

import (
	"context"
	"net"
	"net/url"
	"sync"
	"time"
)

// addrResolver turns a service's URL into the same URL with the host
// replaced by its IP address, as Pulse resolves it.
//
// An app that shares a VPN container's network (Haul, by default) uses
// the VPN's name server, which does not know the names of the other
// containers: from there "http://prism:8282" cannot be looked up. Pulse
// sits on the ordinary network and can, so it hands out the address
// beside the name. Addresses change when a container is recreated, so
// they are looked up again after ttl and never stored.
type addrResolver struct {
	lookup func(ctx context.Context, host string) ([]string, error)
	ttl    time.Duration
	now    func() time.Time

	mu    sync.Mutex
	cache map[string]cachedAddr
}

type cachedAddr struct {
	ip string // empty when the host did not resolve
	at time.Time
}

func newAddrResolver() *addrResolver {
	return &addrResolver{
		lookup: net.DefaultResolver.LookupHost,
		ttl:    30 * time.Second,
		now:    time.Now,
		cache:  map[string]cachedAddr{},
	}
}

// addrURL returns rawURL with its host name replaced by an IP address.
// It returns "" when there is nothing to add: the URL does not parse,
// its host is already an address, or the name does not resolve.
func (r *addrResolver) addrURL(ctx context.Context, rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil {
		return ""
	}
	ip := r.resolve(ctx, u.Hostname())
	if ip == "" {
		return ""
	}
	if port := u.Port(); port != "" {
		u.Host = net.JoinHostPort(ip, port)
	} else if net.ParseIP(ip).To4() == nil {
		u.Host = "[" + ip + "]"
	} else {
		u.Host = ip
	}
	return u.String()
}

func (r *addrResolver) resolve(ctx context.Context, host string) string {
	r.mu.Lock()
	c, ok := r.cache[host]
	r.mu.Unlock()
	if ok && r.now().Sub(c.at) < r.ttl {
		return c.ip
	}
	// A name that does not answer must not hold up the service list.
	lctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	ip := ""
	if addrs, err := r.lookup(lctx, host); err == nil {
		ip = preferIPv4(addrs)
	}
	r.mu.Lock()
	r.cache[host] = cachedAddr{ip: ip, at: r.now()}
	r.mu.Unlock()
	return ip
}

// preferIPv4 picks the first IPv4 address, or the first address of any
// kind: container networks are IPv4 unless set up otherwise.
func preferIPv4(addrs []string) string {
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			return a
		}
	}
	if len(addrs) > 0 {
		return addrs[0]
	}
	return ""
}
