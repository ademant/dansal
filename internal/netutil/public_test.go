package netutil

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestIsPublicAddr(t *testing.T) {
	for s, want := range map[string]bool{
		"8.8.8.8":              true,
		"100.63.255.255":       true,
		"172.32.0.1":           true,
		"2606:4700:4700::1111": true,
		"2a01:4f8::1":          true,
		"::ffff:8.8.8.8":       true,
		"64:ff9b::808:808":     true, // NAT64 of 8.8.8.8
		"2002:808:808::1":      true, // 6to4 of 8.8.8.8

		"0.0.0.0":            false,
		"0.1.2.3":            false,
		"10.1.2.3":           false,
		"100.64.0.1":         false,
		"127.0.0.1":          false,
		"127.9.9.9":          false,
		"169.254.169.254":    false,
		"172.16.0.1":         false,
		"192.0.0.8":          false,
		"192.0.2.1":          false,
		"192.168.1.1":        false,
		"198.18.0.1":         false,
		"198.51.100.1":       false,
		"203.0.113.1":        false,
		"224.0.0.1":          false,
		"240.0.0.1":          false,
		"255.255.255.255":    false,
		"::":                 false,
		"::1":                false,
		"::1%lo":             false,
		"::127.0.0.1":        false, // IPv4-compatible
		"::8.8.8.8":          false,
		"::ffff:0:127.0.0.1": false, // IPv4-translated
		"::ffff:127.0.0.1":   false,
		"::ffff:10.0.0.1":    false,
		"64:ff9b::7f00:1":    false,
		"64:ff9b::a9fe:a9fe": false,
		"64:ff9b:1::808:808": false, // local-use NAT64
		"2002:7f00:1::":      false,
		"2002:a00:1::1":      false,
		"2001::1":            false, // Teredo
		"2001:db8::1":        false,
		"3fff::1":            false,
		"fc00::1":            false,
		"fd12::1":            false,
		"fe80::1":            false,
		"fe80::1%eth0":       false,
		"fec0::1":            false,
		"ff02::1":            false,
		"100::1":             false, // discard-only
		"4000::1":            false, // unallocated
	} {
		if got := IsPublicAddr(netip.MustParseAddr(s)); got != want {
			t.Errorf("IsPublicAddr(%s) = %v, want %v", s, got, want)
		}
	}
	if IsPublicAddr(netip.Addr{}) || IsPublicIP(nil) {
		t.Error("an invalid address must not count as public")
	}
}

// No spelling of a local address may reach a listener on this host, directly
// or through a redirect.
func TestSafeDialContextRefusesLocalListener(t *testing.T) {
	ln, err := net.Listen("tcp", ":0") // all addresses, both families
	if err != nil {
		t.Fatal(err)
	}
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(
		func(http.ResponseWriter, *http.Request) { t.Error("request reached the local listener") })}}
	srv.Start()
	defer srv.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	client := &http.Client{Transport: &http.Transport{DialContext: SafeDialContext}}
	for _, h := range []string{
		"localhost", "127.0.0.1", "127.1.2.3", "0.0.0.0", "[::]", "[::1]",
		"[::ffff:127.0.0.1]", "[::ffff:7f00:1]", "[0:0:0:0:0:0:0:0]", "[::127.0.0.1]",
	} {
		resp, err := client.Get("http://" + h + ":" + port + "/")
		if err == nil {
			resp.Body.Close()
			t.Errorf("%s: request went through", h)
		} else if !errors.Is(err, ErrNotPublic) {
			t.Errorf("%s: err = %v, want ErrNotPublic", h, err)
		}
	}
	if _, err := SafeDialContext(context.Background(), "tcp", "no-port"); err == nil {
		t.Error("an address without a port must fail")
	}
}
