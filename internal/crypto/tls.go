package crypto

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
)

const PairEKMLabel = "dflink-pair-v1"

// MasterTLSConfig builds a TLS 1.3 client config presenting Master's Ed25519 certificate.
// If allowedFingerprints is non-nil, the slave cert fingerprint must match one of its entries.
// Pass nil only during pairing mode, where identity is verified via EKM-bound HMAC.
func MasterTLSConfig(id *Identity, allowedFingerprints map[string]struct{}) *tls.Config {
	var normalized map[string]struct{}
	if allowedFingerprints != nil {
		normalized = make(map[string]struct{}, len(allowedFingerprints))
		for fp := range allowedFingerprints {
			normalized[strings.ToLower(fp)] = struct{}{}
		}
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		Certificates:       []tls.Certificate{id.TLSCert},
		InsecureSkipVerify: true, // verified explicitly via VerifyPeerCertificate
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("peer presented no certificate")
			}
			_, fp, err := ExtractEd25519PubKey(rawCerts[0])
			if err != nil {
				return fmt.Errorf("invalid slave cert: %w", err)
			}
			if normalized != nil {
				if _, ok := normalized[strings.ToLower(fp)]; !ok {
					return fmt.Errorf("slave fingerprint %s not in trusted set", fp)
				}
			}
			return nil
		},
	}
}

// SlaveTLSConfig builds a TLS 1.3 server config requiring a valid self-signed Ed25519 client certificate.
// Trust authorization is performed right after the handshake so untrusted masters can only pair
// when a pairing window is explicitly open.
func SlaveTLSConfig(id *Identity) *tls.Config {
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		Certificates:           []tls.Certificate{id.TLSCert},
		ClientAuth:             tls.RequireAnyClientCert,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("client presented no certificate")
			}
			_, _, err := ExtractEd25519PubKey(rawCerts[0])
			if err != nil {
				return fmt.Errorf("invalid master cert: %w", err)
			}
			return nil
		},
	}
}

// PeerCertInfo extracts the Ed25519 public key, node ID, and fingerprint from an established TLS conn.
func PeerCertInfo(conn *tls.Conn) (pubKey string, nodeID string, fingerprint string, err error) {
	state := conn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return "", "", "", errors.New("no peer certificate")
	}
	raw := state.PeerCertificates[0].Raw
	pub, fp, err := ExtractEd25519PubKey(raw)
	if err != nil {
		return "", "", "", err
	}
	id := &Identity{PublicKey: pub}
	return id.PublicKeyBase64(), NodeIDFromPubKey(pub), fp, nil
}

// ExportPairChannelBinding exports 32 bytes of TLS 1.3 keying material for pairing MAC binding.
func ExportPairChannelBinding(conn *tls.Conn) ([]byte, error) {
	state := conn.ConnectionState()
	ekm, err := state.ExportKeyingMaterial(PairEKMLabel, nil, 32)
	if err != nil {
		return nil, fmt.Errorf("export keying material: %w", err)
	}
	return ekm, nil
}

// SetTCPNoDelay disables Nagle's algorithm when conn is a *net.TCPConn.
func SetTCPNoDelay(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
}
