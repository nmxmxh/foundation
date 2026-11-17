package pushx

import (
	"strings"
	"testing"
	"time"
)

func TestVAPIDKeysAndSignedPaths(t *testing.T) {
	public, private, err := GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	if !(WebPushConfig{public, private, "mailto:ops@example.com"}).Valid() || len(public) != 87 || len(private) != 43 {
		t.Fatalf("generated pair is not a valid config: %d/%d", len(public), len(private))
	}
	t.Setenv("WEB_PUSH_PUBLIC_KEY", " "+public)
	t.Setenv("WEB_PUSH_PRIVATE_KEY", private)
	t.Setenv("WEB_PUSH_SUBJECT", "mailto:ops@example.com")
	if c := WebPushConfigFromEnv(); !c.Valid() || !c.Enabled() || (WebPushConfig{}).Enabled() {
		t.Fatal("env config not read")
	}

	secret := []byte("0123456789abcdef0123")
	now := time.Unix(1_800_000_000, 0)
	signed := SignPath(secret, "/v1/notification-maps/offer/1.png", now.Add(time.Hour))
	path, query, _ := strings.Cut(signed, "?")
	if err := VerifyPath(secret, path, query, now); err != nil {
		t.Fatalf("own signature rejected: %v", err)
	}
	for name, check := range map[string]func() error{
		"expired":      func() error { return VerifyPath(secret, path, query, now.Add(2*time.Hour)) },
		"other path":   func() error { return VerifyPath(secret, "/v1/notification-maps/offer/2.png", query, now) },
		"later expiry": func() error { return VerifyPath(secret, path, strings.Replace(query, "exp=", "exp=9", 1), now) },
		"other secret": func() error { return VerifyPath([]byte("another-secret-0000"), path, query, now) },
		"short secret": func() error { return VerifyPath([]byte("short"), path, query, now) },
		"no query":     func() error { return VerifyPath(secret, path, "", now) },
	} {
		if check() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
