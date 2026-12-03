package tests

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/cli"
	"github.com/dirstral/dir2mcp/tests/testutil"
)

// Spec 0.107.0 (bs-009 "TLS"): `up` serves TLS 1.3 only with the key exchange
// of server.tls.key_exchange, rejects another value as TLS_CONFIG_INVALID, and
// warns at startup when GODEBUG removes X25519MLKEM768.

// writeECDSAPair0107 writes a self-signed ECDSA P-256 certificate for
// 127.0.0.1 and its key into dir, and returns the paths and a pool that
// trusts the certificate.
func writeECDSAPair0107(t *testing.T, dir string) (string, string, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(now.UnixNano()),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return certPath, keyPath, pool
}

func writeConfig0107(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, ".dir2mcp.yaml"), []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

// TestUpTLS0107_InvalidKeyExchangeIsTLSConfigInvalid: an unknown
// server.tls.key_exchange stops `up` with exit code 2 and the JSON code
// TLS_CONFIG_INVALID, with a certificate and without one.
func TestUpTLS0107_InvalidKeyExchangeIsTLSConfigInvalid(t *testing.T) {
	for _, withCert := range []bool{false, true} {
		name := "without certificate"
		if withCert {
			name = "with certificate"
		}
		t.Run(name, func(t *testing.T) {
			tmp := testutil.TempDir(t)
			t.Setenv("MISTRAL_API_KEY", "test-key")
			t.Setenv("DIR2MCP_AUTH_TOKEN", "")
			writeConfig0107(t, tmp, "server:\n  tls:\n    key_exchange: mlkem768\n")
			args := []string{"up", "--json", "--listen", "127.0.0.1:0"}
			if withCert {
				certPath, keyPath, _ := writeECDSAPair0107(t, tmp)
				args = append(args, "--tls-cert", certPath, "--tls-key", keyPath)
			}

			var stdout, stderr bytes.Buffer
			app := cli.NewAppWithIO(&stdout, &stderr)
			var code int
			withWorkingDir(t, tmp, func() {
				code = runUpUntilServing(t, app, args, raceScaled(time.Second))
			})
			if code != 2 {
				t.Fatalf("exit code = %d, want 2; stderr=%s", code, stderr.String())
			}
			payloadJSON := jsonErrorPayloadFromStderr(stderr.String())
			if payloadJSON == nil {
				t.Fatalf("no JSON error payload on stderr: %s", stderr.String())
			}
			var payload struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(payloadJSON, &payload); err != nil {
				t.Fatalf("decode payload: %v (%s)", err, payloadJSON)
			}
			if payload.Error.Code != "TLS_CONFIG_INVALID" {
				t.Fatalf("code = %q, want TLS_CONFIG_INVALID; message=%q", payload.Error.Code, payload.Error.Message)
			}
			if !strings.Contains(payload.Error.Message, "server.tls.key_exchange") {
				t.Fatalf("message %q does not name server.tls.key_exchange", payload.Error.Message)
			}
		})
	}
}

// TestUpTLS0107_ListenerEnforcesKeyExchange starts `up` with
// server.tls.key_exchange: hybrid_only and handshakes with the listener it
// serves: TLS 1.2 and an X25519-only client fail, and a TLS 1.3 client that
// offers X25519MLKEM768 negotiates it.
func TestUpTLS0107_ListenerEnforcesKeyExchange(t *testing.T) {
	// Go reads GODEBUG at run time: tlsmlkem=0 from the caller would remove
	// the hybrid group, so the test sets the default.
	t.Setenv("GODEBUG", "")
	tmp := testutil.TempDir(t)
	t.Setenv("MISTRAL_API_KEY", "test-key")
	t.Setenv("DIR2MCP_AUTH_TOKEN", "")
	writeConfig0107(t, tmp, "server:\n  tls:\n    key_exchange: hybrid_only\n")
	certPath, keyPath, pool := writeECDSAPair0107(t, tmp)

	var stdout, stderr bytes.Buffer
	app := cli.NewAppWithIO(&stdout, &stderr)
	withWorkingDir(t, tmp, func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan int, 1)
		go func() {
			done <- app.RunWithContext(ctx, []string{"up", "--listen", "127.0.0.1:0", "--tls-cert", certPath, "--tls-key", keyPath})
		}()
		addr := waitForTLSAddr0107(t, filepath.Join(".dir2mcp", "connection.json"), done, &stderr)

		dial := func(minV, maxV uint16, curves []tls.CurveID) (tls.ConnectionState, error) {
			conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{
				RootCAs: pool, ServerName: "127.0.0.1", MinVersion: minV, MaxVersion: maxV, CurvePreferences: curves,
			})
			if err != nil {
				return tls.ConnectionState{}, err
			}
			defer func() { _ = conn.Close() }()
			return conn.ConnectionState(), nil
		}
		if state, err := dial(tls.VersionTLS12, tls.VersionTLS12, nil); err == nil {
			t.Errorf("up accepted a TLS 1.2 client (version %#x)", state.Version)
		}
		if state, err := dial(tls.VersionTLS13, 0, []tls.CurveID{tls.X25519}); err == nil {
			t.Errorf("up in hybrid_only accepted an X25519-only client (negotiated %v)", state.CurveID)
		}
		state, err := dial(tls.VersionTLS13, 0, nil)
		if err != nil {
			t.Errorf("up refused a default TLS 1.3 client: %v", err)
		} else if state.CurveID != tls.X25519MLKEM768 {
			t.Errorf("negotiated %v, want X25519MLKEM768", state.CurveID)
		}

		cancel()
		select {
		case <-done:
		case <-time.After(raceScaled(30 * time.Second)):
			t.Fatal("up did not stop after cancel")
		}
	})
}

// waitForTLSAddr0107 waits until `up` writes an https URL to connection.json
// and returns its host:port.
func waitForTLSAddr0107(t *testing.T, connectionPath string, done <-chan int, stderr *bytes.Buffer) string {
	t.Helper()
	deadline := time.After(raceScaled(60 * time.Second))
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case code := <-done:
			t.Fatalf("up exited with %d before serving; stderr=%s", code, stderr.String())
		case <-deadline:
			t.Fatal("up did not start serving")
		case <-tick.C:
			raw, err := os.ReadFile(connectionPath)
			if err != nil {
				continue
			}
			var c struct {
				URL string `json:"url"`
			}
			if json.Unmarshal(raw, &c) != nil || c.URL == "" {
				continue
			}
			u, err := url.Parse(c.URL)
			if err != nil || u.Scheme != "https" {
				t.Fatalf("connection URL = %q, want https", c.URL)
			}
			return u.Host
		}
	}
}

// TestUpTLS0107_WarnsWhenGODEBUGRemovesHybrid: with GODEBUG=tlsmlkem=0 the TLS
// library cannot offer X25519MLKEM768, so `up` warns at startup and names the
// effect on a hybrid_only listener. Without the setting there is no warning.
func TestUpTLS0107_WarnsWhenGODEBUGRemovesHybrid(t *testing.T) {
	for _, tc := range []struct {
		name     string
		godebug  string
		mode     string
		tls      bool
		wantWarn string
	}{
		{"hybrid_only listener", "tlsmlkem=0", "hybrid_only", true, "refuses every handshake"},
		{"hybrid listener", "http2client=0,tlsmlkem=0", "hybrid", true, "the TLS listener accepts the classical X25519 and P-256 only"},
		{"no listener", "tlsmlkem=0", "hybrid", false, "outbound HTTPS uses a classical key exchange"},
		{"setting not present", "http2client=0", "hybrid_only", true, ""},
		{"last setting wins", "tlsmlkem=0,tlsmlkem=1", "hybrid_only", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := testutil.TempDir(t)
			t.Setenv("MISTRAL_API_KEY", "test-key")
			t.Setenv("DIR2MCP_AUTH_TOKEN", "")
			t.Setenv("GODEBUG", tc.godebug)
			writeConfig0107(t, tmp, "server:\n  tls:\n    key_exchange: "+tc.mode+"\n")
			args := []string{"up", "--listen", "127.0.0.1:0"}
			if tc.tls {
				certPath, keyPath, _ := writeECDSAPair0107(t, tmp)
				args = append(args, "--tls-cert", certPath, "--tls-key", keyPath)
			}

			var stdout, stderr bytes.Buffer
			app := cli.NewAppWithIO(&stdout, &stderr)
			var code int
			withWorkingDir(t, tmp, func() {
				code = runUpUntilServing(t, app, args, raceScaled(500*time.Millisecond))
			})
			if code != 0 {
				t.Fatalf("exit code = %d; stderr=%s", code, stderr.String())
			}
			// The serving check above is the positive signal that startup ran
			// to the point where the warning is written.
			got := stderr.String()
			if tc.wantWarn == "" {
				if strings.Contains(got, "tlsmlkem") {
					t.Fatalf("unexpected GODEBUG warning: %s", got)
				}
				return
			}
			if !strings.Contains(got, "warning: GODEBUG tlsmlkem=0 removes the post-quantum key exchange X25519MLKEM768") ||
				!strings.Contains(got, tc.wantWarn) {
				t.Fatalf("stderr lacks the GODEBUG warning with %q:\n%s", tc.wantWarn, got)
			}
		})
	}
}

// TestConfigTLS0107_InvalidKeyExchangeIsTLSConfigInvalid: `config init` and
// `config print` also report an unknown server.tls.key_exchange in the config
// file with exit code 2 and the JSON code TLS_CONFIG_INVALID.
func TestConfigTLS0107_InvalidKeyExchangeIsTLSConfigInvalid(t *testing.T) {
	for _, sub := range []string{"init", "print"} {
		t.Run(sub, func(t *testing.T) {
			tmp := testutil.TempDir(t)
			writeConfig0107(t, tmp, "server:\n  tls:\n    key_exchange: mlkem768\n")
			var stdout, stderr bytes.Buffer
			app := cli.NewAppWithIO(&stdout, &stderr)
			var code int
			withWorkingDir(t, tmp, func() {
				code = app.RunWithContext(context.Background(), []string{"--json", "config", sub})
			})
			if code != 2 {
				t.Fatalf("exit code = %d, want 2; stderr=%s", code, stderr.String())
			}
			payloadJSON := jsonErrorPayloadFromStderr(stderr.String())
			if payloadJSON == nil {
				t.Fatalf("no JSON error payload on stderr: %s", stderr.String())
			}
			var payload struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(payloadJSON, &payload); err != nil {
				t.Fatalf("decode payload: %v (%s)", err, payloadJSON)
			}
			if payload.Error.Code != "TLS_CONFIG_INVALID" {
				t.Fatalf("code = %q, want TLS_CONFIG_INVALID; stderr=%s", payload.Error.Code, stderr.String())
			}
		})
	}
}
