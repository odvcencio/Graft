package repo

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/odvcencio/graft/pkg/pqc"
	"golang.org/x/crypto/ssh"
)

const commitSignaturePrefix = "sshsig-v1"

// GeneratePQCSigningKey creates a NIST FIPS 204 hybrid Ed25519 + ML-DSA-65
// signing keypair. The private key is written to path (0600) and the single-line
// authorized public key to path+".pub" (0644).
func GeneratePQCSigningKey(path string) (*pqc.HybridPublicKey, error) {
	priv, pub, err := pqc.GenerateHybridKeypair()
	if err != nil {
		return nil, err
	}
	if err := pqc.WriteKeypairFiles(path, priv); err != nil {
		return nil, err
	}
	return pub, nil
}

// NewPQCSigner loads a Graft PQC hybrid private key from keyPath and returns a CommitSigner.
func NewPQCSigner(keyPath string) (CommitSigner, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read pqc signing key %q: %w", keyPath, err)
	}
	priv, err := pqc.ParsePrivateKeyPEM(raw)
	if err != nil {
		return nil, fmt.Errorf("parse pqc signing key %q: %w", keyPath, err)
	}
	return func(payload []byte) (string, error) {
		return priv.Sign(payload)
	}, nil
}

// NewSigner auto-detects whether keyPath contains a Graft PQC hybrid private
// key (FIPS 204 ML-DSA-65 + Ed25519) or an OpenSSH private key.
func NewSigner(keyPath string) (CommitSigner, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read signing key %q: %w", keyPath, err)
	}
	if pqc.IsPQCPrivateKeyPEM(raw) {
		priv, err := pqc.ParsePrivateKeyPEM(raw)
		if err != nil {
			return nil, fmt.Errorf("parse pqc signing key %q: %w", keyPath, err)
		}
		return func(payload []byte) (string, error) {
			return priv.Sign(payload)
		}, nil
	}
	return NewSSHSigner(keyPath)
}

// GenerateSigningKey creates an Ed25519 SSH keypair.
// The private key is written to path (mode 0600) and the public key to
// path + ".pub" (mode 0644).
func GenerateSigningKey(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create signing key directory: %w", err)
	}

	pubKey, privKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("generate ed25519 key: %w", err)
	}

	// Marshal the private key into OpenSSH PEM format.
	pemBlock, err := ssh.MarshalPrivateKey(privKey, "")
	if err != nil {
		return fmt.Errorf("marshal private key: %w", err)
	}
	privPEM := pem.EncodeToMemory(pemBlock)

	// Marshal the public key into authorized_keys format.
	sshPub, err := ssh.NewPublicKey(pubKey)
	if err != nil {
		return fmt.Errorf("create ssh public key: %w", err)
	}
	pubData := ssh.MarshalAuthorizedKey(sshPub)

	// Write both files atomically via temp files so forced rotation tightens
	// permissions to 0600 and never deletes a pre-existing key on partial failure.
	privTmp, err := os.CreateTemp(dir, ".ssh-priv-*")
	if err != nil {
		return fmt.Errorf("create private key temp: %w", err)
	}
	privTmpName := privTmp.Name()
	if err := privTmp.Chmod(0o600); err != nil {
		_ = privTmp.Close()
		_ = os.Remove(privTmpName)
		return fmt.Errorf("chmod private key temp: %w", err)
	}
	if _, err := privTmp.Write(privPEM); err != nil {
		_ = privTmp.Close()
		_ = os.Remove(privTmpName)
		return fmt.Errorf("write private key: %w", err)
	}
	if err := privTmp.Sync(); err != nil {
		_ = privTmp.Close()
		_ = os.Remove(privTmpName)
		return fmt.Errorf("sync private key: %w", err)
	}
	if err := privTmp.Close(); err != nil {
		_ = os.Remove(privTmpName)
		return fmt.Errorf("close private key: %w", err)
	}

	pubTmp, err := os.CreateTemp(dir, ".ssh-pub-*")
	if err != nil {
		_ = os.Remove(privTmpName)
		return fmt.Errorf("create public key temp: %w", err)
	}
	pubTmpName := pubTmp.Name()
	if err := pubTmp.Chmod(0o644); err != nil {
		_ = pubTmp.Close()
		_ = os.Remove(pubTmpName)
		_ = os.Remove(privTmpName)
		return fmt.Errorf("chmod public key temp: %w", err)
	}
	if _, err := pubTmp.Write(pubData); err != nil {
		_ = pubTmp.Close()
		_ = os.Remove(pubTmpName)
		_ = os.Remove(privTmpName)
		return fmt.Errorf("write public key: %w", err)
	}
	if err := pubTmp.Sync(); err != nil {
		_ = pubTmp.Close()
		_ = os.Remove(pubTmpName)
		_ = os.Remove(privTmpName)
		return fmt.Errorf("sync public key: %w", err)
	}
	if err := pubTmp.Close(); err != nil {
		_ = os.Remove(pubTmpName)
		_ = os.Remove(privTmpName)
		return fmt.Errorf("close public key: %w", err)
	}

	// Install the private key BEFORE the public key so a crash or failure never
	// exposes a newly published public key alongside a stale private key.
	if err := os.Rename(privTmpName, path); err != nil {
		_ = os.Remove(pubTmpName)
		_ = os.Remove(privTmpName)
		return fmt.Errorf("install private key: %w", err)
	}
	if err := os.Rename(pubTmpName, path+".pub"); err != nil {
		_ = os.Remove(pubTmpName)
		return fmt.Errorf("install public key: %w", err)
	}
	_ = fsyncParentDir(path)

	return nil
}

// NewSSHSigner loads an SSH private key from keyPath and returns a CommitSigner
// that signs payloads using the key.
func NewSSHSigner(keyPath string) (CommitSigner, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read signing key %q: %w", keyPath, err)
	}
	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("parse signing key %q: %w", keyPath, err)
	}

	pub := signer.PublicKey()
	pubB64 := base64.StdEncoding.EncodeToString(pub.Marshal())

	commitSigner := func(payload []byte) (string, error) {
		sig, err := signer.Sign(rand.Reader, payload)
		if err != nil {
			return "", err
		}
		sigB64 := base64.StdEncoding.EncodeToString(sig.Blob)
		return fmt.Sprintf("%s:%s:%s:%s", commitSignaturePrefix, sig.Format, pubB64, sigB64), nil
	}
	return commitSigner, nil
}

// VerifySSHSignature verifies a commit signature produced by NewSSHSigner.
// payload is the original signed data, signature is the encoded string
// (format: "sshsig-v1:<algo>:<pubkey-b64>:<sig-b64>"), and pubKeyData is
// the authorized_keys-format public key bytes.
func VerifySSHSignature(payload []byte, signature string, pubKeyData []byte) error {
	parts := strings.SplitN(signature, ":", 4)
	if len(parts) != 4 {
		return fmt.Errorf("invalid signature format: expected 4 colon-separated parts")
	}
	if parts[0] != commitSignaturePrefix {
		return fmt.Errorf("invalid signature prefix: %q", parts[0])
	}

	sigFormat := parts[1]
	sigBytes, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil {
		return fmt.Errorf("decode signature blob: %w", err)
	}

	// Parse the public key from authorized_keys data.
	pub, _, _, _, err := ssh.ParseAuthorizedKey(pubKeyData)
	if err != nil {
		return fmt.Errorf("parse public key: %w", err)
	}

	sshSig := &ssh.Signature{
		Format: sigFormat,
		Blob:   sigBytes,
	}
	if err := pub.Verify(payload, sshSig); err != nil {
		return fmt.Errorf("signature verification failed: %w", err)
	}
	return nil
}
