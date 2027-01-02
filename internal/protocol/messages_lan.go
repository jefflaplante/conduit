package protocol

// LANInfo is gateway_info.lan: what a client needs to reach this gateway on
// the local network instead of through a tailnet, and to be sure that it is
// this gateway before it sends its token there (docs/rich-client.md, "Local
// network route").
type LANInfo struct {
	// IdentityKey is the gateway's Ed25519 public key, 64 hex digits. It
	// verifies the answer of POST /api/identity.
	IdentityKey string `json:"identity_key"`
	// URLs are the base URLs to try, best first. Empty when no listener is
	// open to the network.
	URLs []LANURL `json:"urls"`
}

// LANURL is one address of a listener.
type LANURL struct {
	URL string `json:"url"`
	// Fingerprint is the SHA-256 of the certificate to accept there,
	// written like `conduit tls show` does. Present when the certificate is
	// self-signed; without it an https address is trusted through its
	// authority.
	Fingerprint string `json:"fingerprint,omitempty"`
}

// IdentityLabel starts the message POST /api/identity signs. The message is
// the label, a zero byte, gateway_id as sent (32 hex digits), a zero byte
// and the client's 32 nonce bytes.
const IdentityLabel = "conduit-gateway-identity.v1"

// IdentityNonceSize is the size of the nonce in bytes.
const IdentityNonceSize = 32

// IdentityMessage is what the gateway signs to prove who it is.
func IdentityMessage(gatewayID string, nonce []byte) []byte {
	msg := append([]byte(IdentityLabel), 0)
	msg = append(msg, gatewayID...)
	msg = append(msg, 0)
	return append(msg, nonce...)
}
