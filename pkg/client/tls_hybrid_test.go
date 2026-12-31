package client

import (
	"context"
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/NicolasHaas/gospeak/pkg/protocol"
)

// Real client constructors against trusted loopback peers, not a media E2E test.
func TestRequiredHybridClients(t *testing.T) {
	for _, plane := range []string{"control", "screen"} {
		for _, group := range []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521, tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024} {
			t.Run(plane+"/"+group.String(), func(t *testing.T) {
				leaf, key := newTestCertificate(t, nil, nil, true, "localhost", time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
				cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{{Certificate: [][]byte{leaf.Raw}, PrivateKey: key}}}
				cfg.CurvePreferences = []tls.CurveID{group}
				ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
				if err != nil {
					t.Fatal(err)
				}
				type result struct {
					state tls.ConnectionState
					auth  bool
					err   error
				}
				done := make(chan result, 1)
				joined := make(chan struct{})
				go func() {
					defer close(joined)
					c, e := ln.Accept()
					if e != nil {
						done <- result{err: e}
						return
					}
					defer c.Close()
					_ = c.SetDeadline(time.Now().Add(5 * time.Second))
					tc := c.(*tls.Conn)
					e = tc.HandshakeContext(context.Background())
					r := result{state: tc.ConnectionState(), err: e}
					if e == nil {
						if plane == "screen" {
							a, e := protocol.ReadScreenAuth(c)
							r.auth = e == nil && a.Token == "synthetic-bearer"
						} else {
							m, e := protocol.ReadControlMessage(c)
							r.auth = e == nil && m.AuthRequest != nil && m.AuthRequest.Token == "synthetic-bearer"
						}
					}
					done <- r
				}()
				t.Cleanup(func() { _ = ln.Close(); <-joined })
				_, port, _ := net.SplitHostPort(ln.Addr().String())
				addr := net.JoinHostPort("localhost", port)
				if plane == "screen" {
					c, e := NewScreenClientContext(t.Context(), addr, 1, "synthetic-bearer", SPKIFingerprint(leaf))
					err = e
					if c != nil {
						_ = c.Close()
					}
				} else {
					c, e := NewControlClient(addr, SPKIFingerprint(leaf))
					err = e
					if c != nil {
						_, _ = c.Authenticate("synthetic-bearer", "hybrid-test")
						_ = c.Close()
					}
				}
				r := <-done
				classical := group == tls.X25519 || group == tls.CurveP256 || group == tls.CurveP384 || group == tls.CurveP521
				if classical {
					if err == nil || r.err == nil || r.auth {
						t.Fatalf("classical server admitted: client=%v peer=%v auth=%v group=%s", err, r.err, r.auth, r.state.CurveID)
					}
					t.Logf("classical server rejected before auth: %v", err)
					return
				}
				if err != nil || r.err != nil || !r.auth {
					t.Fatalf("hybrid exchange: client=%v peer=%v auth=%v", err, r.err, r.auth)
				}
				if r.state.CurveID != group {
					t.Fatalf("group=%s want=%s", r.state.CurveID, group)
				}
				t.Logf("TLS=%x group=%s cipher=%s auth=%v", r.state.Version, r.state.CurveID, tls.CipherSuiteName(r.state.CipherSuite), r.auth)
			})
		}
	}
}
