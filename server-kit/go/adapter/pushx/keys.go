package pushx

import (
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// GenerateVAPIDKeys creates a Web Push application server key pair: the
// uncompressed P-256 public point and the private scalar, both base64url
// without padding, which is what WebPushConfig and PushManager.subscribe take.
func GenerateVAPIDKeys() (public, private string, err error) {
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	return base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
		base64.RawURLEncoding.EncodeToString(key.Bytes()), nil
}

// WebPushConfigFromEnv reads WEB_PUSH_PUBLIC_KEY, WEB_PUSH_PRIVATE_KEY and
// WEB_PUSH_SUBJECT. Empty keys mean push is off; check Valid before use.
func WebPushConfigFromEnv() WebPushConfig {
	return WebPushConfig{
		PublicKey:  strings.TrimSpace(os.Getenv("WEB_PUSH_PUBLIC_KEY")),
		PrivateKey: strings.TrimSpace(os.Getenv("WEB_PUSH_PRIVATE_KEY")),
		Subject:    strings.TrimSpace(os.Getenv("WEB_PUSH_SUBJECT")),
	}
}

// Enabled reports whether keys are configured at all. A configured but
// invalid pair is an error for the host to report, not a silent off.
func (c WebPushConfig) Enabled() bool { return c.PrivateKey != "" || c.PublicKey != "" }

// Notification images are fetched by the operating system, which sends no
// session. A signed, expiring URL lets the API serve such an image to whoever
// holds the notification and to no one else, without a login.

// ErrSignedURL reports a signed URL that is malformed, forged, or expired.
var ErrSignedURL = errors.New("pushx: invalid or expired signed URL")

// SignPath returns path with exp and sig query parameters. The signature
// covers the path and the expiry, so neither can be changed.
func SignPath(secret []byte, path string, expires time.Time) string {
	exp := strconv.FormatInt(expires.Unix(), 10)
	return path + "?exp=" + exp + "&sig=" + pathSignature(secret, path, exp)
}

// VerifyPath checks a path signed by SignPath, given its query string.
func VerifyPath(secret []byte, path, rawQuery string, now time.Time) error {
	if len(secret) < 16 {
		return ErrSignedURL
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return ErrSignedURL
	}
	exp, sig := q.Get("exp"), q.Get("sig")
	unix, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || now.Unix() > unix {
		return ErrSignedURL
	}
	if subtle.ConstantTimeCompare([]byte(sig), []byte(pathSignature(secret, path, exp))) != 1 {
		return ErrSignedURL
	}
	return nil
}

func pathSignature(secret []byte, path, exp string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(path))
	mac.Write([]byte{0})
	mac.Write([]byte(exp))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:18])
}
