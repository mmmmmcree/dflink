package crypto

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	keyFileName        = "identity.key"
	certFileName       = "identity.crt"
	pairAlphabet       = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // unambiguous characters
	pairKDFSIterations = 100000
)

// Identity holds a node's persistent Ed25519 keypair and self-signed TLS certificate.
type Identity struct {
	NodeID      string
	PublicKey   ed25519.PublicKey
	PrivateKey  ed25519.PrivateKey
	CertPEM     []byte
	KeyPEM      []byte
	TLSCert     tls.Certificate
	Fingerprint string // lowercase hex SHA-256 of leaf cert DER
}

// PublicKeyBase64 returns the standard base64 encoding of the Ed25519 public key.
func (id *Identity) PublicKeyBase64() string {
	return base64.StdEncoding.EncodeToString(id.PublicKey)
}

// NodeIDFromPubKey computes the canonical 16-hex-char NodeID from an Ed25519 public key.
func NodeIDFromPubKey(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// CertFingerprint returns the lowercase hex SHA-256 fingerprint of raw DER certificate bytes.
func CertFingerprint(rawCert []byte) string {
	sum := sha256.Sum256(rawCert)
	return hex.EncodeToString(sum[:])
}

// LoadOrCreateIdentity loads identity.key/identity.crt from dir, creating a new Ed25519 identity if absent.
func LoadOrCreateIdentity(dir string) (*Identity, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", dir, err)
	}
	keyPath := filepath.Join(dir, keyFileName)
	certPath := filepath.Join(dir, certFileName)

	keyPEM, kErr := os.ReadFile(keyPath)
	certPEM, cErr := os.ReadFile(certPath)
	if kErr == nil && cErr == nil {
		return parseIdentity(keyPEM, certPEM)
	}
	if (kErr == nil) != (cErr == nil) {
		return nil, fmt.Errorf("incomplete identity in %s (keyErr=%v, certErr=%v)", dir, kErr, cErr)
	}
	if !errors.Is(kErr, os.ErrNotExist) || !errors.Is(cErr, os.ErrNotExist) {
		return nil, fmt.Errorf("read identity failed (keyErr=%v, certErr=%v)", kErr, cErr)
	}

	id, err := GenerateIdentity()
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(keyPath, id.KeyPEM, 0o600); err != nil {
		return nil, fmt.Errorf("write %s: %w", keyPath, err)
	}
	if err := writeFileAtomic(certPath, id.CertPEM, 0o644); err != nil {
		return nil, fmt.Errorf("write %s: %w", certPath, err)
	}
	return id, nil
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-id-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	_ = tmp.Chmod(mode)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// GenerateIdentity creates a fresh in-memory Ed25519 identity with a 20-year self-signed X.509 cert.
func GenerateIdentity() (*Identity, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ed25519 key: %w", err)
	}
	nodeID := NodeIDFromPubKey(pub)

	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, fmt.Errorf("generate serial: %w", err)
	}

	now := time.Now().Add(-24 * time.Hour)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   nodeID,
			Organization: []string{"dflink"},
		},
		NotBefore:             now,
		NotAfter:              now.Add(20 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return nil, fmt.Errorf("create certificate: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("marshal private key: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return parseIdentity(keyPEM, certPEM)
}

func parseIdentity(keyPEM, certPEM []byte) (*Identity, error) {
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse tls keypair: %w", err)
	}
	priv, ok := tlsCert.PrivateKey.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("expected ed25519 private key, got %T", tlsCert.PrivateKey)
	}
	if len(tlsCert.Certificate) == 0 {
		return nil, errors.New("empty certificate chain")
	}
	pub := priv.Public().(ed25519.PublicKey)
	rawCert := tlsCert.Certificate[0]
	return &Identity{
		NodeID:      NodeIDFromPubKey(pub),
		PublicKey:   pub,
		PrivateKey:  priv,
		CertPEM:     certPEM,
		KeyPEM:      keyPEM,
		TLSCert:     tlsCert,
		Fingerprint: CertFingerprint(rawCert),
	}, nil
}

// Sign creates an Ed25519 signature.
func Sign(priv ed25519.PrivateKey, msg []byte) []byte {
	return ed25519.Sign(priv, msg)
}

// Verify checks an Ed25519 signature.
func Verify(pub ed25519.PublicKey, msg, sig []byte) bool {
	if len(pub) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(pub, msg, sig)
}

// ParsePublicKeyBase64 decodes a base64 Ed25519 public key.
func ParsePublicKeyBase64(b64 string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, err
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid ed25519 public key length %d", len(raw))
	}
	return ed25519.PublicKey(raw), nil
}

// ExtractEd25519PubKey parses a raw DER certificate, verifies its self-signature,
// and returns its Ed25519 public key and lowercase SHA-256 fingerprint.
func ExtractEd25519PubKey(rawCert []byte) (ed25519.PublicKey, string, error) {
	cert, err := x509.ParseCertificate(rawCert)
	if err != nil {
		return nil, "", fmt.Errorf("parse cert: %w", err)
	}
	now := time.Now()
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return nil, "", errors.New("certificate expired or not yet valid")
	}
	pub, ok := cert.PublicKey.(ed25519.PublicKey)
	if !ok {
		return nil, "", fmt.Errorf("expected ed25519 cert public key, got %T", cert.PublicKey)
	}
	if err := cert.CheckSignatureFrom(cert); err != nil {
		return nil, "", fmt.Errorf("invalid cert self-signature: %w", err)
	}
	return pub, CertFingerprint(rawCert), nil
}

// GeneratePairToken returns a human-friendly XXXX-XXXX-XXXX one-time pairing token (60-bit entropy).
func GeneratePairToken() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	chars := make([]byte, 12)
	for i := range chars {
		chars[i] = pairAlphabet[int(b[i])%len(pairAlphabet)]
	}
	return string(chars[:4]) + "-" + string(chars[4:8]) + "-" + string(chars[8:12])
}

// NormalizePairToken uppercases and strips whitespace/dashes for canonical HMAC calculation.
func NormalizePairToken(token string) string {
	s := strings.ToUpper(strings.TrimSpace(token))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, " ", "")
	return s
}

// DerivePairKey stretches the pairing token with salt using iterated SHA-256 (100,000 rounds)
// to dramatically raise the cost of offline brute-force guessing.
func DerivePairKey(token string, salt []byte) []byte {
	norm := []byte(NormalizePairToken(token))
	h := sha256.New()
	var sum [sha256.Size]byte
	h.Write([]byte("dflink-pair-kdf-v2"))
	h.Write([]byte{0})
	h.Write(norm)
	h.Write([]byte{0})
	h.Write(salt)
	copy(sum[:], h.Sum(nil))
	for i := 1; i < pairKDFSIterations; i++ {
		h.Reset()
		h.Write(sum[:])
		h.Write(norm)
		h.Write(salt)
		copy(sum[:], h.Sum(nil))
	}
	out := make([]byte, sha256.Size)
	copy(out, sum[:])
	return out
}

// ComputePairMAC derives an HMAC-SHA256 using a stretched key bound to the pairing token,
// TLS EKM channel binding, and both peer certificate fingerprints.
func ComputePairMAC(token, label string, ekm []byte, masterFP, slaveFP string) []byte {
	key := DerivePairKey(token, ekm)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(label))
	mac.Write([]byte{0})
	mac.Write(ekm)
	mac.Write([]byte{0})
	mac.Write([]byte(strings.ToLower(masterFP)))
	mac.Write([]byte{0})
	mac.Write([]byte(strings.ToLower(slaveFP)))
	return mac.Sum(nil)
}

// EqualMAC compares two MAC slices in constant time.
func EqualMAC(a, b []byte) bool {
	return hmac.Equal(a, b)
}

// ComputeHMAC returns HMAC-SHA256(key, data).
func ComputeHMAC(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}
