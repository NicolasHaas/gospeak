package server

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"testing"
	"time"

	"github.com/NicolasHaas/gospeak/pkg/client"
	gospeakCrypto "github.com/NicolasHaas/gospeak/pkg/crypto"
	"github.com/NicolasHaas/gospeak/pkg/datastore"
	"github.com/NicolasHaas/gospeak/pkg/protocol"
	"github.com/NicolasHaas/gospeak/pkg/protocol/pb"
)

func TestRequiredHybridListeners(t *testing.T) {
	cfg := configuredReloadFixture(t, time.Now())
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
					if state.CurveID != group || state.Version != tls.VersionTLS13 || state.DidResume != (attempt == 1) {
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
	control, err := client.NewControlClient(srv.controlConn.Addr().String(), pin)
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
	if err := control.Send(&pb.ControlMessage{Ping: &pb.Ping{}}); err != nil {
		t.Fatal(err)
	}
	t.Log("app control authentication/media-key delivery and screen auth write succeeded on actual listeners")
}
