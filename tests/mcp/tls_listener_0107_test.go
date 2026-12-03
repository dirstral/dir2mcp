package tests

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/mcp"
)

// Spec 0.107.0 (bs-009 "TLS", SPEC §17): the daemon's TLS listener accepts
// TLS 1.3 only. server.tls.key_exchange hybrid (the default) prefers the
// hybrid post-quantum group X25519MLKEM768 and accepts X25519; hybrid_only
// accepts X25519MLKEM768 only. Every TLS listener uses the same settings.
// These tests make real handshakes against the listener.

// tls0107Pair writes a self-signed ECDSA P-256 certificate for 127.0.0.1 and
// its key to a temporary directory. It returns the file paths and a pool that
// trusts the certificate.
func tls0107Pair(t *testing.T) (certFile, keyFile string, pool *x509.CertPool) {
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
	dir := t.TempDir()
	certFile = filepath.Join(dir, "server.crt")
	keyFile = filepath.Join(dir, "server.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certFile, keyFile, pool
}

// tls0107Listener serves an MCP server over TLS on 127.0.0.1 through the SDK
// transport, the listener that `dir2mcp up` uses. It returns the address and
// a pool that trusts the certificate.
func tls0107Listener(t *testing.T, keyExchange string) (string, *x509.CertPool) {
	t.Helper()
	certFile, keyFile, pool := tls0107Pair(t)
	cfg := config.Config{MCPPath: "/mcp", AuthMode: "none", ServerTLSKeyExchange: keyExchange}
	srv := mcp.NewServer(cfg, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tr := mcp.NewSDKTransport(srv, ln, certFile, keyFile)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- tr.Serve(ctx, srv.Handler()) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Serve did not return after cancel")
		}
	})
	return ln.Addr().String(), pool
}

// tls0107Dial makes one TLS handshake with the given client settings and
// returns the connection state. A zero maxVersion means the library maximum,
// and nil curves means the library default.
func tls0107Dial(addr string, pool *x509.CertPool, minVersion, maxVersion uint16, curves []tls.CurveID) (tls.ConnectionState, error) {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{
		RootCAs:          pool,
		ServerName:       "127.0.0.1",
		MinVersion:       minVersion,
		MaxVersion:       maxVersion,
		CurvePreferences: curves,
	})
	if err != nil {
		return tls.ConnectionState{}, err
	}
	defer func() { _ = conn.Close() }()
	return conn.ConnectionState(), nil
}

var tls0107Modes = []struct {
	name        string
	keyExchange string
}{
	{"unset is hybrid", ""},
	{"hybrid", "hybrid"},
	{"hybrid_only", "hybrid_only"},
}

// TestTLSListener0107_RefusesTLS12: a client that offers only TLS 1.2 fails
// the handshake in every mode, also with a group that TLS 1.2 can use.
func TestTLSListener0107_RefusesTLS12(t *testing.T) {
	// Go reads GODEBUG at run time: tlsmlkem=0 from the caller would remove
	// the hybrid group, so the test sets the default.
	t.Setenv("GODEBUG", "")
	for _, mode := range tls0107Modes {
		t.Run(mode.name, func(t *testing.T) {
			addr, pool := tls0107Listener(t, mode.keyExchange)
			for _, curves := range [][]tls.CurveID{nil, {tls.X25519}, {tls.CurveP256}} {
				state, err := tls0107Dial(addr, pool, tls.VersionTLS12, tls.VersionTLS12, curves)
				if err == nil {
					t.Fatalf("a TLS 1.2 client (curves %v) connected with version %#x; want a failed handshake",
						curves, state.Version)
				}
			}
		})
	}
}

// TestTLSListener0107_HybridPrefersMLKEM: in hybrid mode a TLS 1.3 client that
// offers X25519MLKEM768 negotiates it, whatever order the client lists its
// groups in. An HTTP request over the connection reaches the MCP server.
func TestTLSListener0107_HybridPrefersMLKEM(t *testing.T) {
	// Go reads GODEBUG at run time: tlsmlkem=0 from the caller would remove
	// the hybrid group, so the test sets the default.
	t.Setenv("GODEBUG", "")
	for _, keyExchange := range []string{"", "hybrid", "HYBRID"} {
		t.Run("mode "+keyExchange, func(t *testing.T) {
			addr, pool := tls0107Listener(t, keyExchange)
			for _, curves := range [][]tls.CurveID{
				nil, // the Go default, which offers X25519MLKEM768
				{tls.X25519MLKEM768, tls.X25519},
				{tls.X25519, tls.X25519MLKEM768},
				{tls.CurveP256, tls.X25519, tls.X25519MLKEM768},
				{tls.X25519MLKEM768},
			} {
				state, err := tls0107Dial(addr, pool, tls.VersionTLS13, 0, curves)
				if err != nil {
					t.Fatalf("TLS 1.3 client (curves %v): %v", curves, err)
				}
				if state.Version != tls.VersionTLS13 {
					t.Fatalf("version = %#x, want TLS 1.3", state.Version)
				}
				if state.CurveID != tls.X25519MLKEM768 {
					t.Fatalf("client curves %v negotiated %v, want X25519MLKEM768", curves, state.CurveID)
				}
			}

			// The listener still serves MCP over the connection.
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13},
			}}
			resp, err := client.Post("https://"+addr+"/mcp", "application/json",
				strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
			if err != nil {
				t.Fatalf("POST /mcp over TLS: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				t.Fatalf("POST /mcp status = %d", resp.StatusCode)
			}
			if resp.TLS == nil || resp.TLS.CurveID != tls.X25519MLKEM768 {
				t.Fatalf("the HTTP connection did not use X25519MLKEM768: %+v", resp.TLS)
			}
		})
	}
}

// TestTLSListener0107_HybridAcceptsX25519: in hybrid mode a TLS 1.3 client
// without the hybrid group falls back to X25519.
func TestTLSListener0107_HybridAcceptsX25519(t *testing.T) {
	// Go reads GODEBUG at run time: tlsmlkem=0 from the caller would remove
	// the hybrid group, so the test sets the default.
	t.Setenv("GODEBUG", "")
	addr, pool := tls0107Listener(t, "hybrid")
	state, err := tls0107Dial(addr, pool, tls.VersionTLS13, 0, []tls.CurveID{tls.X25519})
	if err != nil {
		t.Fatalf("X25519-only TLS 1.3 client: %v", err)
	}
	if state.CurveID != tls.X25519 {
		t.Fatalf("negotiated %v, want X25519", state.CurveID)
	}
}

// TestTLSListener0107_HybridOfferedGroupsAreExact: the hybrid listener sets
// its groups explicitly: X25519MLKEM768, X25519 and P-256, and nothing else.
// A P-256-only client negotiates P-256, a Go client with X25519 and P-256
// (which sends its key share for X25519) gets X25519, and a client that offers only the P-256 hybrid (which the listener
// does not list) fails the handshake.
func TestTLSListener0107_HybridOfferedGroupsAreExact(t *testing.T) {
	// Go reads GODEBUG at run time: tlsmlkem=0 from the caller would remove
	// the hybrid group, so the test sets the default.
	t.Setenv("GODEBUG", "")
	addr, pool := tls0107Listener(t, "hybrid")
	for _, tc := range []struct {
		curves []tls.CurveID
		want   tls.CurveID
	}{
		{[]tls.CurveID{tls.CurveP256}, tls.CurveP256},
		{[]tls.CurveID{tls.CurveP256, tls.X25519}, tls.X25519},
	} {
		state, err := tls0107Dial(addr, pool, tls.VersionTLS13, 0, tc.curves)
		if err != nil {
			t.Fatalf("a client with curves %v failed the handshake: %v", tc.curves, err)
		}
		if state.CurveID != tc.want {
			t.Fatalf("a client with curves %v negotiated %v, want %v", tc.curves, state.CurveID, tc.want)
		}
	}
	if state, err := tls0107Dial(addr, pool, tls.VersionTLS13, 0, []tls.CurveID{tls.SecP256r1MLKEM768}); err == nil {
		t.Fatalf("a SecP256r1MLKEM768-only client connected with %v; want a failed handshake", state.CurveID)
	}
}

// TestTLSListener0107_HybridOnlyRefusesX25519: in hybrid_only mode a client
// that does not offer X25519MLKEM768 fails the handshake, and one that offers
// it negotiates it.
func TestTLSListener0107_HybridOnlyRefusesX25519(t *testing.T) {
	// Go reads GODEBUG at run time: tlsmlkem=0 from the caller would remove
	// the hybrid group, so the test sets the default.
	t.Setenv("GODEBUG", "")
	addr, pool := tls0107Listener(t, "hybrid_only")
	for _, curves := range [][]tls.CurveID{{tls.X25519}, {tls.CurveP256}, {tls.X25519, tls.CurveP256}} {
		state, err := tls0107Dial(addr, pool, tls.VersionTLS13, 0, curves)
		if err == nil {
			t.Fatalf("hybrid_only accepted a client with curves %v (negotiated %v)", curves, state.CurveID)
		}
	}
	state, err := tls0107Dial(addr, pool, tls.VersionTLS13, 0, []tls.CurveID{tls.X25519, tls.X25519MLKEM768})
	if err != nil {
		t.Fatalf("hybrid_only refused a client that offers X25519MLKEM768: %v", err)
	}
	if state.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("negotiated %v, want X25519MLKEM768", state.CurveID)
	}
}

// TestTLSListener0107_ServerRunUsesTheSamePolicy: Server.Run, the other path
// that serves TLS, applies the same version and key exchange rules.
func TestTLSListener0107_ServerRunUsesTheSamePolicy(t *testing.T) {
	// Go reads GODEBUG at run time: tlsmlkem=0 from the caller would remove
	// the hybrid group, so the test sets the default.
	t.Setenv("GODEBUG", "")
	certFile, keyFile, pool := tls0107Pair(t)
	addr := tls0107RunServer(t, config.Config{
		MCPPath:              "/mcp",
		AuthMode:             "none",
		ServerTLSCertFile:    certFile,
		ServerTLSKeyFile:     keyFile,
		ServerTLSKeyExchange: "hybrid_only",
	})
	if state, err := tls0107Dial(addr, pool, tls.VersionTLS12, tls.VersionTLS12, nil); err == nil {
		t.Fatalf("Server.Run accepted TLS 1.2 (version %#x)", state.Version)
	}
	if state, err := tls0107Dial(addr, pool, tls.VersionTLS13, 0, []tls.CurveID{tls.X25519}); err == nil {
		t.Fatalf("Server.Run in hybrid_only accepted X25519 (negotiated %v)", state.CurveID)
	}
	state, err := tls0107Dial(addr, pool, tls.VersionTLS13, 0, nil)
	if err != nil {
		t.Fatalf("Server.Run refused a default TLS 1.3 client: %v", err)
	}
	if state.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("negotiated %v, want X25519MLKEM768", state.CurveID)
	}
}

// tls0107RunServer starts Server.Run on a free loopback port and waits until
// it accepts connections. Run binds cfg.ListenAddr itself, so the test frees a
// port first and tries again when another process takes it in between.
func tls0107RunServer(t *testing.T, cfg config.Config) string {
	t.Helper()
	for attempt := 0; attempt < 5; attempt++ {
		if addr, ok := tls0107TryRunServer(t, cfg); ok {
			return addr
		}
	}
	t.Fatal("no free port for Server.Run after 5 attempts")
	return ""
}

// tls0107TryRunServer makes one attempt. It reports false when the port was
// taken before Server.Run bound it.
func tls0107TryRunServer(t *testing.T, cfg config.Config) (string, bool) {
	t.Helper()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	cfg.ListenAddr = addr
	srv := mcp.NewServer(cfg, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			cancel()
			if err != nil && strings.Contains(err.Error(), "address already in use") {
				return "", false
			}
			t.Fatalf("Server.Run returned early: %v", err)
		default:
		}
		if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
			_ = conn.Close()
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Error("Server.Run did not return after cancel")
				}
			})
			return addr, true
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	t.Fatalf("Server.Run did not accept connections on %s", addr)
	return "", false
}

// TestTLSListener0107_UnknownModeFailsServe: the transport refuses to serve
// with a key exchange mode that is not hybrid or hybrid_only, rather than fall
// back to a default.
func TestTLSListener0107_UnknownModeFailsServe(t *testing.T) {
	// Go reads GODEBUG at run time: tlsmlkem=0 from the caller would remove
	// the hybrid group, so the test sets the default.
	t.Setenv("GODEBUG", "")
	certFile, keyFile, _ := tls0107Pair(t)
	srv := mcp.NewServer(config.Config{MCPPath: "/mcp", AuthMode: "none", ServerTLSKeyExchange: "mlkem_only"}, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	tr := mcp.NewSDKTransport(srv, ln, certFile, keyFile)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = tr.Serve(ctx, srv.Handler())
	if err == nil || errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "server.tls.key_exchange") {
		t.Fatalf("Serve = %v, want an error that names server.tls.key_exchange", err)
	}
}
