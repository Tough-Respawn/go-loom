package netguard

import (
	"context"
	"errors"
	"net/netip"
	"testing"
)

func TestCategorizeTable(t *testing.T) {
	cases := map[string]string{
		// SEC-11 : conséquences de l'ordre, portées telles quelles
		"0.0.0.0":            "private",
		"::":                 "private",
		"240.0.0.1":          "private",
		"255.255.255.255":    "private",
		"100::1":             "private",
		"100:0:0:1::1":       "reserved",
		"::ffff:169.254.1.1": "link-local",
		"::ffff:0.0.0.0":     "private",
		"::ffff:127.0.0.1":   "loopback",
		"::ffff:8.8.8.8":     "public",
		"100.64.0.1":         "public",
		"192.0.0.9":          "public",
		"192.0.0.10":         "public",
		"192.0.0.8":          "private",
		"2001:20::1":         "public",
		"2001:1::1":          "public",
		"2001:1::3":          "private",
		"64:ff9b::7f00:1":    "loopback",
		"64:ff9b::8c52:7904": "public",
		"64:ff9b:1::1":       "private",
		"127.0.0.1":          "loopback",
		"::1":                "loopback",
		"169.254.169.254":    "link-local",
		"fe80::1":            "link-local",
		"10.1.2.3":           "private",
		"172.31.0.1":         "private",
		"192.168.1.10":       "private",
		"fc00::1":            "private",
		"224.0.0.1":          "multicast",
		"ff02::1":            "multicast",
		"fe00::1":            "reserved",
		"fec0::1":            "public",
		"8.8.8.8":            "public",
		"2a00:1450::1":       "public",
		"93.184.216.34":      "public",
	}
	for ip, want := range cases {
		if got := Categorize(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: got %s want %s", ip, got, want)
		}
	}
}

func fakeLookup(m map[string]string) func(context.Context, string) ([]netip.Addr, error) {
	return func(_ context.Context, host string) ([]netip.Addr, error) {
		ip, ok := m[host]
		if !ok {
			return nil, errors.New("no such host")
		}
		return []netip.Addr{netip.MustParseAddr(ip)}, nil
	}
}

func TestWebPolicy(t *testing.T) {
	g := &Guard{Lookup: fakeLookup(map[string]string{"nat.test": "64:ff9b::8c52:7904", "nat-lo.test": "64:ff9b::7f00:1"})}
	ctx := context.Background()
	if ip, reason := g.Web(ctx, "http://nat.test/"); reason != "" || ip.String() != "64:ff9b::8c52:7904" {
		t.Fatalf("nat.test: %v %q", ip, reason)
	}
	cases := map[string]string{
		"http://nat-lo.test/":        "hôte interdit (adresse interne/privée : 64:ff9b::7f00:1)",
		"http://127.0.0.1:8000/":     "hôte interdit (adresse interne/privée : 127.0.0.1)",
		"http://[::ffff:127.0.0.1]/": "hôte interdit (adresse interne/privée : ::ffff:127.0.0.1)",
		"http://absent.test/":        "hôte introuvable : absent.test",
		"http:///x":                  "url sans hôte valide",
	}
	for u, want := range cases {
		if _, got := g.Web(ctx, u); got != want {
			t.Errorf("%s: got %q want %q", u, got, want)
		}
	}
}

func TestBrowserPolicy(t *testing.T) {
	g := &Guard{Lookup: fakeLookup(map[string]string{"dev.test": "192.168.1.10"})}
	ctx := context.Background()
	cases := map[string]string{
		"http://169.254.169.254/latest/meta-data": "url refusee : hote interdit (adresse speciale : 169.254.169.254)",
		"http://192.168.1.10/":                    "",
		"http://127.0.0.1:8765":                   "",
		"http://dev.test/":                        "",
		"http://0.0.0.0/":                         "",
		"http://[ff02::1]/":                       "url refusee : hote interdit (adresse speciale : ff02::1)",
		"http://absent.test/":                     "url refusee : hote introuvable : absent.test",
	}
	for u, want := range cases {
		if got := g.Browser(ctx, u); got != want {
			t.Errorf("%s: got %q want %q", u, got, want)
		}
	}
}
