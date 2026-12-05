package signin_test

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiviarium/magpie/signin"
)

// Magpie's own CA issues the listener's certificate and renews it; a
// client that trusts only the CA's file, as the hub does, accepts both,
// and a restart keeps the CA.
func TestOwnCerts(t *testing.T) {
	dir := t.TempDir()
	caFile, keyFile := filepath.Join(dir, "signin-ca.crt"), filepath.Join(dir, "secrets", "signin-ca.key")
	clk := &clock{t: time.Now()}
	c, err := signin.OwnCerts(caFile, keyFile, []string{"hub.example.test", "127.0.0.1"}, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(keyFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the CA key: %v %v", fi, err)
	}
	pem, _ := os.ReadFile(caFile)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pem)
	verify := func(c *signin.Certs) *x509.Certificate {
		t.Helper()
		cert, _ := c.GetCertificate(&tls.ClientHelloInfo{})
		if _, err := cert.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "hub.example.test", CurrentTime: clk.Now()}); err != nil {
			t.Fatal(err)
		}
		return cert.Leaf
	}
	first := verify(c)
	clk.Add(30 * 24 * time.Hour)
	if err := c.Renew(); err != nil {
		t.Fatal(err)
	}
	if verify(c).SerialNumber.Cmp(first.SerialNumber) != 0 {
		t.Fatal("renewed a certificate with two thirds of its life left")
	}
	clk.Add(31 * 24 * time.Hour)
	if err := c.Renew(); err != nil {
		t.Fatal(err)
	}
	if verify(c).SerialNumber.Cmp(first.SerialNumber) == 0 {
		t.Fatal("did not renew a certificate with less than a third of its life left")
	}
	again, err := signin.OwnCerts(caFile, keyFile, []string{"hub.example.test"}, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	verify(again)
	if b, _ := os.ReadFile(caFile); string(b) != string(pem) {
		t.Fatal("a restart made a new CA")
	}
}
