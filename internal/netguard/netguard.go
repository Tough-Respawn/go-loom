// Package netguard catégorise les adresses IP (SEC-11) et applique les politiques
// réseau des outils : web (SEC-12, épinglage d'adresse), navigateur (SEC-13).
package netguard

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

func prefixes(s ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(s))
	for i, p := range s {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}

// Table explicite de SEC-11 (Python 3.13.13 `ipaddress`), sans bibliothèque d'adresses.
var (
	nat64  = netip.MustParsePrefix("64:ff9b::/96")
	mapped = netip.MustParsePrefix("::ffff:0:0/96")

	loopback  = prefixes("127.0.0.0/8", "::1/128")
	linkLocal = prefixes("169.254.0.0/16", "fe80::/10")
	private   = prefixes(
		"0.0.0.0/8", "10.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.0.170/31", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "255.255.255.255/32",
		"::1/128", "::/128", "::ffff:0.0.0.0/96", "64:ff9b:1::/48", "100::/64", "2001::/23",
		"2001:db8::/32", "2002::/16", "3fff::/20", "fc00::/7", "fe80::/10")
	privateExcept = prefixes(
		"192.0.0.9/32", "192.0.0.10/32",
		"2001:1::1/128", "2001:1::2/128", "2001:3::/32", "2001:4:112::/48", "2001:20::/28", "2001:30::/28")
	reserved = prefixes("240.0.0.0/4",
		"::/8", "100::/8", "200::/7", "400::/6", "800::/5", "1000::/4", "4000::/3", "6000::/3",
		"8000::/3", "a000::/3", "c000::/3", "e000::/4", "f000::/5", "f800::/6", "fe00::/9")
	multicast   = prefixes("224.0.0.0/4", "ff00::/8")
	unspecified = prefixes("0.0.0.0/32", "::/128")
)

func in(ip netip.Addr, set []netip.Prefix) bool {
	for _, p := range set {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// Categorize rend la catégorie d'une adresse (SEC-11) : loopback, link-local, private,
// reserved, multicast, unspecified ou public. La première table qui contient
// l'adresse l'emporte ; NAT64 et IPv4 mappée sont jugées sur leur IPv4 embarquée.
func Categorize(ip netip.Addr) string {
	ip = ip.WithZone("")
	if ip.Is6() && (nat64.Contains(ip) || mapped.Contains(ip)) {
		b := ip.As16()
		return Categorize(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
	}
	switch {
	case in(ip, loopback):
		return "loopback"
	case in(ip, linkLocal):
		return "link-local"
	case in(ip, private) && !in(ip, privateExcept):
		return "private"
	case in(ip, reserved):
		return "reserved"
	case in(ip, multicast):
		return "multicast"
	case in(ip, unspecified):
		return "unspecified"
	}
	return "public"
}

// Guard résout les hôtes et ouvre les connexions des outils réseau. Le zéro utilise
// le DNS et la pile réseau du système ; un test injecte Lookup (faux résolveur) et
// Dial (connexion dirigée vers son serveur local).
type Guard struct {
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	// Dial reçoit l'adresse validée « ip:port » ; nil = net.Dialer.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

func (g *Guard) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip}, nil
	}
	if g != nil && g.Lookup != nil {
		return g.Lookup(ctx, host)
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// DialContext ouvre une connexion TCP vers addr (« ip:port » déjà validé).
func (g *Guard) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if g != nil && g.Dial != nil {
		return g.Dial(ctx, network, addr)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// Web applique la politique web (SEC-12) : résolution unique, une seule adresse non
// publique suffit à refuser. Rend l'adresse à épingler, ou la raison du refus.
func (g *Guard) Web(ctx context.Context, rawURL string) (netip.Addr, string) {
	host := hostOf(rawURL)
	if host == "" {
		return netip.Addr{}, "url sans hôte valide"
	}
	ips, err := g.lookup(ctx, host)
	if err != nil || len(ips) == 0 {
		return netip.Addr{}, "hôte introuvable : " + host
	}
	for _, ip := range ips {
		if Categorize(ip) != "public" {
			return netip.Addr{}, "hôte interdit (adresse interne/privée : " + ip.String() + ")"
		}
	}
	return ips[0], ""
}

// Browser applique la politique des outils navigateur (SEC-13) : loopback et LAN
// autorisés, seules link-local, multicast et unspecified sont refusées. Rend le
// message d'erreur complet, ou "" si l'URL passe. Ni épinglage ni redirections.
func (g *Guard) Browser(ctx context.Context, rawURL string) string {
	host := hostOf(rawURL)
	if host == "" {
		return "url refusee : url sans hote valide"
	}
	ips, err := g.lookup(ctx, host)
	if err != nil || len(ips) == 0 {
		return "url refusee : hote introuvable : " + host
	}
	for _, ip := range ips {
		switch Categorize(ip) {
		case "link-local", "multicast", "unspecified":
			return "url refusee : hote interdit (adresse speciale : " + ip.String() + ")"
		}
	}
	return ""
}
