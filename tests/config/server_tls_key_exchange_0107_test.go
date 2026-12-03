package tests

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/config"
)

// Spec 0.107.0 (bs-009 "TLS", SPEC §16.2, bs-011): server.tls.key_exchange is
// hybrid (the default) or hybrid_only. Another value is TLS_CONFIG_INVALID,
// also when no certificate is configured.

func keyExchangeLoad(t *testing.T, body string) (config.Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".dir2mcp.yaml")
	writeFile(t, path, body)
	return config.LoadFile(path)
}

func TestServerTLSKeyExchange0107_DefaultIsHybrid(t *testing.T) {
	if got := config.Default().ServerTLSKeyExchange; got != "hybrid" {
		t.Fatalf("default server.tls.key_exchange = %q, want hybrid", got)
	}
	cfg, err := keyExchangeLoad(t, "version: 1\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ServerTLSKeyExchange != "hybrid" {
		t.Fatalf("a config without the key loaded %q, want hybrid", cfg.ServerTLSKeyExchange)
	}
}

func TestServerTLSKeyExchange0107_SpellingsLoad(t *testing.T) {
	for _, value := range []string{"hybrid", "hybrid_only"} {
		for _, tc := range []struct {
			name string
			body string
		}{
			{"nested", "server:\n  tls:\n    key_exchange: " + value + "\n"},
			{"nested with cert", "server:\n  tls:\n    cert_file: /tmp/c.pem\n    key_file: /tmp/k.pem\n    key_exchange: " + value + "\n"},
			{"dotted", "server.tls.key_exchange: " + value + "\n"},
			{"flat", "server_tls_key_exchange: " + value + "\n"},
			{"tls alias", "tls_key_exchange: " + value + "\n"},
			{"upper case", "server:\n  tls:\n    key_exchange: " + strings.ToUpper(value) + "\n"},
			{"quoted", "server.tls.key_exchange: \"" + value + "\"\n"},
		} {
			t.Run(value+"/"+tc.name, func(t *testing.T) {
				cfg, err := keyExchangeLoad(t, tc.body)
				if err != nil {
					t.Fatalf("load: %v", err)
				}
				if cfg.ServerTLSKeyExchange != value {
					t.Fatalf("server.tls.key_exchange = %q, want %q", cfg.ServerTLSKeyExchange, value)
				}
				for _, w := range cfg.Warnings {
					if strings.Contains(w.Error(), "key_exchange") {
						t.Fatalf("the key was reported as unknown: %v", w)
					}
				}
			})
		}
	}
}

func TestServerTLSKeyExchange0107_InvalidIsTLSConfigInvalid(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"pure post-quantum", "server:\n  tls:\n    key_exchange: mlkem768\n"},
		{"classical", "server.tls.key_exchange: x25519\n"},
		{"typo", "server_tls_key_exchange: hybird\n"},
		{"with a certificate", "server:\n  tls:\n    cert_file: /tmp/c.pem\n    key_file: /tmp/k.pem\n    key_exchange: pq\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := keyExchangeLoad(t, tc.body)
			if err == nil {
				t.Fatal("load succeeded; want TLS_CONFIG_INVALID")
			}
			var tlsErr *config.TLSConfigError
			if !errors.As(err, &tlsErr) || tlsErr.Code() != "TLS_CONFIG_INVALID" {
				t.Fatalf("err = %v (%T), want a *config.TLSConfigError with code TLS_CONFIG_INVALID", err, err)
			}
			if !strings.Contains(err.Error(), "TLS_CONFIG_INVALID") || !strings.Contains(err.Error(), "server.tls.key_exchange") {
				t.Fatalf("err = %v, want TLS_CONFIG_INVALID naming server.tls.key_exchange", err)
			}
		})
	}

	// Validate rejects a value set in code too.
	cfg := config.Default()
	cfg.RootDir = t.TempDir()
	cfg.ServerTLSKeyExchange = "classic"
	var tlsErr *config.TLSConfigError
	if err := cfg.Validate(); !errors.As(err, &tlsErr) {
		t.Fatalf("Validate = %v, want a *config.TLSConfigError", err)
	}
}

func TestServerTLSKeyExchange0107_SnapshotRoundTrips(t *testing.T) {
	for _, value := range []string{"hybrid", "hybrid_only"} {
		t.Run(value, func(t *testing.T) {
			cfg := config.Default()
			cfg.RootDir = t.TempDir()
			cfg.ServerTLSKeyExchange = value
			path := filepath.Join(t.TempDir(), ".dir2mcp.yaml")
			if err := config.SaveFile(path, cfg); err != nil {
				t.Fatalf("SaveFile: %v", err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), "server_tls_key_exchange: "+value+"\n") {
				t.Fatalf("the saved file does not hold server_tls_key_exchange: %s\n%s", value, raw)
			}
			got, err := config.LoadFile(path)
			if err != nil {
				t.Fatalf("LoadFile: %v", err)
			}
			if got.ServerTLSKeyExchange != value {
				t.Fatalf("round trip = %q, want %q", got.ServerTLSKeyExchange, value)
			}

			stateDir := t.TempDir()
			cfg.StateDir = stateDir
			snap, err := config.SaveEffectiveSnapshot(cfg, config.SecretSourceMetadata{})
			if err != nil {
				t.Fatalf("SaveEffectiveSnapshot: %v", err)
			}
			loaded, _, err := config.LoadEffectiveSnapshot(snap)
			if err != nil {
				t.Fatalf("LoadEffectiveSnapshot: %v", err)
			}
			if loaded.ServerTLSKeyExchange != value {
				t.Fatalf("snapshot round trip = %q, want %q", loaded.ServerTLSKeyExchange, value)
			}
		})
	}
}
