package hub

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// officialKeys are the public keys allowed to sign the official catalog,
// as "ed25519:<base64>". More than one may be listed during a rotation: a
// new key is added in one release, catalogs are signed with it, and the old
// key is removed in a later release. Removing a key from this list is also
// how a compromised key is revoked.
//
// The matching private keys never enter this repository; they live in the
// release signing environment.
var officialKeys = []string{
	"ed25519:58L45N+awquyYARLbspoaRnPmSi9KdnXAB9L7tVYijc=", // 738664f56b357e57, created 2026-12-02
}

// TrustedKeysEnv names a file of additional trusted keys, one per line,
// for a private catalog run by an organization for its own machines.
const TrustedKeysEnv = "NEXUSRUN_HUB_TRUSTED_KEYS"

// signedPrefix separates catalog signatures from any other use of a key.
const signedPrefix = "nexusrun-hub-catalog-v1\x00"

// Signature is the detached signature document (catalog.v1.json.sig).
type Signature struct {
	Signatures []KeySignature `json:"signatures"`
}

// KeySignature is one key's signature over the catalog bytes.
type KeySignature struct {
	KeyID     string `json:"keyId"`
	Algorithm string `json:"algorithm"`
	Value     string `json:"signature"`
}

// KeyID is the first 16 hex characters of the SHA-256 of the public key.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// EncodePublicKey formats a key the way officialKeys lists it.
func EncodePublicKey(pub ed25519.PublicKey) string {
	return "ed25519:" + base64.StdEncoding.EncodeToString(pub)
}

// ParsePublicKey reads "ed25519:<base64>".
func ParsePublicKey(s string) (ed25519.PublicKey, error) {
	b64, ok := strings.CutPrefix(strings.TrimSpace(s), "ed25519:")
	if !ok {
		return nil, errors.New("public key must start with ed25519:")
	}
	b, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("malformed ed25519 public key")
	}
	return ed25519.PublicKey(b), nil
}

// Sign returns a signature document for catalog bytes.
func Sign(priv ed25519.PrivateKey, catalog []byte) ([]byte, error) {
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("not an ed25519 key")
	}
	sig := ed25519.Sign(priv, append([]byte(signedPrefix), catalog...))
	doc := Signature{Signatures: []KeySignature{{
		KeyID: KeyID(pub), Algorithm: "ed25519", Value: base64.StdEncoding.EncodeToString(sig),
	}}}
	return json.MarshalIndent(doc, "", "  ")
}

// TrustedKeys returns the keys this binary trusts: the official ones plus
// any named by TrustedKeysEnv.
func TrustedKeys() (map[string]ed25519.PublicKey, error) {
	keys := map[string]ed25519.PublicKey{}
	for _, s := range officialKeys {
		k, err := ParsePublicKey(s)
		if err != nil {
			return nil, fmt.Errorf("built-in catalog key: %w", err)
		}
		keys[KeyID(k)] = k
	}
	if path := os.Getenv(TrustedKeysEnv); path != "" {
		f, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", TrustedKeysEnv, err)
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			k, err := ParsePublicKey(line)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", TrustedKeysEnv, err)
			}
			keys[KeyID(k)] = k
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

// ErrNoTrustedKeys means this build cannot verify any catalog.
var ErrNoTrustedKeys = errors.New("this build of NexusRun has no catalog signing key configured, so it cannot verify a Hub catalog")

// Verify checks that at least one signature in sigDoc is a valid signature
// over catalog by a trusted key, and returns that key's id.
func Verify(catalog, sigDoc []byte, keys map[string]ed25519.PublicKey) (string, error) {
	if len(keys) == 0 {
		return "", ErrNoTrustedKeys
	}
	var doc Signature
	dec := json.NewDecoder(bytes.NewReader(sigDoc))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return "", fmt.Errorf("catalog signature is malformed: %w", err)
	}
	msg := append([]byte(signedPrefix), catalog...)
	unknown := 0
	for _, s := range doc.Signatures {
		k, ok := keys[s.KeyID]
		if !ok || s.Algorithm != "ed25519" {
			unknown++
			continue
		}
		sig, err := base64.StdEncoding.DecodeString(s.Value)
		if err != nil || len(sig) != ed25519.SignatureSize {
			continue
		}
		if ed25519.Verify(k, msg, sig) {
			return s.KeyID, nil
		}
	}
	if unknown == len(doc.Signatures) {
		return "", errors.New("the catalog is not signed by a key this build trusts")
	}
	return "", errors.New("the catalog signature does not match its contents; it may have been altered")
}
