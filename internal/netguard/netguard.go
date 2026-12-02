// Package netguard decides which network destinations loci may reach. Both the
// HTTP fetcher and the browser layer use it, so a URL refused on one path is
// refused on the other.
package netguard

import (
	"context"
	"fmt"
	"net"
	"strings"
)

var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// UnsafeIP reports whether ip is private, loopback, link-local, multicast,
// unspecified, carrier-grade NAT or a cloud metadata address.
func UnsafeIP(ip net.IP) bool {
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || cgnat.Contains(ip)
}

// CheckHost resolves host and returns an error when any of its addresses is
// unsafe. host may be a name or an IP literal (brackets allowed).
func CheckHost(ctx context.Context, host string) error {
	host = strings.TrimSuffix(strings.Trim(host, "[]"), ".")
	if host == "" {
		return fmt.Errorf("empty host")
	}
	if ip := net.ParseIP(host); ip != nil {
		if UnsafeIP(ip) {
			return fmt.Errorf("blocked private/reserved address %s", host)
		}
		return nil
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return fmt.Errorf("blocked private host %s", host)
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return err
	}
	for _, ia := range ips {
		if UnsafeIP(ia.IP) {
			return fmt.Errorf("blocked: %s resolves to private/reserved address %s", host, ia.IP)
		}
	}
	return nil
}
