package projectiongw

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"sync"
	"time"
)

const (
	// A pinned certificate lives 10 days (WebTransport's hash pinning accepts
	// at most 14) and is replaced after 5.
	pinnedCertLife   = 10 * 24 * time.Hour
	pinnedCertRotate = 5 * 24 * time.Hour
)

// pinnedCerts is the endpoint's own certificate, for hash pinning. It is
// replaced after pinnedCertRotate. The hashes of the current and the previous
// certificate are offered while each is valid.
type pinnedCerts struct {
	mu       sync.Mutex
	now      func() time.Time
	current  *tls.Certificate
	made     time.Time
	previous *tls.Certificate
	hashList [][]byte
}

func (c *pinnedCerts) certificate(now time.Time) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Sub(c.made) >= pinnedCertRotate {
		if err := c.rotateLocked(now); err != nil {
			return nil, err
		}
	}
	return c.current, nil
}

func (c *pinnedCerts) hashes(now time.Time) [][]byte {
	if _, err := c.certificate(now); err != nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([][]byte, len(c.hashList))
	copy(out, c.hashList)
	return out
}

func (c *pinnedCerts) rotate(now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rotateLocked(now)
}

func (c *pinnedCerts) rotateLocked(now time.Time) error {
	cert, err := newPinnedCertificate(now)
	if err != nil {
		return err
	}
	c.previous, c.current, c.made = c.current, cert, now
	c.hashList = c.hashList[:0]
	for _, kept := range []*tls.Certificate{c.current, c.previous} {
		if kept != nil && now.Before(kept.Leaf.NotAfter) {
			sum := sha256.Sum256(kept.Leaf.Raw)
			c.hashList = append(c.hashList, sum[:])
		}
	}
	return nil
}

// newPinnedCertificate makes a self-signed ECDSA P-256 certificate that
// WebTransport's serverCertificateHashes accepts: X.509 v3, valid for less
// than 14 days.
func newPinnedCertificate(now time.Time) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 126))
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "foundation realtime datagram"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(pinnedCertLife),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}
