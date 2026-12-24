package security

import (
	"context"
	"errors"
	"net"
	"net/url"
	"path/filepath"
	"testing"
)

func TestValidateRedirectTargetAllowsRelativeAndExactHosts(t *testing.T) {
	relative, err := ValidateRedirectTarget("/workspace?tab=home", []string{"app.example.com"})
	if err != nil {
		t.Fatalf("relative redirect rejected: %v", err)
	}
	if relative.String() != "/workspace?tab=home" {
		t.Fatalf("relative redirect = %q", relative.String())
	}

	absolute, err := ValidateRedirectTarget("https://app.example.com/callback", []string{"app.example.com"})
	if err != nil {
		t.Fatalf("absolute redirect rejected: %v", err)
	}
	if absolute.Hostname() != "app.example.com" {
		t.Fatalf("absolute hostname = %q", absolute.Hostname())
	}
}

func TestValidateRedirectTargetRejectsOpenRedirectTricks(t *testing.T) {
	cases := []string{
		"//evil.example.com/path",
		"https://app.example.com.evil.test/callback",
		"https://app.example.com@evil.test/callback",
		"https://app.example.com/%0d%0aSet-Cookie:x=y\r\n",
		`/safe\evil`,
		"javascript:alert(1)",
	}
	for _, tc := range cases {
		if _, err := ValidateRedirectTarget(tc, []string{"app.example.com"}); !errors.Is(err, ErrUnsafeURL) {
			t.Fatalf("ValidateRedirectTarget(%q) error = %v, want ErrUnsafeURL", tc, err)
		}
	}
}

func TestValidateOutboundURLRejectsSSRFNetworkTargets(t *testing.T) {
	policy := OutboundURLPolicy{
		AllowedSchemes: []string{"https"},
		Resolver: func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("10.0.0.12")}, nil
		},
	}
	if _, err := ValidateOutboundURL(context.Background(), "https://webhook.example.com/push", policy); !errors.Is(err, ErrUnsafeURL) {
		t.Fatalf("private resolved IP error = %v, want ErrUnsafeURL", err)
	}
	if _, err := ValidateOutboundURL(context.Background(), "https://127.0.0.1/admin", OutboundURLPolicy{}); !errors.Is(err, ErrUnsafeURL) {
		t.Fatalf("loopback literal error = %v, want ErrUnsafeURL", err)
	}
}

func TestValidateOutboundURLEdgeCases(t *testing.T) {
	if _, err := ValidateOutboundURL(context.Background(), "ftp://api.partner.example/events", OutboundURLPolicy{}); !errors.Is(err, ErrUnsafeURL) {
		t.Fatalf("unexpected scheme error = %v", err)
	}
	if _, err := ValidateOutboundURL(context.Background(), "https://user:pass@api.partner.example/events", OutboundURLPolicy{}); !errors.Is(err, ErrUnsafeURL) {
		t.Fatalf("userinfo error = %v", err)
	}
	if _, err := ValidateOutboundURL(context.Background(), "https://api.partner.example/%zz", OutboundURLPolicy{}); !errors.Is(err, ErrUnsafeURL) {
		t.Fatalf("escaped control parse error = %v", err)
	}
	if _, err := ValidateOutboundURL(context.Background(), "https://evil.example/events", OutboundURLPolicy{
		AllowedHosts: []string{"api.partner.example"},
	}); !errors.Is(err, ErrUnsafeURL) {
		t.Fatalf("allowlist error = %v", err)
	}
	if _, err := ValidateOutboundURL(context.Background(), "https://api.partner.example/events", OutboundURLPolicy{
		Resolver: func(context.Context, string) ([]net.IP, error) { return nil, errors.New("dns down") },
	}); !errors.Is(err, ErrUnsafeURL) {
		t.Fatalf("resolver error = %v", err)
	}
	if _, err := ValidateOutboundURL(context.Background(), "https://api.partner.example/events", OutboundURLPolicy{
		Resolver: func(context.Context, string) ([]net.IP, error) { return nil, nil },
	}); !errors.Is(err, ErrUnsafeURL) {
		t.Fatalf("empty resolver result error = %v", err)
	}
	if _, err := ValidateOutboundURL(context.Background(), "https://10.0.0.1/events", OutboundURLPolicy{
		AllowPrivateNetworks: true,
	}); err != nil {
		t.Fatalf("private network override rejected: %v", err)
	}
}

func TestValidateOutboundURLAllowsPublicResolvedHost(t *testing.T) {
	policy := OutboundURLPolicy{
		AllowedHosts: []string{"api.partner.example"},
		Resolver: func(context.Context, string) ([]net.IP, error) {
			// 93.184.216.34 is globally routable. Documentation ranges such as
			// 203.0.113.0/24 are rejected by isPrivateOrLocalIP.
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		},
	}
	parsed, err := ValidateOutboundURL(context.Background(), "https://api.partner.example/events", policy)
	if err != nil {
		t.Fatalf("public URL rejected: %v", err)
	}
	if parsed.Hostname() != "api.partner.example" {
		t.Fatalf("hostname = %q", parsed.Hostname())
	}
}

func TestRejectDuplicateQueryParams(t *testing.T) {
	values := url.Values{
		"role":  []string{"user", "admin"},
		"scope": []string{"read"},
	}
	if err := RejectDuplicateQueryParams(values); !errors.Is(err, ErrDuplicateParameter) {
		t.Fatalf("duplicate query error = %v, want ErrDuplicateParameter", err)
	}
	if err := RejectDuplicateQueryParams(values, "state"); err != nil {
		t.Fatalf("unprotected duplicate rejected: %v", err)
	}
	if err := RejectDuplicateQueryParams(values, "role"); !errors.Is(err, ErrDuplicateParameter) {
		t.Fatalf("protected duplicate error = %v, want ErrDuplicateParameter", err)
	}
}

func TestSafePathJoinRejectsTraversal(t *testing.T) {
	root := t.TempDir()
	if _, err := SafePathJoin(root, "../secret.txt"); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("traversal error = %v, want ErrUnsafePath", err)
	}
	path, err := SafePathJoin(root, "uploads/report.json")
	if err != nil {
		t.Fatalf("safe path rejected: %v", err)
	}
	want := filepath.Join(root, "uploads", "report.json")
	if path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}
}

func TestSafePathJoinRejectsAbsoluteAndControlPaths(t *testing.T) {
	root := t.TempDir()
	for _, unsafe := range []string{"", "/etc/passwd", "uploads/\x00secret"} {
		if _, err := SafePathJoin(root, unsafe); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("SafePathJoin(%q) error = %v, want ErrUnsafePath", unsafe, err)
		}
	}
}

func TestIsPrivateOrLocalIPBlocksSpecialRanges(t *testing.T) {
	blocked := []string{
		// CGNAT shared address space (RFC 6598).
		"100.64.0.1", "100.127.255.255",
		// Benchmarking (RFC 2544).
		"198.18.0.1", "198.19.255.255",
		// IETF protocol assignments and documentation (RFC 6890, RFC 5737).
		"192.0.0.1", "192.0.2.1", "198.51.100.1", "203.0.113.1",
		// Reserved and broadcast.
		"240.0.0.1", "255.255.255.255",
		// IPv4-mapped and transition mechanisms embedding a private IPv4.
		"::ffff:127.0.0.1", "::ffff:169.254.169.254", "::a00:1", "2002:7f00:1::",
		// IPv6 special-purpose.
		"2001:db8::1", "fc00::1", "fd00::1", "fe80::1", "ff02::1",
	}
	for _, raw := range blocked {
		if !isPrivateOrLocalIP(net.ParseIP(raw)) {
			t.Errorf("isPrivateOrLocalIP(%s) = false, want true", raw)
		}
	}
	allowed := []string{"8.8.8.8", "1.1.1.1", "93.184.216.34", "2606:4700::1111"}
	for _, raw := range allowed {
		if isPrivateOrLocalIP(net.ParseIP(raw)) {
			t.Errorf("isPrivateOrLocalIP(%s) = true, want false", raw)
		}
	}
}

func TestValidateOutboundURLRejectsCGNATLiterals(t *testing.T) {
	for _, raw := range []string{
		"https://100.64.0.1/probe",
		"https://198.18.0.1/probe",
		"https://[::ffff:169.254.169.254]/probe",
	} {
		if _, err := ValidateOutboundURL(context.Background(), raw, OutboundURLPolicy{}); !errors.Is(err, ErrUnsafeURL) {
			t.Errorf("ValidateOutboundURL(%s) error = %v, want ErrUnsafeURL", raw, err)
		}
	}
}

func TestSafeDialContextRejectsPrivateIPs(t *testing.T) {
	policy := OutboundURLPolicy{
		Resolver: func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		},
	}
	dialFn := SafeDialContext(policy)
	_, err := dialFn(context.Background(), "tcp", "rebind.example.com:80")
	if err == nil {
		t.Fatalf("expected dialer to reject private IP from DNS resolution")
	}
	if !errors.Is(err, ErrUnsafeURL) {
		t.Fatalf("expected ErrUnsafeURL, got %v", err)
	}
}

func TestSafeDialContextTriesEachAddress(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	dial := SafeDialContext(OutboundURLPolicy{
		AllowPrivateNetworks: true,
		Resolver: func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.IPv6loopback, net.ParseIP("127.0.0.1")}, nil
		},
	})
	conn, err := dial(context.Background(), "tcp", net.JoinHostPort("dual.example.com", port))
	if err != nil {
		t.Fatalf("the second address was not tried: %v", err)
	}
	_ = conn.Close()
}

func TestExportedSafeHelpers(t *testing.T) {
	if !IsPrivateOrLocalIP(net.ParseIP("127.0.0.1")) {
		t.Fatal("expected 127.0.0.1 to be private/local")
	}
	if IsPrivateOrLocalIP(net.ParseIP("8.8.8.8")) {
		t.Fatal("8.8.8.8 must not be private/local")
	}
	tr := SafeHTTPTransport(OutboundURLPolicy{})
	if tr == nil || tr.DialContext == nil {
		t.Fatal("SafeHTTPTransport must return configured transport")
	}
}
