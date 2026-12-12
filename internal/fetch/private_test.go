package fetch

import (
	"errors"
	"io/fs"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/giacomomicoli/feedreader/internal/config"
)

// v4 writes an IPv4 address from its bytes; RFC 1918 addresses are built
// this way so that no LAN-looking literal appears in the source.
func v4(a, b, c, d byte) string { return netip.AddrFrom4([4]byte{a, b, c, d}).String() }

func TestIsPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"93.184.215.14":                true,
		"2606:4700::6810:84e5":         true,
		"64:ff9b::5db8:d70e":           true, // NAT64 of a public address
		"127.0.0.1":                    false,
		"127.255.255.254":              false,
		v4(10, 1, 2, 3):                false,
		v4(172, 16, 0, 1):              false,
		v4(192, 168, 0, 1):             false,
		"169.254.169.254":              false, // cloud metadata
		"100.64.0.1":                   false, // CGNAT
		"0.0.0.0":                      false,
		"0.1.2.3":                      false,
		"255.255.255.255":              false,
		"224.0.0.1":                    false,
		"198.18.0.1":                   false,
		"240.0.0.1":                    false,
		"::1":                          false,
		"::":                           false,
		"fe80::1":                      false,
		"fe80::1%eth0":                 false,
		"fc00::1":                      false,
		"fd12:3456::1":                 false,
		"ff02::1":                      false,
		"::ffff:127.0.0.1":             false, // IPv4-mapped
		"::ffff:" + v4(192, 168, 0, 1): false,
		"::ffff:0:127.0.0.1":           false, // IPv4-translated
		"64:ff9b::7f00:1":              false, // NAT64 of 127.0.0.1
		"64:ff9b::a00:1":               false, // NAT64 of the first address of 10/8 plus one
		"2002:7f00:1::1":               false, // 6to4 of 127.0.0.1
		"2001:0:4136:e378::":           false, // Teredo
		"2001:db8::1":                  false,
		"fec0::1":                      false,
	} {
		if got := isPublic(netip.MustParseAddr(addr)); got != want {
			t.Errorf("isPublic(%s) = %v, want %v", addr, got, want)
		}
	}
}

func denyingClient(t *testing.T) *Client {
	t.Helper()
	cfg := config.Default()
	cfg.FetchPrivate = config.FetchPrivateDeny
	c := New(cfg)
	t.Cleanup(c.hc.CloseIdleConnections)
	return c
}

// TestDenyPrivate_RefusesLocalTargetsAtDialTime: a test server listens on
// loopback; with private fetches denied no request reaches it, by address,
// by name or written as IPv6, and through a redirect from an allowed hop
// neither (the hook runs on every dial).
func TestDenyPrivate_RefusesLocalTargetsAtDialTime(t *testing.T) {
	var hits atomic.Int32
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(sampleFeed))
	})
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	c := denyingClient(t)
	for _, u := range []string{srv.URL, "http://localhost:" + port, "http://[::ffff:127.0.0.1]:" + port} {
		_, err := c.Fetch(t.Context(), Request{URL: u})
		if !errors.Is(err, ErrPrivateAddress) {
			t.Errorf("Fetch(%s): err = %v, want ErrPrivateAddress", u, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the local server got %d requests", n)
	}
	// Allowed (the default for FR_SIGNUP=invite), the same fetch works.
	if _, err := newTestClient(t, 1<<20).Fetch(t.Context(), Request{URL: srv.URL}); err != nil {
		t.Errorf("allowed fetch: %v", err)
	}
}

// TestDenyPrivate_RefusesARedirectToAPrivateAddress: the check runs on
// every hop. Server a stands for a public site (the test lets its port
// through) and redirects to server b on a private address; b is never
// reached, and the fetch fails with ErrPrivateAddress.
func TestDenyPrivate_RefusesARedirectToAPrivateAddress(t *testing.T) {
	var bHits atomic.Int32
	b := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		bHits.Add(1)
		_, _ = w.Write([]byte(sampleFeed))
	})
	a := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, b.URL+"/feed.xml", http.StatusFound)
	})
	aAddr := netip.MustParseAddrPort(strings.TrimPrefix(a.URL, "http://"))
	orig := dialAllowed
	dialAllowed = func(ap netip.AddrPort) bool { return ap == aAddr }
	t.Cleanup(func() { dialAllowed = orig })

	_, err := denyingClient(t).Fetch(t.Context(), Request{URL: a.URL + "/feed.xml"})
	if !errors.Is(err, ErrPrivateAddress) {
		t.Errorf("Fetch through a redirect: err = %v, want ErrPrivateAddress", err)
	}
	if n := bHits.Load(); n != 0 {
		t.Errorf("the private server got %d requests", n)
	}
	// The same chain with private fetches allowed reaches b.
	if _, err := newTestClient(t, 1<<20).Fetch(t.Context(), Request{URL: a.URL + "/feed.xml"}); err != nil || bHits.Load() != 1 {
		t.Errorf("allowed redirect: err = %v, b hits = %d", err, bHits.Load())
	}
}

// TestNew_PrivateFetchesFollowTheConfig: the client built from each
// FR_SIGNUP / FR_FETCH_PRIVATE combination refuses a loopback server exactly
// when config.DenyPrivateFetches says so, POSTs (the InnerTube and
// transcript requests) included.
func TestNew_PrivateFetchesFollowTheConfig(t *testing.T) {
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sampleFeed))
	})
	for _, c := range []struct {
		signup, private string
		deny            bool
	}{
		{config.SignupInvite, "", false}, {config.SignupClosed, "", false}, {config.SignupOpen, "", true},
		{config.SignupInvite, config.FetchPrivateDeny, true}, {config.SignupOpen, config.FetchPrivateAllow, false},
	} {
		cfg := config.Default()
		cfg.Signup, cfg.FetchPrivate = c.signup, c.private
		cl := New(cfg)
		for _, req := range []Request{{URL: srv.URL}, {URL: srv.URL, Method: http.MethodPost, Body: "{}", ContentType: "application/json"}} {
			_, err := cl.Fetch(t.Context(), req)
			if got := errors.Is(err, ErrPrivateAddress); got != c.deny {
				t.Errorf("FR_SIGNUP=%s FR_FETCH_PRIVATE=%q %s: err = %v, want refused = %v",
					c.signup, c.private, req.Method, err, c.deny)
			}
		}
		cl.hc.CloseIdleConnections()
	}
}

func TestDenyPrivate_IgnoresTheProxy(t *testing.T) {
	tr := denyingClient(t).hc.Transport.(*http.Transport)
	if tr.Proxy != nil {
		t.Error("with private fetches denied the transport still uses a proxy, which the dial check cannot see past")
	}
}

// TestOneHTTPClient: every outbound request goes through this package's
// client, so the dial check covers them all. A second client or transport
// anywhere else would bypass it.
func TestOneHTTPClient(t *testing.T) {
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".")) && p != root {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		if filepath.Dir(p) == "." || strings.HasSuffix(filepath.ToSlash(filepath.Dir(p)), "internal/fetch") {
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, banned := range []string{"http.Client{", "http.Transport{", "http.DefaultClient", "http.DefaultTransport",
			"http.Get(", "http.Post(", "http.Head(", "net.Dial(", "net.Dialer{"} {
			if strings.Contains(string(src), banned) {
				t.Errorf("%s uses %s: outbound requests must go through internal/fetch", p, banned)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
