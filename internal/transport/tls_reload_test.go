package transport

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func certSerial(t *testing.T, mgr *TLSManager) string {
	t.Helper()
	cert, err := mgr.BuildServerTLSConfig().GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	if cert == nil || len(cert.Certificate) == 0 {
		t.Fatal("GetCertificate returned empty certificate")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatalf("parse live cert: %v", err)
	}
	return leaf.SerialNumber.Text(16)
}

func TestReloadWithResult_NoRevokedConfigured(t *testing.T) {
	pki := newTestPKI(t)
	mgr, _, _ := newTestManager(t, pki, nil, nil)

	res := mgr.ReloadWithResult()
	if res.RevokedConfigured {
		t.Error("RevokedConfigured = true, want false when no revoked path is set")
	}
	if res.CertChanged || res.RevokedChanged || res.Changed() {
		t.Errorf("unexpected change flags: %+v", res)
	}
	if res.Err() != nil {
		t.Errorf("Err() = %v, want nil", res.Err())
	}
}

func TestReloadWithResult_CertRotationAndFailureKeepsOld(t *testing.T) {
	pki := newTestPKI(t)
	mgr, dir, _ := newTestManager(t, pki, nil, nil)

	beforeSerial := certSerial(t, mgr)
	res := mgr.ReloadWithResult()
	if res.CertChanged || res.CertErr != nil || res.Changed() || res.Err() != nil {
		t.Fatalf("unchanged reload result = %+v, want no change/no error", res)
	}
	if res.RevokedConfigured {
		t.Error("RevokedConfigured = true, want false")
	}

	// Rotate both cert and key files in place.
	newCertPEM, newKeyPEM, newLeaf := pki.mintLeaf(t, leafSpec{
		cn:  "voicego-server-rotated",
		eku: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	if err := writeFile(filepath.Join(dir, "server.crt"), newCertPEM); err != nil {
		t.Fatalf("rewrite server.crt: %v", err)
	}
	if err := writeFile(filepath.Join(dir, "server.key"), newKeyPEM); err != nil {
		t.Fatalf("rewrite server.key: %v", err)
	}
	res = mgr.ReloadWithResult()
	if !res.CertChanged || res.CertErr != nil || !res.Changed() || res.Err() != nil {
		t.Fatalf("rotation result = %+v, want CertChanged with no error", res)
	}
	if res.RevokedConfigured || res.RevokedChanged {
		t.Errorf("revoked flags = %+v, want unconfigured/unchanged", res)
	}
	afterSerial := certSerial(t, mgr)
	if afterSerial == beforeSerial {
		t.Fatal("live cert serial unchanged after rotation")
	}
	if want := newLeaf.SerialNumber.Text(16); afterSerial != want {
		t.Fatalf("live cert serial = %s, want %s", afterSerial, want)
	}

	// Reloading unchanged files reports no change.
	res = mgr.ReloadWithResult()
	if res.CertChanged || res.CertErr != nil || res.Changed() || res.Err() != nil {
		t.Fatalf("repeat reload result = %+v, want unchanged", res)
	}

	// A corrupt/mismatched pair fails independently and keeps the last-good
	// live certificate.
	if err := writeFile(filepath.Join(dir, "server.crt"), []byte("not a cert")); err != nil {
		t.Fatalf("corrupt server.crt: %v", err)
	}
	res = mgr.ReloadWithResult()
	if res.CertChanged || res.CertErr == nil {
		t.Fatalf("corrupt cert result = %+v, want CertErr and CertChanged=false", res)
	}
	if res.Changed() || res.Err() == nil {
		t.Errorf("Changed=%v Err=%v after corrupt cert, want false/non-nil", res.Changed(), res.Err())
	}
	if got := certSerial(t, mgr); got != newLeaf.SerialNumber.Text(16) {
		t.Fatalf("live cert after failed reload = %s, want last-good %s", got, newLeaf.SerialNumber.Text(16))
	}

	// Restoring a valid pair reloads again; the restored cert differs from the
	// current last-good leaf.
	restoredCert, restoredKey, restoredLeaf := pki.mintLeaf(t, leafSpec{
		cn:  "voicego-server-restored",
		eku: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	if err := writeFile(filepath.Join(dir, "server.crt"), restoredCert); err != nil {
		t.Fatalf("restore server.crt: %v", err)
	}
	if err := writeFile(filepath.Join(dir, "server.key"), restoredKey); err != nil {
		t.Fatalf("restore server.key: %v", err)
	}
	res = mgr.ReloadWithResult()
	if !res.CertChanged || res.CertErr != nil || res.Err() != nil {
		t.Fatalf("recovery reload result = %+v, want CertChanged/no error", res)
	}
	if got := certSerial(t, mgr); got != restoredLeaf.SerialNumber.Text(16) {
		t.Fatalf("live cert after restore = %s, want %s", got, restoredLeaf.SerialNumber.Text(16))
	}
}

func TestReloadWithResult_RevokedAndCertIndependent(t *testing.T) {
	pki := newTestPKI(t)
	mgr, dir, revokedPath := newTestManager(t, pki, []byte{}, nil)

	res := mgr.ReloadWithResult()
	if !res.RevokedConfigured {
		t.Fatal("RevokedConfigured = false, want true")
	}
	if res.RevokedChanged || res.RevokedErr != nil || res.Changed() || res.Err() != nil {
		t.Fatalf("initial empty revoked reload = %+v, want unchanged/no error", res)
	}

	serial := randomSerial(t)
	serialHex := serialKey(serial)
	newCertPEM, newKeyPEM, newLeaf := pki.mintLeaf(t, leafSpec{
		cn:  "voicego-server-rotated",
		eku: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	if err := writeFile(filepath.Join(dir, "server.crt"), newCertPEM); err != nil {
		t.Fatalf("rewrite server.crt: %v", err)
	}
	if err := writeFile(filepath.Join(dir, "server.key"), newKeyPEM); err != nil {
		t.Fatalf("rewrite server.key: %v", err)
	}
	if err := writeFile(revokedPath, []byte(serialHex+"\n")); err != nil {
		t.Fatalf("rewrite revoked: %v", err)
	}

	res = mgr.ReloadWithResult()
	if !res.CertChanged || !res.RevokedChanged || !res.Changed() || res.Err() != nil {
		t.Fatalf("combined update result = %+v, want both changed/no error", res)
	}
	if got := certSerial(t, mgr); got != newLeaf.SerialNumber.Text(16) {
		t.Fatalf("live cert serial = %s, want %s", got, newLeaf.SerialNumber.Text(16))
	}
	rev := mgr.revoked.Load()
	if rev == nil || !rev.contains(serial) || rev.len() != 1 {
		t.Fatalf("live revoked set = %+v (len=%d), want serial present", rev, rev.len())
	}

	res = mgr.ReloadWithResult()
	if res.CertChanged || res.RevokedChanged || res.Changed() || res.Err() != nil {
		t.Fatalf("repeat reload result = %+v, want unchanged", res)
	}

	// Remove revoked and corrupt cert simultaneously: each path fails
	// independently, both errors are joined, and both last-good states stay.
	if err := removeFile(revokedPath); err != nil {
		t.Fatalf("remove revoked: %v", err)
	}
	if err := writeFile(filepath.Join(dir, "server.crt"), []byte("broken")); err != nil {
		t.Fatalf("corrupt server.crt: %v", err)
	}
	res = mgr.ReloadWithResult()
	if res.CertChanged || res.RevokedChanged || res.Changed() {
		t.Errorf("failure flags = %+v, want no changes", res)
	}
	if res.CertErr == nil || res.RevokedErr == nil || res.Err() == nil {
		t.Fatalf("failure errors cert=%v revoked=%v joined=%v, want both set", res.CertErr, res.RevokedErr, res.Err())
	}
	if !errors.Is(res.Err(), res.CertErr) || !errors.Is(res.Err(), res.RevokedErr) {
		t.Errorf("Err() did not join both independent errors: %v", res.Err())
	}
	if got := certSerial(t, mgr); got != newLeaf.SerialNumber.Text(16) {
		t.Fatalf("live cert changed on failure: %s, want %s", got, newLeaf.SerialNumber.Text(16))
	}
	rev = mgr.revoked.Load()
	if rev == nil || !rev.contains(serial) || rev.len() != 1 {
		t.Fatalf("last-good revoked set not retained on failure: %+v", rev)
	}

	// Revoked can still update while cert remains broken.
	second := randomSerial(t)
	if err := writeFile(revokedPath, []byte(serialHex+"\n"+serialKey(second)+"\n")); err != nil {
		t.Fatalf("rewrite revoked two: %v", err)
	}
	res = mgr.ReloadWithResult()
	if res.CertChanged || res.CertErr == nil {
		t.Errorf("cert flags on still-broken cert = %+v, want CertErr/no change", res)
	}
	if !res.RevokedChanged || res.RevokedErr != nil || !res.Changed() {
		t.Errorf("revoked flags on two-serial update = %+v, want RevokedChanged", res)
	}
	if res.Err() == nil || !strings.Contains(res.Err().Error(), "cert") && !strings.Contains(res.Err().Error(), "PEM") &&
		!strings.Contains(res.Err().Error(), "tls") {
		// The exact wrapped error text is implementation-defined; require
		// only that the cert failure is still surfaced.
		t.Errorf("joined Err() lost cert failure: %v", res.Err())
	}
	rev = mgr.revoked.Load()
	if rev == nil || !rev.contains(serial) || !rev.contains(second) || rev.len() != 2 {
		t.Fatalf("revoked set after independent update = %+v (len=%d), want 2", rev, rev.len())
	}

	// Restoring only the cert succeeds while revoked stays unchanged.
	restoredCert, restoredKey, restoredLeaf := pki.mintLeaf(t, leafSpec{
		cn:  "voicego-server-restored",
		eku: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	if err := writeFile(filepath.Join(dir, "server.crt"), restoredCert); err != nil {
		t.Fatalf("restore server.crt: %v", err)
	}
	if err := writeFile(filepath.Join(dir, "server.key"), restoredKey); err != nil {
		t.Fatalf("restore server.key: %v", err)
	}
	res = mgr.ReloadWithResult()
	if !res.CertChanged || res.CertErr != nil || res.RevokedChanged || res.RevokedErr != nil {
		t.Fatalf("cert-only recovery result = %+v, want cert changed only", res)
	}
	if res.Err() != nil {
		t.Errorf("Err() on successful recovery = %v, want nil", res.Err())
	}
	if got := certSerial(t, mgr); got != restoredLeaf.SerialNumber.Text(16) {
		t.Fatalf("live cert after recovery = %s, want %s", got, restoredLeaf.SerialNumber.Text(16))
	}
}

func TestReloadResult_ChangedAndErrSemantics(t *testing.T) {
	certErr := errors.New("cert failed")
	revokedErr := errors.New("revoked failed")
	tests := []struct {
		name        string
		result      ReloadResult
		wantChanged bool
		wantErr     bool
	}{
		{name: "zero"},
		{name: "cert changed", result: ReloadResult{CertChanged: true}, wantChanged: true},
		{name: "revoked changed", result: ReloadResult{RevokedChanged: true}, wantChanged: true},
		{
			name:        "both changed despite errors",
			result:      ReloadResult{CertChanged: true, RevokedChanged: true, CertErr: certErr, RevokedErr: revokedErr},
			wantChanged: true,
			wantErr:     true,
		},
		{
			name:   "revoked configured alone is not a change",
			result: ReloadResult{RevokedConfigured: true},
		},
		{
			name:        "cert changed with revoked error",
			result:      ReloadResult{CertChanged: true, RevokedConfigured: true, RevokedErr: revokedErr},
			wantChanged: true,
			wantErr:     true,
		},
		{
			name:    "cert error only",
			result:  ReloadResult{CertErr: certErr},
			wantErr: true,
		},
		{
			name:    "revoked error only",
			result:  ReloadResult{RevokedConfigured: true, RevokedErr: revokedErr},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.result.Changed(); got != tc.wantChanged {
				t.Errorf("Changed() = %v, want %v", got, tc.wantChanged)
			}
			err := tc.result.Err()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Err() = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.result.CertErr != nil && !errors.Is(err, tc.result.CertErr) {
				t.Errorf("Err() = %v does not wrap CertErr", err)
			}
			if tc.result.RevokedErr != nil && !errors.Is(err, tc.result.RevokedErr) {
				t.Errorf("Err() = %v does not wrap RevokedErr", err)
			}
		})
	}
}
