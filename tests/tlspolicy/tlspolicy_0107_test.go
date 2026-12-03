package tests

import (
	"crypto/tls"
	"slices"
	"testing"

	"github.com/dirstral/dir2mcp/internal/tlspolicy"
)

// Spec 0.107.0 (bs-009 "TLS"): the listener policy. The handshake behaviour
// is tested against real listeners in tests/mcp and tests/cli; this file pins
// the policy values and the GODEBUG check behind the startup warning.

func TestTLSPolicy0107_ServerConfig(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want []tls.CurveID
	}{
		{"", []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256}},
		{"hybrid", []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256}},
		{" Hybrid ", []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256}},
		{"hybrid_only", []tls.CurveID{tls.X25519MLKEM768}},
	} {
		cfg, err := tlspolicy.ServerConfig(tls.Certificate{}, tc.mode)
		if err != nil {
			t.Fatalf("ServerConfig(%q): %v", tc.mode, err)
		}
		if cfg.MinVersion != tls.VersionTLS13 {
			t.Fatalf("ServerConfig(%q).MinVersion = %#x, want TLS 1.3", tc.mode, cfg.MinVersion)
		}
		if !slices.Equal(cfg.CurvePreferences, tc.want) {
			t.Fatalf("ServerConfig(%q).CurvePreferences = %v, want %v", tc.mode, cfg.CurvePreferences, tc.want)
		}
	}
	for _, bad := range []string{"mlkem768", "x25519", "hybrid-only", "pq"} {
		if _, err := tlspolicy.ServerConfig(tls.Certificate{}, bad); err == nil {
			t.Fatalf("ServerConfig(%q) succeeded; want an error", bad)
		}
	}
}

func TestTLSPolicy0107_HybridDisabledByGODEBUG(t *testing.T) {
	for _, tc := range []struct {
		godebug string
		want    bool
	}{
		{"", false},
		{"tlsmlkem=0", true},
		{"tlsmlkem=1", false},
		{"http2client=0,tlsmlkem=0", true},
		{"tlsmlkem=0,tlsmlkem=1", false}, // the last setting wins
		{"tlsmlkem=1,tlsmlkem=0", true},
		{"tlssecpmlkem=0", false}, // removes the P-256 hybrids only
		{"xtlsmlkem=0", false},
	} {
		if got := tlspolicy.HybridDisabledByGODEBUG(tc.godebug); got != tc.want {
			t.Fatalf("HybridDisabledByGODEBUG(%q) = %v, want %v", tc.godebug, got, tc.want)
		}
	}
}
