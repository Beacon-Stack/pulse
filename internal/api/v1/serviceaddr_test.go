package v1

import (
	"context"
	"errors"
	"testing"
	"time"
)

func testResolver(hosts map[string][]string, calls *int) *addrResolver {
	r := newAddrResolver()
	r.lookup = func(_ context.Context, host string) ([]string, error) {
		if calls != nil {
			*calls++
		}
		if addrs, ok := hosts[host]; ok {
			return addrs, nil
		}
		return nil, errors.New("no such host")
	}
	return r
}

func TestAddrURL(t *testing.T) {
	r := testResolver(map[string][]string{
		"prism": {"172.29.0.7"},
		"dual":  {"fd00::7", "10.0.0.7"},
		"six":   {"fd00::7"},
	}, nil)
	cases := []struct{ in, want string }{
		{"http://prism:8282", "http://172.29.0.7:8282"},
		{"http://prism:8282/base", "http://172.29.0.7:8282/base"},
		{"https://prism", "https://172.29.0.7"},
		{"http://dual:1", "http://10.0.0.7:1"},
		{"http://six:1", "http://[fd00::7]:1"},
		{"http://six", "http://[fd00::7]"},
		// Nothing to add.
		{"http://172.29.0.7:8282", ""},
		{"http://[fd00::7]:8282", ""},
		{"http://unknown:8282", ""},
		{"", ""},
		{"::not a url", ""},
	}
	for _, c := range cases {
		if got := r.addrURL(context.Background(), c.in); got != c.want {
			t.Errorf("addrURL(%q) = %q; want %q", c.in, got, c.want)
		}
	}
}

// The service list is read every few seconds; a name is looked up once
// per ttl, and again after it, because a recreated container gets a new
// address.
func TestAddrURL_LooksUpAgainAfterTTL(t *testing.T) {
	calls := 0
	hosts := map[string][]string{"prism": {"172.29.0.7"}}
	r := testResolver(hosts, &calls)
	now := time.Unix(1000, 0)
	r.now = func() time.Time { return now }

	for range 3 {
		r.addrURL(context.Background(), "http://prism:8282")
	}
	if calls != 1 {
		t.Fatalf("looked up %d times within the ttl; want 1", calls)
	}
	hosts["prism"] = []string{"172.29.0.9"}
	now = now.Add(31 * time.Second)
	if got := r.addrURL(context.Background(), "http://prism:8282"); got != "http://172.29.0.9:8282" {
		t.Errorf("after the ttl got %q; want the new address", got)
	}
}
