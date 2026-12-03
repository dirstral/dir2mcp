// Package tlspolicy holds the TLS rules of the daemon's own listener (spec
// bs-009 "TLS", SPEC §17). It is the one place that builds the inbound
// *tls.Config, so every listener that serves TLS uses the same settings.
//
// The listener accepts TLS 1.3 only. server.tls.key_exchange selects the key
// exchange groups:
//
//   - hybrid (the default): the hybrid post-quantum group X25519MLKEM768 is
//     supported and preferred. A client that does not offer it gets a
//     classical group, X25519 or P-256, so a client restricted to
//     FIPS-approved groups can connect;
//   - hybrid_only: X25519MLKEM768 only. A client that does not offer it fails
//     the handshake.
//
// No mode offers a pure post-quantum group.
package tlspolicy

import (
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
)

// Key exchange modes of server.tls.key_exchange.
const (
	KeyExchangeHybrid     = "hybrid"
	KeyExchangeHybridOnly = "hybrid_only"
	// DefaultKeyExchange is the mode when the key is not set.
	DefaultKeyExchange = KeyExchangeHybrid
)

// MinVersion is the lowest TLS version that the listener accepts. TLS 1.2 has
// no post-quantum key exchange, so the listener refuses it.
const MinVersion = tls.VersionTLS13

// NormalizeKeyExchange returns the canonical spelling of a key exchange mode.
// It trims the value and ignores case. An empty value is the default mode.
// Any other value is an error.
func NormalizeKeyExchange(value string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(value))
	switch mode {
	case "":
		return DefaultKeyExchange, nil
	case KeyExchangeHybrid, KeyExchangeHybridOnly:
		return mode, nil
	default:
		return "", fmt.Errorf("server.tls.key_exchange %q is not a key exchange mode; use %s or %s",
			value, KeyExchangeHybrid, KeyExchangeHybridOnly)
	}
}

// CurvePreferences returns the key exchange groups of a mode. crypto/tls
// ignores the order of the list and always prefers a post-quantum group, so
// X25519MLKEM768 is preferred whenever the client offers it. Between X25519
// and P-256, crypto/tls prefers a group the client sent a key share for (to
// avoid a HelloRetryRequest), then X25519.
func CurvePreferences(keyExchange string) ([]tls.CurveID, error) {
	mode, err := NormalizeKeyExchange(keyExchange)
	if err != nil {
		return nil, err
	}
	if mode == KeyExchangeHybridOnly {
		return []tls.CurveID{tls.X25519MLKEM768}, nil
	}
	return []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256}, nil
}

// ServerConfig returns the listener's *tls.Config for one certificate and a
// key exchange mode.
func ServerConfig(cert tls.Certificate, keyExchange string) (*tls.Config, error) {
	curves, err := CurvePreferences(keyExchange)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates:     []tls.Certificate{cert},
		MinVersion:       MinVersion,
		CurvePreferences: curves,
	}, nil
}

// LoadServerConfig loads the certificate and key files and returns the
// listener's *tls.Config.
func LoadServerConfig(certFile, keyFile, keyExchange string) (*tls.Config, error) {
	certFile = strings.TrimSpace(certFile)
	keyFile = strings.TrimSpace(keyFile)
	if certFile == "" || keyFile == "" {
		return nil, errors.New("tls requires both a certificate file and a key file")
	}
	// Check the mode before the files, so a bad mode is reported as such.
	if _, err := NormalizeKeyExchange(keyExchange); err != nil {
		return nil, err
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load tls certificate/key: %w", err)
	}
	return ServerConfig(cert, keyExchange)
}

// HybridDisabledByGODEBUG reports whether a GODEBUG value removes
// X25519MLKEM768 from Go's TLS library (tlsmlkem=0). GODEBUG is a comma
// separated list of name=value pairs, and the last pair for a name wins, as
// in the runtime's own parser (which does not trim white space). With
// the group removed, crypto/tls cannot offer it even when CurvePreferences
// lists it: the hybrid mode then uses X25519 or P-256, and hybrid_only fails every
// handshake.
func HybridDisabledByGODEBUG(godebug string) bool {
	disabled := false
	for _, pair := range strings.Split(godebug, ",") {
		name, value, ok := strings.Cut(pair, "=")
		if !ok || name != "tlsmlkem" {
			continue
		}
		disabled = value == "0"
	}
	return disabled
}
