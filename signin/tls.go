package signin

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The lifetimes of Magpie's own CA and of the certificates it issues the
// listener. A leaf is renewed once it has less than a third left.
const (
	caLifetime   = 10 * 365 * 24 * time.Hour
	leafLifetime = 90 * 24 * time.Hour
)

// Certs is the listener's certificate: the operator's files, reread at
// each renewal, or a certificate of Magpie's own CA, renewed before it
// expires. The CA's certificate stays, so the hub's caFile does too.
type Certs struct {
	mu   sync.RWMutex
	cert *tls.Certificate

	certFile, keyFile string

	ca    *x509.Certificate
	caKey *ecdsa.PrivateKey
	hosts []string
	now   func() time.Time
}

// OperatorCerts serves the operator's certificate and key.
func OperatorCerts(certFile, keyFile string) (*Certs, error) {
	c := &Certs{certFile: certFile, keyFile: keyFile}
	return c, c.Renew()
}

// OwnCerts serves certificates for hosts from Magpie's own CA, whose
// certificate is caFile and key caKeyFile; it makes them when either is
// missing.
func OwnCerts(caFile, caKeyFile string, hosts []string, now func() time.Time) (*Certs, error) {
	if now == nil {
		now = time.Now
	}
	ca, key, err := loadCA(caFile, caKeyFile)
	if errors.Is(err, os.ErrNotExist) {
		ca, key, err = makeCA(caFile, caKeyFile, now())
	}
	if err != nil {
		return nil, fmt.Errorf("the sign-in's CA: %w", err)
	}
	c := &Certs{ca: ca, caKey: key, hosts: hosts, now: now}
	return c, c.Renew()
}

// GetCertificate is tls.Config's.
func (c *Certs) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cert, nil
}

// Renew rereads the operator's files, or issues a new certificate when
// the current one has less than a third of its life left.
func (c *Certs) Renew() error {
	if c.ca == nil {
		cert, err := tls.LoadX509KeyPair(c.certFile, c.keyFile)
		if err != nil {
			return fmt.Errorf("the sign-in's certificate: %w", err)
		}
		c.set(&cert)
		return nil
	}
	now := c.now()
	c.mu.RLock()
	cur := c.cert
	c.mu.RUnlock()
	if cur != nil && cur.Leaf.NotAfter.Sub(now) > leafLifetime/3 {
		return nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	t := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: c.hosts[0]},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(leafLifetime),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	for _, h := range c.hosts {
		if ip := net.ParseIP(h); ip != nil {
			t.IPAddresses = append(t.IPAddresses, ip)
		} else {
			t.DNSNames = append(t.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, t, c.ca, &key.PublicKey, c.caKey)
	if err != nil {
		return err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return err
	}
	c.set(&tls.Certificate{Certificate: [][]byte{der, c.ca.Raw}, PrivateKey: key, Leaf: leaf})
	return nil
}

func (c *Certs) set(cert *tls.Certificate) {
	c.mu.Lock()
	c.cert = cert
	c.mu.Unlock()
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n
}

func loadCA(caFile, caKeyFile string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	cb, err := os.ReadFile(caFile)
	if err != nil {
		return nil, nil, err
	}
	kb, err := os.ReadFile(caKeyFile)
	if err != nil {
		return nil, nil, err
	}
	cp, _ := pem.Decode(cb)
	kp, _ := pem.Decode(kb)
	if cp == nil || kp == nil {
		return nil, nil, errors.New("not PEM")
	}
	ca, err := x509.ParseCertificate(cp.Bytes)
	if err != nil {
		return nil, nil, err
	}
	key, err := x509.ParseECPrivateKey(kp.Bytes)
	return ca, key, err
}

func makeCA(caFile, caKeyFile string, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	t := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: "Magpie sign-in CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(caLifetime), IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	// The key first: a certificate without its key is made again.
	if err := writeFile(caKeyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600); err != nil {
		return nil, nil, err
	}
	if err := writeFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return nil, nil, err
	}
	ca, err := x509.ParseCertificate(der)
	return ca, key, err
}

// writeFile writes a file whole or not at all.
func writeFile(path string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
