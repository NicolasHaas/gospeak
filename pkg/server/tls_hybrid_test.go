package server

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/NicolasHaas/gospeak/pkg/client"
	gospeakCrypto "github.com/NicolasHaas/gospeak/pkg/crypto"
	"github.com/NicolasHaas/gospeak/pkg/datastore"
	"github.com/NicolasHaas/gospeak/pkg/protocol"
	"github.com/NicolasHaas/gospeak/pkg/protocol/pb"
)

func TestRequiredHybridListeners(t *testing.T) {
	for _, automatic := range []bool{true, false} {
		name := "configured"
		if automatic {
			name = "fresh-automatic"
		}
		t.Run(name, func(t *testing.T) { requiredHybridListeners(t, automatic) })
	}
}

func requiredHybridListeners(t *testing.T, automatic bool) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := DefaultConfig()
	if automatic {
		cfg.DataDir = t.TempDir()
	} else {
		cfg = configuredReloadFixture(t, time.Now())
	}
	cfg.ControlAddr, cfg.ScreenAddr = "127.0.0.1:0", "127.0.0.1:0"
	cfg.DBPath = cfg.DataDir + "/hybrid.db"
	cfg.AllowNoToken, cfg.EnableScreenShare = true, true
	store, err := datastore.NewProviderFactory(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv := New(cfg, Dependencies{Store: store})
	defer srv.Shutdown() // Joins listener/connection workers before closing the store.
	srv.voiceKey, err = gospeakCrypto.GenerateMediaKey(cfg.MediaCipher)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.StartControl(store); err != nil {
		t.Fatal(err)
	}
	if err := srv.StartScreen(); err != nil {
		t.Fatal(err)
	}
	certificate, err := loadOrGenerateTLSAt(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	leaf := mustParseLeaf(t, certificate)
	if automatic && (leaf.PublicKeyAlgorithm != x509.MLDSA || leaf.SignatureAlgorithm != x509.MLDSA44) {
		t.Fatalf("fresh listener identity = %v / %v", leaf.PublicKeyAlgorithm, leaf.SignatureAlgorithm)
	}
	certPath, keyPath := filepath.Join(cfg.DataDir, generatedCertName), filepath.Join(cfg.DataDir, generatedKeyName)
	certBefore, keyBefore := mustReadFile(t, certPath), mustReadFile(t, keyPath)
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	for plane, ln := range map[string]net.Listener{"control": srv.controlConn, "screen": srv.screenConn} {
		for _, group := range []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024, tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521} {
			t.Run(plane+"/"+group.String(), func(t *testing.T) {
				cc := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: "localhost", CurvePreferences: []tls.CurveID{group}, ClientSessionCache: tls.NewLRUClientSessionCache(2)}
				classical := group == tls.X25519 || group == tls.CurveP256 || group == tls.CurveP384 || group == tls.CurveP521
				for attempt := 0; attempt < 2; attempt++ {
					conn, err := (&tls.Dialer{NetDialer: &net.Dialer{Timeout: 2 * time.Second}, Config: cc}).DialContext(t.Context(), "tcp", ln.Addr().String())
					if classical {
						if conn != nil {
							_ = conn.Close()
						}
						if err == nil {
							t.Fatal("classical client admitted before auth/key delivery")
						}
						t.Logf("classical client rejected: %v", err)
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					state := conn.(*tls.Conn).ConnectionState()
					if state.CurveID != group || state.Version != tls.VersionTLS13 || state.DidResume != (attempt == 1) || client.SPKIFingerprint(state.PeerCertificates[0]) != client.SPKIFingerprint(leaf) {
						_ = conn.Close()
						t.Fatalf("group=%s TLS=%x resumed=%v attempt=%d", state.CurveID, state.Version, state.DidResume, attempt)
					}
					_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
					// Invalid admission messages trigger a response/EOF, letting a
					// cache-enabled external peer process the post-handshake ticket.
					if plane == "control" {
						if err := protocol.WriteControlMessage(conn, &pb.ControlMessage{Ping: &pb.Ping{}}); err != nil {
							t.Fatal(err)
						}
						_, _ = protocol.ReadControlMessage(conn)
					} else {
						if err := protocol.WriteScreenAuth(conn, &protocol.ScreenAuth{SessionID: 1, Token: "invalid-synthetic"}); err != nil {
							t.Fatal(err)
						}
						var b [1]byte
						_, _ = conn.Read(b[:])
					}
					_ = conn.Close()
					t.Logf("actual %s listener: group=%s cipher=%s resumed=%v", plane, state.CurveID, tls.CipherSuiteName(state.CipherSuite), state.DidResume)
				}
				// A valid hybrid ticket must not admit a classical-only reconnect.
				cc.CurvePreferences = []tls.CurveID{tls.X25519}
				conn, err := (&tls.Dialer{NetDialer: &net.Dialer{Timeout: 2 * time.Second}, Config: cc}).DialContext(t.Context(), "tcp", ln.Addr().String())
				if conn != nil {
					_ = conn.Close()
				}
				if err == nil {
					t.Fatal("cached ticket bypassed hybrid requirement")
				}
			})
		}
	}
	// Real app constructors and control authentication/key delivery over the
	// actual listeners. This does not exercise media capture or relay.
	pin := client.SPKIFingerprint(leaf)
	addr := srv.controlConn.Addr().String()
	untrusted, err := client.NewControlClient(addr, "")
	if untrusted != nil {
		_ = untrusted.Close()
	}
	var firstUse *client.UntrustedServerError
	if !errors.As(err, &firstUse) || firstUse.Fingerprint != pin {
		t.Fatalf("initial TOFU must require confirmation: %v", err)
	}
	bookmarks := client.NewBookmarkStore()
	if err := bookmarks.Load(); err != nil {
		t.Fatal(err)
	}
	bookmarks.TrustServer(addr, firstUse.Fingerprint) // Simulate explicit owner confirmation.
	if err := bookmarks.Save(); err != nil {
		t.Fatal(err)
	}
	bookmarks = client.NewBookmarkStore()
	if err := bookmarks.Load(); err != nil {
		t.Fatal(err)
	}
	if bookmarks.PinForAddr(addr) != pin {
		t.Fatal("TOFU pin did not persist")
	}
	control, err := client.NewControlClient(addr, bookmarks.PinForAddr(addr))
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	response, err := control.Authenticate("", "hybrid-app")
	if err != nil {
		t.Fatal(err)
	}
	if len(response.EncryptionKey) != len(srv.voiceKey) || response.ScreenAuthToken == "" {
		t.Fatal("missing authenticated media credentials")
	}
	screen, err := client.NewScreenClient(srv.screenConn.Addr().String(), response.SessionID, response.ScreenAuthToken, pin)
	if err != nil {
		t.Fatal(err)
	}
	defer screen.Close()
	waitForScreenConn(t, srv, response.SessionID)
	// The server-observed TLS state proves the app screen authenticated with
	// the same persisted identity and a required hybrid group.
	srv.screenMu.RLock()
	state := srv.screenConns[response.SessionID].conn.(*tls.Conn).ConnectionState()
	srv.screenMu.RUnlock()
	if state.CurveID != tls.X25519MLKEM768 || state.Version != tls.VersionTLS13 {
		t.Fatalf("app screen negotiation: %v", state)
	}
	otherCfg := cfg
	otherCfg.DataDir, otherCfg.CertFile, otherCfg.KeyFile = t.TempDir(), "", ""
	other := New(otherCfg, Dependencies{})
	defer other.Shutdown()
	if err := other.StartScreen(); err != nil {
		t.Fatal(err)
	}
	wrong, err := client.NewScreenClient(other.screenConn.Addr().String(), response.SessionID, response.ScreenAuthToken, bookmarks.PinForAddr(addr))
	if wrong != nil {
		_ = wrong.Close()
	}
	var changed *client.ServerIdentityChangedError
	if !errors.As(err, &changed) {
		t.Fatalf("cross-plane identity mismatch was not rejected: %v", err)
	}
	// Reconnect using the disk-loaded TOFU pin, without accepting a new identity.
	reconnected, err := client.NewControlClient(addr, bookmarks.PinForAddr(addr))
	if err != nil {
		t.Fatal(err)
	}
	defer reconnected.Close()
	if _, err := reconnected.Authenticate("", "identity-reconnect"); err != nil {
		t.Fatal(err)
	}
	// Successful ML-DSA authentication must not relax later KEX admission.
	for _, ln := range []net.Listener{srv.controlConn, srv.screenConn} {
		cc := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: "localhost", CurvePreferences: []tls.CurveID{tls.X25519}}
		conn, err := (&tls.Dialer{NetDialer: &net.Dialer{Timeout: 2 * time.Second}, Config: cc}).DialContext(t.Context(), "tcp", ln.Addr().String())
		if conn != nil {
			_ = conn.Close()
		}
		if err == nil {
			t.Fatal("post-authentication classical reconnect admitted")
		}
	}
	requireFileEquals(t, certPath, certBefore)
	requireFileEquals(t, keyPath, keyBefore)
	if err := control.Send(&pb.ControlMessage{Ping: &pb.Ping{}}); err != nil {
		t.Fatal(err)
	}
	t.Log("persisted identity: app control authentication/media-key delivery, server-accepted screen auth, TOFU save/reload/reconnect and cross-plane mismatch rejection passed")
}
