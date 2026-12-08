package repo

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/pqc"
	"golang.org/x/crypto/ssh"
)

// VerificationResult holds the result of verifying a single commit's signature.
type VerificationResult struct {
	CommitHash       object.Hash
	Valid            bool
	QuantumResistant bool   // true when verified with pqcsig-v1 (FIPS 204 ML-DSA-65 + Ed25519)
	SignerKey        string // public key fingerprint or identifier
	Algorithm        string // signature algorithm (e.g., "hybrid-ed25519-mldsa65", "ssh-ed25519")
	Error            string // error message if verification failed
	Unsigned         bool   // true if commit has no signature
}

// TagVerificationResult holds the result of verifying a tag signature.
type TagVerificationResult struct {
	TagName          string
	TagHash          object.Hash
	TargetHash       object.Hash
	Valid            bool
	QuantumResistant bool
	SignerKey        string
	Algorithm        string
	Error            string
	Unsigned         bool
}

// VerifyCommitSignature verifies a single commit's signature. It reads the
// commit, checks if it has a Signature field. If no signature, the result
// has Unsigned=true. If signed, it extracts the public key from the signature
// string (sshsig-v1:<algo>:<pubkey-b64>:<sig-b64>), rebuilds the signing
// payload, and verifies.
func (r *Repo) VerifyCommitSignature(commitHash object.Hash) (*VerificationResult, error) {
	commit, err := r.Store.ReadCommit(commitHash)
	if err != nil {
		return nil, fmt.Errorf("verify: read commit %s: %w", commitHash, err)
	}

	result := &VerificationResult{CommitHash: commitHash}

	if commit.Signature == "" {
		result.Unsigned = true
		return result, nil
	}

	if pqc.IsPQCSignature(commit.Signature) {
		result.Algorithm = pqc.HybridAlgorithm
		payload := object.CommitSigningPayload(commit)
		pub, err := pqc.Verify(payload, commit.Signature)
		if err != nil {
			result.Error = fmt.Sprintf("verification failed: %v", err)
			return result, nil
		}
		result.Valid = true
		result.QuantumResistant = true
		result.SignerKey = pub.Fingerprint()
		return result, nil
	}

	// Parse signature: sshsig-v1:<algo>:<pubkey-b64>:<sig-b64>
	parts := strings.SplitN(commit.Signature, ":", 4)
	if len(parts) != 4 {
		result.Error = "invalid signature format: expected 4 colon-separated parts"
		return result, nil
	}
	if parts[0] != commitSignaturePrefix {
		result.Error = fmt.Sprintf("invalid signature prefix: %q", parts[0])
		return result, nil
	}

	algo := parts[1]
	pubKeyB64 := parts[2]
	result.Algorithm = algo

	// Decode public key from base64 (raw SSH marshal format).
	pubKeyBytes, err := base64.StdEncoding.DecodeString(pubKeyB64)
	if err != nil {
		result.Error = fmt.Sprintf("decode public key: %v", err)
		return result, nil
	}

	// Parse raw SSH public key bytes.
	pubKey, err := ssh.ParsePublicKey(pubKeyBytes)
	if err != nil {
		result.Error = fmt.Sprintf("parse public key: %v", err)
		return result, nil
	}

	// Convert to authorized_keys format for VerifySSHSignature.
	authKeyData := ssh.MarshalAuthorizedKey(pubKey)

	// Compute the signing payload.
	payload := object.CommitSigningPayload(commit)

	// Verify using existing VerifySSHSignature.
	if err := VerifySSHSignature(payload, commit.Signature, authKeyData); err != nil {
		result.Error = fmt.Sprintf("verification failed: %v", err)
		return result, nil
	}

	result.Valid = true
	result.SignerKey = ssh.FingerprintSHA256(pubKey)
	return result, nil
}

// VerifyTagSignature verifies a native Graft annotated tag signature.
func (r *Repo) VerifyTagSignature(name string) (*TagVerificationResult, error) {
	return r.verifyTagSignature(name, nil, false)
}

// VerifyTagAgainstAllowedSigners verifies a tag signature and requires the
// signing key to match one of the allowed signers.
func (r *Repo) VerifyTagAgainstAllowedSigners(name string, signers map[string][]byte) (*TagVerificationResult, error) {
	return r.verifyTagSignature(name, signers, true)
}

func (r *Repo) verifyTagSignature(name string, signers map[string][]byte, requireAllowedSigner bool) (*TagVerificationResult, error) {
	tagHash, err := r.ResolveTag(name)
	if err != nil {
		return nil, err
	}
	result := &TagVerificationResult{
		TagName: name,
		TagHash: tagHash,
	}

	objType, data, err := r.Store.Read(tagHash)
	if err != nil {
		return nil, fmt.Errorf("verify tag: read tag %s: %w", tagHash, err)
	}
	if objType != object.TypeTag {
		result.TargetHash = tagHash
		result.Unsigned = true
		return result, nil
	}

	tag, err := object.UnmarshalTag(data)
	if err != nil {
		return nil, fmt.Errorf("verify tag: parse tag %s: %w", tagHash, err)
	}
	result.TargetHash = tag.TargetHash

	signature := object.TagSignature(tag.Data)
	if signature == "" {
		result.Unsigned = true
		return result, nil
	}

	// Authenticate signed tag headers before trusting outer TargetHash or ref name.
	if err := validateSignedTagHeaders(object.TagSigningPayload(tag.Data), name, tag.TargetHash, r.Store); err != nil {
		result.Error = err.Error()
		return result, nil
	}

	if pqc.IsPQCSignature(signature) {
		result.Algorithm = pqc.HybridAlgorithm
		payload := object.TagSigningPayload(tag.Data)
		pub, err := pqc.Verify(payload, signature)
		if err != nil {
			result.Error = fmt.Sprintf("verification failed: %v", err)
			return result, nil
		}
		if requireAllowedSigner {
			allowed, signerName := signatureAllowedPQC(pub, signers)
			if !allowed {
				result.Error = "signature valid but key not in allowed signers"
				result.SignerKey = pub.Fingerprint()
				return result, nil
			}
			result.SignerKey = signerName
		} else {
			result.SignerKey = pub.Fingerprint()
		}
		result.Valid = true
		result.QuantumResistant = true
		return result, nil
	}

	parts := strings.SplitN(signature, ":", 4)
	if len(parts) != 4 {
		result.Error = "invalid signature format: expected 4 colon-separated parts"
		return result, nil
	}
	if parts[0] != commitSignaturePrefix {
		result.Error = fmt.Sprintf("invalid signature prefix: %q", parts[0])
		return result, nil
	}

	algo := parts[1]
	pubKeyB64 := parts[2]
	result.Algorithm = algo

	pubKeyBytes, err := base64.StdEncoding.DecodeString(pubKeyB64)
	if err != nil {
		result.Error = fmt.Sprintf("decode public key: %v", err)
		return result, nil
	}
	pubKey, err := ssh.ParsePublicKey(pubKeyBytes)
	if err != nil {
		result.Error = fmt.Sprintf("parse public key: %v", err)
		return result, nil
	}

	authKeyData := ssh.MarshalAuthorizedKey(pubKey)
	payload := object.TagSigningPayload(tag.Data)
	if err := VerifySSHSignature(payload, signature, authKeyData); err != nil {
		result.Error = fmt.Sprintf("verification failed: %v", err)
		return result, nil
	}

	if requireAllowedSigner {
		allowed, signerName := signatureAllowed(authKeyData, signers)
		if !allowed {
			result.Error = "signature valid but key not in allowed signers"
			result.SignerKey = ssh.FingerprintSHA256(pubKey)
			return result, nil
		}
		result.SignerKey = signerName
	} else {
		result.SignerKey = ssh.FingerprintSHA256(pubKey)
	}
	result.Valid = true
	return result, nil
}

// WalkReachableCommits walks commits reachable from head across all parents
// (BFS, newest-first). If limit > 0, at most limit commits are returned;
// limit <= 0 walks the full reachable DAG.
func (r *Repo) WalkReachableCommits(head object.Hash, limit int) ([]object.Hash, error) {
	hashes, _, err := r.WalkReachableCommitsDetailed(head, limit)
	return hashes, err
}

// WalkReachableCommitsDetailed walks commits reachable from head across all
// parents and also reports whether a shallow boundary truncated full ancestry.
func (r *Repo) WalkReachableCommitsDetailed(head object.Hash, limit int) ([]object.Hash, bool, error) {
	if head == "" {
		return nil, false, nil
	}
	shallowSet := make(map[object.Hash]bool)
	if data, err := os.ReadFile(filepath.Join(r.GraftDir, "shallow")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if h := strings.TrimSpace(line); h != "" {
				shallowSet[object.Hash(h)] = true
			}
		}
	}

	visited := make(map[object.Hash]bool)
	queue := []object.Hash{head}
	visited[head] = true
	var hashes []object.Hash
	shallowTruncated := false

	for len(queue) > 0 {
		if limit > 0 && len(hashes) >= limit {
			break
		}
		current := queue[0]
		queue = queue[1:]

		commit, err := r.Store.ReadCommit(current)
		if err != nil {
			return nil, false, fmt.Errorf("read commit %s: %w", current, err)
		}
		hashes = append(hashes, current)
		if shallowSet[current] {
			if len(commit.Parents) > 0 {
				shallowTruncated = true
			}
			continue
		}
		for _, parent := range commit.Parents {
			if parent == "" || visited[parent] {
				continue
			}
			visited[parent] = true
			queue = append(queue, parent)
		}
	}
	return hashes, shallowTruncated, nil
}

// VerifyBranchSignatures walks the current branch history across all parents
// (up to limit commits, or full history when limit <= 0) and verifies each
// signature.
func (r *Repo) VerifyBranchSignatures(limit int) ([]VerificationResult, error) {
	head, err := r.ResolveRef("HEAD")
	if err != nil {
		return nil, fmt.Errorf("verify branch: resolve HEAD: %w", err)
	}

	hashes, err := r.WalkReachableCommits(head, limit)
	if err != nil {
		return nil, fmt.Errorf("verify branch: %w", err)
	}

	results := make([]VerificationResult, 0, len(hashes))
	for _, current := range hashes {
		vr, err := r.VerifyCommitSignature(current)
		if err != nil {
			return nil, err
		}
		results = append(results, *vr)
	}

	return results, nil
}

// LoadAllowedSigners reads an allowed_signers file. The format is one entry
// per line: "<email> <key-type> <key-data>". Returns a map of email to the
// full authorized_keys line bytes (key-type + " " + key-data). Returns an
// empty map if the file doesn't exist.
func LoadAllowedSigners(path string) (map[string][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string][]byte), nil
		}
		return nil, fmt.Errorf("load allowed signers: %w", err)
	}
	defer f.Close()

	signers := make(map[string][]byte)
	scanner := bufio.NewScanner(f)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Format: <email> <key-type> <key-data>
		// We need at least 3 fields.
		fields := strings.SplitN(line, " ", 3)
		if len(fields) < 3 {
			return nil, fmt.Errorf("load allowed signers: line %d: expected '<email> <key-type> <key-data>'", lineNum)
		}

		email := fields[0]
		// Reject unparsed OpenSSH allowed_signers option tokens (such as
		// namespaces=..., valid-before=..., valid-after=..., cert-authority)
		// instead of silently discarding constraints during key matching.
		if !isSupportedAllowedSignerKeyType(fields[1]) {
			return nil, fmt.Errorf("load allowed signers: line %d: unsupported option or key type %q", lineNum, fields[1])
		}
		// The authorized_keys format is: <key-type> <key-data>
		// Preserve multiple keys per principal (newline-separated) so overlapping
		// key rotation works without newer lines clobbering older keys.
		authKeysLine := fields[1] + " " + fields[2]
		if existing, ok := signers[email]; ok && len(existing) > 0 {
			signers[email] = append(append(existing, '\n'), []byte(authKeysLine)...)
		} else {
			signers[email] = []byte(authKeysLine)
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("load allowed signers: read: %w", err)
	}

	return signers, nil
}

// VerifyCommitAgainstAllowedSigners verifies the commit's signature matches
// one of the allowed signers. It extracts the public key from the signature,
// compares against each allowed signer's key.
func VerifyCommitAgainstAllowedSigners(commit *object.CommitObj, signers map[string][]byte) (*VerificationResult, error) {
	result := &VerificationResult{}

	if commit.Signature == "" {
		result.Unsigned = true
		return result, nil
	}

	if pqc.IsPQCSignature(commit.Signature) {
		result.Algorithm = pqc.HybridAlgorithm
		payload := object.CommitSigningPayload(commit)
		pub, err := pqc.Verify(payload, commit.Signature)
		if err != nil {
			result.Error = fmt.Sprintf("verification failed: %v", err)
			return result, nil
		}
		allowed, signerName := signatureAllowedPQC(pub, signers)
		if allowed {
			result.Valid = true
			result.QuantumResistant = true
			result.SignerKey = signerName
			return result, nil
		}
		result.Error = "signature valid but key not in allowed signers"
		result.SignerKey = pub.Fingerprint()
		return result, nil
	}

	// Parse signature.
	parts := strings.SplitN(commit.Signature, ":", 4)
	if len(parts) != 4 {
		result.Error = "invalid signature format: expected 4 colon-separated parts"
		return result, nil
	}
	if parts[0] != commitSignaturePrefix {
		result.Error = fmt.Sprintf("invalid signature prefix: %q", parts[0])
		return result, nil
	}

	algo := parts[1]
	pubKeyB64 := parts[2]
	result.Algorithm = algo

	// Decode the public key embedded in the signature.
	pubKeyBytes, err := base64.StdEncoding.DecodeString(pubKeyB64)
	if err != nil {
		result.Error = fmt.Sprintf("decode public key: %v", err)
		return result, nil
	}

	sigPubKey, err := ssh.ParsePublicKey(pubKeyBytes)
	if err != nil {
		result.Error = fmt.Sprintf("parse public key: %v", err)
		return result, nil
	}

	// Compute signing payload.
	payload := object.CommitSigningPayload(commit)

	// First verify the signature is internally consistent.
	sigPubKeyAuth := ssh.MarshalAuthorizedKey(sigPubKey)
	if err := VerifySSHSignature(payload, commit.Signature, sigPubKeyAuth); err != nil {
		result.Error = fmt.Sprintf("verification failed: %v", err)
		return result, nil
	}

	allowed, signerName := signatureAllowed(sigPubKeyAuth, signers)
	if allowed {
		result.Valid = true
		result.SignerKey = signerName
		return result, nil
	}

	result.Error = "signature valid but key not in allowed signers"
	result.SignerKey = ssh.FingerprintSHA256(sigPubKey)
	return result, nil
}

func signatureAllowedPQC(pub *pqc.HybridPublicKey, signers map[string][]byte) (bool, string) {
	if pub == nil {
		return false, ""
	}
	for email, authKeyBlock := range signers {
		for _, line := range strings.Split(string(authKeyBlock), "\n") {
			authKeyLine := []byte(strings.TrimSpace(line))
			if len(authKeyLine) == 0 || !pqc.IsAuthorizedPQCKey(authKeyLine) {
				continue
			}
			allowedPub, err := pqc.ParsePublicKeyAuthorized(authKeyLine)
			if err != nil {
				continue
			}
			if pub.Equal(allowedPub) {
				return true, email
			}
		}
	}
	return false, ""
}

func signatureAllowed(pubKeyData []byte, signers map[string][]byte) (bool, string) {
	pub, _, _, _, err := ssh.ParseAuthorizedKey(pubKeyData)
	if err != nil {
		return false, ""
	}
	pubMarshaled := pub.Marshal()
	for email, authKeyBlock := range signers {
		for _, line := range strings.Split(string(authKeyBlock), "\n") {
			authKeyLine := []byte(strings.TrimSpace(line))
			if len(authKeyLine) == 0 {
				continue
			}
			allowedPub, _, _, _, err := ssh.ParseAuthorizedKey(authKeyLine)
			if err != nil {
				continue
			}
			if string(allowedPub.Marshal()) == string(pubMarshaled) {
				return true, email
			}
		}
	}
	return false, ""
}

// validateSignedTagHeaders parses the signed header section of an annotated tag
// payload, rejects duplicate or inconsistent fields, and requires the signed
// object hash, tag name, and object type to match the verified target and ref.
func validateSignedTagHeaders(payload []byte, expectedTagName string, expectedTarget object.Hash, store *object.Store) error {
	headerBytes := payload
	if idx := bytes.Index(payload, []byte("\n\n")); idx >= 0 {
		headerBytes = payload[:idx]
	}
	var (
		signedObject string
		signedType   string
		signedTag    string
	)
	for _, line := range strings.Split(string(headerBytes), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		key, val, ok := strings.Cut(line, " ")
		if !ok {
			return fmt.Errorf("malformed signed tag header line %q", line)
		}
		val = strings.TrimSpace(val)
		switch key {
		case "object":
			if signedObject != "" {
				return fmt.Errorf("duplicate signed tag 'object' header")
			}
			signedObject = val
		case "type":
			if signedType != "" {
				return fmt.Errorf("duplicate signed tag 'type' header")
			}
			signedType = val
		case "tag":
			if signedTag != "" {
				return fmt.Errorf("duplicate signed tag 'tag' header")
			}
			signedTag = val
		}
	}
	if signedObject == "" {
		return fmt.Errorf("signed tag payload missing 'object' header")
	}
	if object.Hash(signedObject) != expectedTarget {
		return fmt.Errorf("signed tag target %s does not match tag object target %s", signedObject, expectedTarget)
	}
	if signedTag == "" {
		return fmt.Errorf("signed tag payload missing 'tag' header")
	}
	if expectedTagName != "" && signedTag != expectedTagName {
		return fmt.Errorf("signed tag name %q does not match requested tag %q", signedTag, expectedTagName)
	}
	if signedType != "" && store != nil {
		if actualType, _, err := store.Read(expectedTarget); err == nil && string(actualType) != signedType {
			return fmt.Errorf("signed tag type %q does not match target object type %q", signedType, actualType)
		}
	}
	return nil
}

func isSupportedAllowedSignerKeyType(token string) bool {
	if pqc.IsAuthorizedPQCKey([]byte(token + " x")) {
		return true
	}
	switch {
	case token == "ssh-ed25519",
		token == "ssh-rsa",
		token == "ssh-dss",
		strings.HasPrefix(token, "ecdsa-sha2-"),
		strings.HasPrefix(token, "sk-ssh-ed25519@"),
		strings.HasPrefix(token, "sk-ecdsa-sha2-"),
		strings.HasPrefix(token, "pqc-"),
		strings.HasPrefix(token, "ml-dsa-"):
		return true
	default:
		return false
	}
}
