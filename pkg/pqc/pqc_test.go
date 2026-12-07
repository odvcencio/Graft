package pqc

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHybridSignVerifyAndTamperRejection(t *testing.T) {
	priv, pub, err := GenerateHybridKeypair()
	if err != nil {
		t.Fatalf("GenerateHybridKeypair: %v", err)
	}

	payload := []byte("tree abc123\nauthor draco\n\nfeat: quantum-safe commit\n")
	sig, err := priv.Sign(payload)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if !IsPQCSignature(sig) {
		t.Fatalf("expected IsPQCSignature=true for %q", sig[:32])
	}

	gotPub, err := Verify(payload, sig)
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	if !gotPub.Equal(pub) {
		t.Fatalf("verified public key mismatch")
	}
	if err := VerifyWithPublicKey(payload, sig, pub); err != nil {
		t.Fatalf("VerifyWithPublicKey failed: %v", err)
	}

	// Wrong payload MUST fail.
	if _, err := Verify([]byte("tampered"), sig); err == nil {
		t.Fatalf("expected verification to fail on modified payload")
	}

	// Flipping 1 bit in Ed25519 half MUST fail.
	parts := strings.SplitN(sig, ":", 4)
	blob, _ := base64.StdEncoding.DecodeString(parts[3])
	blobEd := append([]byte(nil), blob...)
	blobEd[5] ^= 0x01
	badEdSig := strings.Join([]string{parts[0], parts[1], parts[2], base64.StdEncoding.EncodeToString(blobEd)}, ":")
	if _, err := Verify(payload, badEdSig); err == nil {
		t.Fatalf("expected failure when Ed25519 half is tampered")
	}

	// Flipping 1 bit in ML-DSA-65 half MUST fail.
	blobML := append([]byte(nil), blob...)
	blobML[len(blobML)-10] ^= 0x80
	badMLSig := strings.Join([]string{parts[0], parts[1], parts[2], base64.StdEncoding.EncodeToString(blobML)}, ":")
	if _, err := Verify(payload, badMLSig); err == nil {
		t.Fatalf("expected failure when ML-DSA-65 half is tampered")
	}

	// Different key MUST fail VerifyWithPublicKey.
	_, otherPub, _ := GenerateHybridKeypair()
	if err := VerifyWithPublicKey(payload, sig, otherPub); err == nil {
		t.Fatalf("expected VerifyWithPublicKey to fail for untrusted key")
	}
}

func TestHybridKeyPersistenceAndAuthorizedFormat(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_pqc")

	priv, pub, err := GenerateHybridKeypair()
	if err != nil {
		t.Fatalf("GenerateHybridKeypair: %v", err)
	}
	if err := WriteKeypairFiles(keyPath, priv); err != nil {
		t.Fatalf("WriteKeypairFiles: %v", err)
	}

	pemBytes := priv.MarshalPEM()
	if !IsPQCPrivateKeyPEM(pemBytes) {
		t.Fatalf("expected IsPQCPrivateKeyPEM=true")
	}
	parsedPriv, err := ParsePrivateKeyPEM(pemBytes)
	if err != nil {
		t.Fatalf("ParsePrivateKeyPEM: %v", err)
	}
	if !parsedPriv.Public().Equal(pub) {
		t.Fatalf("round-tripped private key public mismatch")
	}

	authLine := pub.MarshalAuthorized()
	if !IsAuthorizedPQCKey(authLine) {
		t.Fatalf("expected IsAuthorizedPQCKey=true")
	}
	parsedPub, err := ParsePublicKeyAuthorized(authLine)
	if err != nil {
		t.Fatalf("ParsePublicKeyAuthorized: %v", err)
	}
	if parsedPub.Fingerprint() != pub.Fingerprint() || !strings.HasPrefix(pub.Fingerprint(), "PQC-SHA256:") {
		t.Fatalf("unexpected fingerprint %q", pub.Fingerprint())
	}
}

func TestPQCTLS13HandshakeUsesX25519MLKEM768(t *testing.T) {
	certKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate cert key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &certKey.PublicKey, certKey)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: certKey}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srvTLS := NewTLSConfig()
	srvTLS.Certificates = []tls.Certificate{cert}
	srv.TLS = srvTLS
	srv.StartTLS()
	defer srv.Close()

	pool := x509.NewCertPool()
	parsedCert, _ := x509.ParseCertificate(der)
	pool.AddCert(parsedCert)

	tr := NewHTTPTransport()
	tr.TLSClientConfig.RootCAs = pool
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("PQC TLS GET failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.TLS == nil || resp.TLS.Version != tls.VersionTLS13 {
		t.Fatalf("expected TLS 1.3, got %v", resp.TLS)
	}
	if resp.TLS.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("expected X25519MLKEM768 key exchange, got %v", resp.TLS.CurveID)
	}
}
