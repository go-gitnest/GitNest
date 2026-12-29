package webhooks

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"time"
)

var errTargetBlocked = errors.New("webhook target is blocked")

// NewHTTPClient resolves and validates the actual dial addresses. It does not
// use environment proxies or follow redirects, so a receiver cannot redirect
// this authenticated POST to another service.
func NewHTTPClient(allow []netip.Prefix) *http.Client {
	dialer := &net.Dialer{Timeout: 4 * time.Second}
	transport := &http.Transport{
		TLSHandshakeTimeout:    4 * time.Second,
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 16 << 10,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, errTargetBlocked
			}
			addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			result := errTargetBlocked
			for _, ip := range addresses {
				if !allowedAddress(ip, allow) {
					continue
				}
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				result = err
			}
			return nil, result
		},
	}
	return &http.Client{Transport: transport, Timeout: requestTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
}

var carrierNAT = netip.MustParsePrefix("100.64.0.0/10")
var metadataService = netip.MustParseAddr("168.63.129.16")

func allowedAddress(ip netip.Addr, allow []netip.Prefix) bool {
	ip = ip.Unmap()
	for _, range_ := range allow {
		if range_.Contains(ip) {
			return true
		}
	}
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !carrierNAT.Contains(ip) && ip != metadataService
}
