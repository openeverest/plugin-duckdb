package httpfetch

import (
	"context"
	"net/netip"
	"net/url"
	"testing"
)

type resolverFunc func(context.Context, string, string) ([]netip.Addr, error)

func (f resolverFunc) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return f(ctx, network, host)
}

func TestPolicyRejectsPrivateLoopbackLinkLocalAndClusterHosts(t *testing.T) {
	for _, test := range []struct {
		name string
		host string
		ip   string
	}{
		{"metadata", "metadata.example", "169.254.169.254"},
		{"loopback", "localhost.example", "127.0.0.1"},
		{"private", "private.example", "10.0.0.12"},
		{"ipv6 private", "private6.example", "fd00::1"},
		{"link local ipv6", "link6.example", "fe80::1"},
		{"cluster DNS", "kubernetes.default", "8.8.8.8"},
		{"cluster service DNS", "kubernetes.default.svc", "8.8.8.8"},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolver := resolverFunc(func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr(test.ip)}, nil
			})
			parsed, _ := url.Parse("https://" + test.host + "/events.csv")
			policy := Policy{AllowedHosts: []string{test.host}}
			if err := policy.validateRequest(t.Context(), resolver, parsed); err == nil {
				t.Fatalf("blocked host %q/%s was accepted", test.host, test.ip)
			}
		})
	}
}

func TestPolicyRejectsDNSRebindingBetweenValidationAndDial(t *testing.T) {
	calls := 0
	resolver := resolverFunc(func(context.Context, string, string) ([]netip.Addr, error) {
		calls++
		if calls == 1 {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
	})
	parsed, _ := url.Parse("https://data.example/events.csv")
	policy := Policy{AllowedHosts: []string{"data.example"}, Resolver: resolver}
	if err := policy.validateRequest(t.Context(), resolver, parsed); err != nil {
		t.Fatal(err)
	}
	if _, err := resolvePublic(t.Context(), resolver, "data.example"); err == nil {
		t.Fatal("rebinding to metadata address was accepted")
	}
}

func TestPolicyRejectsRedirectToUnapprovedOrPrivateHost(t *testing.T) {
	public := resolverFunc(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	})
	private := resolverFunc(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
	})
	policy := Policy{AllowedHosts: []string{"data.example"}}
	unapproved, _ := url.Parse("https://other.example/redirect.csv")
	metadata, _ := url.Parse("http://169.254.169.254/latest/meta-data")
	if err := policy.validateRequest(t.Context(), public, unapproved); err == nil {
		t.Fatal("redirect host outside allowlist was accepted")
	}
	policy.AllowedHosts = []string{"169.254.169.254"}
	if err := policy.validateRequest(t.Context(), private, metadata); err == nil {
		t.Fatal("private redirect target was accepted")
	}
}

func TestPolicyAllowsExactAndWildcardPublicHosts(t *testing.T) {
	resolver := resolverFunc(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	})
	for _, test := range []struct {
		host  string
		rules []string
	}{
		{"data.example", []string{"data.example"}},
		{"files.data.example", []string{"*.data.example"}},
	} {
		parsed, _ := url.Parse("https://" + test.host + "/events.csv")
		if err := (Policy{AllowedHosts: test.rules}).validateRequest(t.Context(), resolver, parsed); err != nil {
			t.Fatal(err)
		}
	}
}
