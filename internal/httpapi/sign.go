package httpapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

// Header names for HMAC request signing.
const (
	HeaderAPIKey    = "X-Api-Key"
	HeaderTimestamp = "X-Timestamp"
	HeaderSignature = "X-Signature"
)

// CanonicalMessage is the string that gets HMAC'd. Binding method, path,
// timestamp and a body hash prevents tampering and (with the timestamp window)
// replay. Clients and server must build it identically.
func CanonicalMessage(method, path, timestamp string, body []byte) string {
	bodyHash := sha256.Sum256(body)
	return method + "\n" + path + "\n" + timestamp + "\n" + hex.EncodeToString(bodyHash[:])
}

// Sign returns the hex HMAC-SHA256 signature for a request. Exported so clients
// (e.g. the smoke tool) reuse the exact scheme.
func Sign(secret, method, path, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(CanonicalMessage(method, path, timestamp, body)))
	return hex.EncodeToString(mac.Sum(nil))
}

func equalHMAC(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}
