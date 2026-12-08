// Package pqc implements post-quantum cryptographic primitives for Graft and Orchard:
//   - Hybrid Ed25519 + ML-DSA-65 (NIST FIPS 204) commit, tag, and webhook signatures
//   - TLS 1.3 with Hybrid X25519MLKEM768 (NIST FIPS 203) post-quantum key exchange
package pqc

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

const (
	// SignaturePrefix identifies Graft/Orchard post-quantum hybrid signatures.
	SignaturePrefix = "pqcsig-v1"
	// HybridAlgorithm identifies the Ed25519 + ML-DSA-65 (FIPS 204) hybrid scheme.
	HybridAlgorithm = "hybrid-ed25519-mldsa65"
	// AuthorizedKeyType is the single-line public key prefix compatible with allowed_signers.
	AuthorizedKeyType = "graft-pqc-ed25519-mldsa65"
	// PrivateKeyPEMType is the PEM block header for persisted hybrid private keys.
	PrivateKeyPEMType = "GRAFT PQC HYBRID PRIVATE KEY"

	hybridKeyVersion    byte = 1
	hybridSigVersion    byte = 1
	hybridDomainContext      = "graft-pqc-v1\x00"

	ed25519SeedSize = ed25519.SeedSize        // 32 bytes
	ed25519PubSize  = ed25519.PublicKeySize   // 32 bytes
	ed25519SigSize  = ed25519.SignatureSize   // 64 bytes
	mldsaSeedSize   = mldsa65.SeedSize        // 32 bytes
	mldsaPubSize    = mldsa65.PublicKeySize   // 1952 bytes
	mldsaSigSize    = mldsa65.SignatureSize   // 3309 bytes
)

// HybridPrivateKey holds an Ed25519 + ML-DSA-65 (FIPS 204) signing keypair.
type HybridPrivateKey struct {
	edPriv  ed25519.PrivateKey
	edPub   ed25519.PublicKey
	mlSeed  [mldsaSeedSize]byte
	mlPriv  *mldsa65.PrivateKey
	mlPub   *mldsa65.PublicKey
}

// HybridPublicKey holds the classical Ed25519 and post-quantum ML-DSA-65 public keys.
type HybridPublicKey struct {
	edPub ed25519.PublicKey
	mlPub *mldsa65.PublicKey
}

// GenerateHybridKeypair generates a fresh Ed25519 + ML-DSA-65 (FIPS 204) keypair
// using crypto/rand.
func GenerateHybridKeypair() (*HybridPrivateKey, *HybridPublicKey, error) {
	var edSeed [ed25519SeedSize]byte
	if _, err := rand.Read(edSeed[:]); err != nil {
		return nil, nil, fmt.Errorf("pqc: generate ed25519 seed: %w", err)
	}
	var mlSeed [mldsaSeedSize]byte
	if _, err := rand.Read(mlSeed[:]); err != nil {
		return nil, nil, fmt.Errorf("pqc: generate ml-dsa-65 seed: %w", err)
	}
	return keypairFromSeeds(edSeed, mlSeed), keypairFromSeeds(edSeed, mlSeed).Public(), nil
}

func keypairFromSeeds(edSeed [ed25519SeedSize]byte, mlSeed [mldsaSeedSize]byte) *HybridPrivateKey {
	edPriv := ed25519.NewKeyFromSeed(edSeed[:])
	edPub := edPriv.Public().(ed25519.PublicKey)
	mlPub, mlPriv := mldsa65.NewKeyFromSeed(&mlSeed)
	return &HybridPrivateKey{
		edPriv: edPriv,
		edPub:  edPub,
		mlSeed: mlSeed,
		mlPriv: mlPriv,
		mlPub:  mlPub,
	}
}

// Public returns the corresponding HybridPublicKey.
func (k *HybridPrivateKey) Public() *HybridPublicKey {
	if k == nil {
		return nil
	}
	return &HybridPublicKey{
		edPub: append(ed25519.PublicKey(nil), k.edPub...),
		mlPub: k.mlPub,
	}
}

// MarshalBinary encodes the private key seeds into a compact versioned binary envelope.
func (k *HybridPrivateKey) MarshalBinary() []byte {
	out := make([]byte, 1+ed25519SeedSize+mldsaSeedSize)
	out[0] = hybridKeyVersion
	copy(out[1:1+ed25519SeedSize], k.edPriv.Seed())
	copy(out[1+ed25519SeedSize:], k.mlSeed[:])
	return out
}

// MarshalPEM encodes the private key in PEM armor suitable for 0600 file storage.
func (k *HybridPrivateKey) MarshalPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{
		Type:  PrivateKeyPEMType,
		Bytes: k.MarshalBinary(),
	})
}

// ParsePrivateKeyPEM parses a PEM-armored Graft PQC hybrid private key.
func ParsePrivateKeyPEM(raw []byte) (*HybridPrivateKey, error) {
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != PrivateKeyPEMType {
		return nil, errors.New("pqc: invalid private key PEM block")
	}
	if len(block.Bytes) != 1+ed25519SeedSize+mldsaSeedSize || block.Bytes[0] != hybridKeyVersion {
		return nil, errors.New("pqc: unsupported private key version or length")
	}
	var edSeed [ed25519SeedSize]byte
	var mlSeed [mldsaSeedSize]byte
	copy(edSeed[:], block.Bytes[1:1+ed25519SeedSize])
	copy(mlSeed[:], block.Bytes[1+ed25519SeedSize:])
	return keypairFromSeeds(edSeed, mlSeed), nil
}

// IsPQCPrivateKeyPEM reports whether raw contains a Graft PQC hybrid private key PEM.
func IsPQCPrivateKeyPEM(raw []byte) bool {
	block, _ := pem.Decode(raw)
	return block != nil && block.Type == PrivateKeyPEMType
}

// MarshalBinary encodes the hybrid public key as: version(1) || ed25519_pub(32) || mldsa65_pub(1952).
func (p *HybridPublicKey) MarshalBinary() []byte {
	if p == nil || len(p.edPub) != ed25519PubSize || p.mlPub == nil {
		return nil
	}
	mlBytes, err := p.mlPub.MarshalBinary()
	if err != nil || len(mlBytes) != mldsaPubSize {
		return nil
	}
	out := make([]byte, 1+ed25519PubSize+mldsaPubSize)
	out[0] = hybridKeyVersion
	copy(out[1:1+ed25519PubSize], p.edPub)
	copy(out[1+ed25519PubSize:], mlBytes)
	return out
}

// ParsePublicKeyBinary decodes a versioned binary hybrid public key.
func ParsePublicKeyBinary(data []byte) (*HybridPublicKey, error) {
	if len(data) != 1+ed25519PubSize+mldsaPubSize || data[0] != hybridKeyVersion {
		return nil, errors.New("pqc: invalid hybrid public key length or version")
	}
	edPub := make(ed25519.PublicKey, ed25519PubSize)
	copy(edPub, data[1:1+ed25519PubSize])

	var mlPub mldsa65.PublicKey
	if err := mlPub.UnmarshalBinary(data[1+ed25519PubSize:]); err != nil {
		return nil, fmt.Errorf("pqc: unmarshal ml-dsa-65 public key: %w", err)
	}
	return &HybridPublicKey{edPub: edPub, mlPub: &mlPub}, nil
}

// MarshalAuthorized encodes the public key as a single authorized_keys-style line:
// "graft-pqc-ed25519-mldsa65 <base64>\n".
func (p *HybridPublicKey) MarshalAuthorized() []byte {
	raw := p.MarshalBinary()
	return []byte(AuthorizedKeyType + " " + base64.StdEncoding.EncodeToString(raw) + "\n")
}

// ParsePublicKeyAuthorized parses a single-line "graft-pqc-ed25519-mldsa65 <base64>" public key.
func ParsePublicKeyAuthorized(line []byte) (*HybridPublicKey, error) {
	fields := strings.Fields(string(line))
	if len(fields) < 2 || fields[0] != AuthorizedKeyType {
		return nil, errors.New("pqc: invalid authorized public key format")
	}
	raw, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return nil, fmt.Errorf("pqc: decode authorized public key: %w", err)
	}
	return ParsePublicKeyBinary(raw)
}

// IsAuthorizedPQCKey reports whether line begins with the Graft PQC authorized key type.
func IsAuthorizedPQCKey(line []byte) bool {
	fields := strings.Fields(string(line))
	return len(fields) >= 2 && fields[0] == AuthorizedKeyType
}

// Fingerprint returns the canonical SHA-256 fingerprint ("PQC-SHA256:<b64>") of the hybrid public key.
func (p *HybridPublicKey) Fingerprint() string {
	sum := sha256.Sum256(p.MarshalBinary())
	return "PQC-SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// Equal performs a constant-time comparison of two hybrid public keys.
func (p *HybridPublicKey) Equal(other *HybridPublicKey) bool {
	if p == nil || other == nil {
		return false
	}
	a := p.MarshalBinary()
	b := other.MarshalBinary()
	return len(a) > 0 && subtle.ConstantTimeCompare(a, b) == 1
}

func domainSeparatedMessage(payload []byte) []byte {
	msg := make([]byte, len(hybridDomainContext)+len(payload))
	copy(msg, hybridDomainContext)
	copy(msg[len(hybridDomainContext):], payload)
	return msg
}

// Sign produces a domain-separated hybrid Ed25519 + ML-DSA-65 signature string:
// "pqcsig-v1:hybrid-ed25519-mldsa65:<pub-b64>:<sig-b64>".
func (k *HybridPrivateKey) Sign(payload []byte) (string, error) {
	if k == nil || len(k.edPriv) != ed25519.PrivateKeySize || k.mlPriv == nil {
		return "", errors.New("pqc: uninitialized hybrid private key")
	}
	msg := domainSeparatedMessage(payload)

	edSig := ed25519.Sign(k.edPriv, msg)
	mlSig, err := k.mlPriv.Sign(rand.Reader, msg, crypto.Hash(0))
	if err != nil {
		return "", fmt.Errorf("pqc: ml-dsa-65 sign: %w", err)
	}
	if len(mlSig) != mldsaSigSize {
		return "", fmt.Errorf("pqc: unexpected ml-dsa-65 signature length %d", len(mlSig))
	}

	sigBlob := make([]byte, 1+ed25519SigSize+mldsaSigSize)
	sigBlob[0] = hybridSigVersion
	copy(sigBlob[1:1+ed25519SigSize], edSig)
	copy(sigBlob[1+ed25519SigSize:], mlSig)

	pubB64 := base64.StdEncoding.EncodeToString(k.Public().MarshalBinary())
	sigB64 := base64.StdEncoding.EncodeToString(sigBlob)
	return fmt.Sprintf("%s:%s:%s:%s", SignaturePrefix, HybridAlgorithm, pubB64, sigB64), nil
}

// IsPQCSignature reports whether a signature string uses the pqcsig-v1 format.
func IsPQCSignature(sig string) bool {
	return strings.HasPrefix(strings.TrimSpace(sig), SignaturePrefix+":")
}

// Verify parses and cryptographically verifies BOTH the Ed25519 and ML-DSA-65
// halves of a pqcsig-v1 signature, returning the verified embedded public key.
func Verify(payload []byte, signature string) (*HybridPublicKey, error) {
	parts := strings.SplitN(strings.TrimSpace(signature), ":", 4)
	if len(parts) != 4 {
		return nil, errors.New("pqc: invalid signature format (expected 4 parts)")
	}
	if parts[0] != SignaturePrefix {
		return nil, fmt.Errorf("pqc: unsupported signature prefix %q", parts[0])
	}
	if parts[1] != HybridAlgorithm {
		return nil, fmt.Errorf("pqc: unsupported signature algorithm %q", parts[1])
	}

	pubBytes, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("pqc: decode public key: %w", err)
	}
	pub, err := ParsePublicKeyBinary(pubBytes)
	if err != nil {
		return nil, err
	}

	sigBlob, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil {
		return nil, fmt.Errorf("pqc: decode signature blob: %w", err)
	}
	if len(sigBlob) != 1+ed25519SigSize+mldsaSigSize || sigBlob[0] != hybridSigVersion {
		return nil, errors.New("pqc: invalid signature blob version or length")
	}

	edSig := sigBlob[1 : 1+ed25519SigSize]
	mlSig := sigBlob[1+ed25519SigSize:]
	msg := domainSeparatedMessage(payload)

	// Both classical (Ed25519) AND post-quantum (ML-DSA-65) signatures MUST verify.
	edOK := ed25519.Verify(pub.edPub, msg, edSig)
	mlOK := mldsa65.Verify(pub.mlPub, msg, nil, mlSig)
	if !edOK || !mlOK {
		return nil, errors.New("pqc: hybrid signature verification failed")
	}
	return pub, nil
}

// VerifyWithPublicKey verifies a pqcsig-v1 signature AND ensures the signing key
// matches trustedPub in constant time.
func VerifyWithPublicKey(payload []byte, signature string, trustedPub *HybridPublicKey) error {
	pub, err := Verify(payload, signature)
	if err != nil {
		return err
	}
	if !pub.Equal(trustedPub) {
		return errors.New("pqc: signature valid but signing key does not match trusted public key")
	}
	return nil
}

// WriteKeypairFiles atomically writes private key PEM to path (0600) and public
// key line to path+".pub" (0644), tightening permissions on replacement and
// preserving any pre-existing keypair if writing fails.
func WriteKeypairFiles(path string, priv *HybridPrivateKey) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("pqc: mkdir %s: %w", dir, err)
	}
	privTmp, err := os.CreateTemp(dir, ".pqc-priv-*")
	if err != nil {
		return fmt.Errorf("pqc: create private key temp: %w", err)
	}
	privTmpName := privTmp.Name()
	if err := privTmp.Chmod(0o600); err != nil {
		_ = privTmp.Close()
		_ = os.Remove(privTmpName)
		return fmt.Errorf("pqc: chmod private key temp: %w", err)
	}
	if _, err := privTmp.Write(priv.MarshalPEM()); err != nil {
		_ = privTmp.Close()
		_ = os.Remove(privTmpName)
		return fmt.Errorf("pqc: write private key: %w", err)
	}
	if err := privTmp.Sync(); err != nil {
		_ = privTmp.Close()
		_ = os.Remove(privTmpName)
		return fmt.Errorf("pqc: sync private key: %w", err)
	}
	if err := privTmp.Close(); err != nil {
		_ = os.Remove(privTmpName)
		return fmt.Errorf("pqc: close private key: %w", err)
	}

	pubTmp, err := os.CreateTemp(dir, ".pqc-pub-*")
	if err != nil {
		_ = os.Remove(privTmpName)
		return fmt.Errorf("pqc: create public key temp: %w", err)
	}
	pubTmpName := pubTmp.Name()
	if err := pubTmp.Chmod(0o644); err != nil {
		_ = pubTmp.Close()
		_ = os.Remove(pubTmpName)
		_ = os.Remove(privTmpName)
		return fmt.Errorf("pqc: chmod public key temp: %w", err)
	}
	if _, err := pubTmp.Write(priv.Public().MarshalAuthorized()); err != nil {
		_ = pubTmp.Close()
		_ = os.Remove(pubTmpName)
		_ = os.Remove(privTmpName)
		return fmt.Errorf("pqc: write public key: %w", err)
	}
	if err := pubTmp.Sync(); err != nil {
		_ = pubTmp.Close()
		_ = os.Remove(pubTmpName)
		_ = os.Remove(privTmpName)
		return fmt.Errorf("pqc: sync public key: %w", err)
	}
	if err := pubTmp.Close(); err != nil {
		_ = os.Remove(pubTmpName)
		_ = os.Remove(privTmpName)
		return fmt.Errorf("pqc: close public key: %w", err)
	}

	// Install the private key BEFORE the public key so a failure or crash cannot
	// leave a new public key paired with an older private key.
	if err := os.Rename(privTmpName, path); err != nil {
		_ = os.Remove(pubTmpName)
		_ = os.Remove(privTmpName)
		return fmt.Errorf("pqc: install private key: %w", err)
	}
	if err := os.Rename(pubTmpName, path+".pub"); err != nil {
		_ = os.Remove(pubTmpName)
		return fmt.Errorf("pqc: install public key: %w", err)
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// NewTLSConfig returns a TLS 1.3 configuration prioritizing NIST FIPS 203
// hybrid post-quantum key exchange (X25519MLKEM768) with safe classical fallbacks.
func NewTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{
			tls.X25519MLKEM768,
			tls.X25519,
			tls.CurveP256,
		},
	}
}

// NewHTTPTransport returns a fresh *http.Transport hardened with Post-Quantum
// TLS 1.3 (X25519MLKEM768).
func NewHTTPTransport() *http.Transport {
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		tr := base.Clone()
		tr.TLSClientConfig = NewTLSConfig()
		tr.TLSHandshakeTimeout = 10 * time.Second
		return tr
	}
	return &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		TLSClientConfig:     NewTLSConfig(),
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
	}
}

// NewHTTPRoundTripper returns a PQC-hardened transport when http.DefaultTransport
// is the standard *http.Transport, and preserves custom RoundTripper overrides
// installed by callers or test harnesses.
func NewHTTPRoundTripper() http.RoundTripper {
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		tr := base.Clone()
		tr.TLSClientConfig = NewTLSConfig()
		tr.TLSHandshakeTimeout = 10 * time.Second
		return tr
	}
	if http.DefaultTransport != nil {
		return http.DefaultTransport
	}
	return NewHTTPTransport()
}
