package transport

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// testPKI is a self-contained certificate authority + a handful of leaf certs
// minted on the fly for the mTLS tests. No .pem files are committed; everything
// here is generated per-test with crypto/x509 + ECDSA P-256.
type testPKI struct {
	caCert    *x509.Certificate
	caKey     *ecdsa.PrivateKey
	caCertPEM []byte

	// A second, unrelated CA so we can mint a "wrong-CA" client the server's
	// CA pool will reject.
	otherCACert *x509.Certificate
	otherCAKey  *ecdsa.PrivateKey
}

// newTestPKI builds the primary CA and an unrelated other CA.
func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	caCert, caKey, caPEM := mintCA(t, "voicego-test-ca")
	otherCert, otherKey, _ := mintCA(t, "voicego-test-other-ca")
	return &testPKI{
		caCert:      caCert,
		caKey:       caKey,
		caCertPEM:   caPEM,
		otherCACert: otherCert,
		otherCAKey:  otherKey,
	}
}

// mintCA creates a self-signed CA certificate and key, returning the parsed
// cert, the key, and the PEM encoding of the cert.
func mintCA(t *testing.T, cn string) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("mintCA: generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("mintCA: create cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("mintCA: parse cert: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return cert, key, pemBytes
}

// leafSpec parameterises a minted leaf certificate.
type leafSpec struct {
	cn        string
	dnsSANs   []string
	serial    *big.Int
	notBefore time.Time
	notAfter  time.Time
	eku       []x509.ExtKeyUsage
	// signWith / signKey override the issuing CA (default: the primary CA).
	signWith *x509.Certificate
	signKey  *ecdsa.PrivateKey
}

// mintLeaf creates a leaf certificate signed by the primary CA (or an override
// in spec), returning the cert PEM, key PEM, and the parsed *x509.Certificate.
func (p *testPKI) mintLeaf(t *testing.T, spec leafSpec) (certPEM, keyPEM []byte, cert *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("mintLeaf: generate key: %v", err)
	}
	serial := spec.serial
	if serial == nil {
		serial = randomSerial(t)
	}
	nb := spec.notBefore
	if nb.IsZero() {
		nb = time.Now().Add(-time.Hour)
	}
	na := spec.notAfter
	if na.IsZero() {
		na = time.Now().Add(24 * time.Hour)
	}
	eku := spec.eku
	if eku == nil {
		eku = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: spec.cn},
		DNSNames:     spec.dnsSANs,
		NotBefore:    nb,
		NotAfter:     na,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  eku,
	}
	issuer := p.caCert
	issuerKey := p.caKey
	if spec.signWith != nil {
		issuer = spec.signWith
		issuerKey = spec.signKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, &key.PublicKey, issuerKey)
	if err != nil {
		t.Fatalf("mintLeaf: create cert: %v", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("mintLeaf: parse cert: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("mintLeaf: marshal key: %v", err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, parsed
}

// serverCert mints a ServerAuth EKU leaf signed by the primary CA.
func (p *testPKI) serverCert(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	c, k, _ := p.mintLeaf(t, leafSpec{
		cn:      "voicego-server",
		dnsSANs: []string{"localhost"},
		eku:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	return c, k
}

// randomSerial returns a positive random 128-bit serial.
func randomSerial(t *testing.T) *big.Int {
	t.Helper()
	max := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, max)
	if err != nil {
		t.Fatalf("randomSerial: %v", err)
	}
	// Avoid 0 (some stacks reject a zero serial).
	if n.Sign() == 0 {
		n = big.NewInt(1)
	}
	return n
}

// writeTempFile writes data to a uniquely-named file under dir and returns the
// path. Used to materialise cert/key/CA/revoked files for the loader tests.
func writeTempFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("writeTempFile %s: %v", p, err)
	}
	return p
}

// writeFile overwrites an existing file path (used by hotload/reload tests to
// rewrite cert/key/revoked files in place).
func writeFile(path string, data []byte) error { return os.WriteFile(path, data, 0o600) }

// removeFile deletes a file path (used to simulate a revoked file vanishing).
func removeFile(path string) error { return os.Remove(path) }
