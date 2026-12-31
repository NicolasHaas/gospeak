package server

import (
	"bytes"
	"net"
	"testing"
	"time"

	gospeakCrypto "github.com/NicolasHaas/gospeak/pkg/crypto"
	"github.com/NicolasHaas/gospeak/pkg/model"
	"github.com/NicolasHaas/gospeak/pkg/protocol"
	pb "github.com/NicolasHaas/gospeak/pkg/protocol/pb"
)

func TestMediaCipherAuthenticationAndScreenShare(t *testing.T) {
	for _, choice := range []string{"default", "aes128", "aes256", "chacha20"} {
		t.Run(choice, func(t *testing.T) {
			srv, st, handler := newTestServerWithConfig(t, func(cfg *Config) {
				*cfg = DefaultConfig()
				cfg.AllowNoToken = true
				cfg.EnableScreenShare = true
				cfg.DataDir = t.TempDir()
				cfg.ControlAddr, cfg.VoiceAddr, cfg.ScreenAddr = "127.0.0.1:0", "127.0.0.1:0", "127.0.0.1:0"
				if choice != "default" {
					cfg.MediaCipher = choice
				}
			})
			runDone := make(chan error, 1)
			go func() { runDone <- srv.Run() }()
			defer func() {
				srv.Shutdown()
				if err := <-runDone; err != nil {
					t.Errorf("Run: %v", err)
				}
			}()
			deadline := time.Now().Add(5 * time.Second)
			for {
				srv.listenerMu.Lock()
				ready := srv.screenConn != nil
				srv.listenerMu.Unlock()
				if ready {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("media server did not start")
				}
				time.Sleep(time.Millisecond)
			}
			suite, keySize := choice, 32
			switch choice {
			case "default":
				suite = "aes256"
			case "aes128":
				keySize = 16
			}
			key := srv.voiceKey
			voiceCipher, err := gospeakCrypto.NewMediaCipher(suite, key)
			if err != nil {
				t.Fatal(err)
			}
			serverConn, clientConn := newControlPipe()
			done := make(chan struct{})
			go func() { srv.handleControlConn(handler, serverConn, st); close(done) }()
			defer func() { _ = clientConn.Close(); <-done; srv.Shutdown() }()
			if err := protocol.WriteControlMessage(clientConn, &pb.ControlMessage{AuthRequest: &pb.AuthRequest{
				Username: "suite-" + suite, MediaCiphers: []string{"aes128", "aes256", "chacha20"},
			}}); err != nil {
				t.Fatal(err)
			}
			response, err := protocol.ReadControlMessage(clientConn)
			if err != nil || response.AuthResponse == nil {
				t.Fatalf("auth response: %#v, %v", response, err)
			}
			if response.AuthResponse.MediaCipher != suite || len(response.AuthResponse.EncryptionKey) != keySize || !bytes.Equal(response.AuthResponse.EncryptionKey, key) {
				t.Fatal("server did not bind selected suite and key to auth response")
			}
			session := mustCreateSession(t, srv.sessions, 2, "voice", model.RoleUser)
			remote := &net.UDPAddr{IP: net.ParseIP("192.0.2.10"), Port: 40000}
			registration, err := protocol.MarshalVoiceRegistration(session.ID, 1, session.VoiceRegistrationKey)
			if err != nil || !registerVoiceForTest(t, srv, registration, remote, time.Now()) {
				t.Fatalf("voice registration: %v", err)
			}
			srv.channels.Join(session.ID, 7)
			srv.sessions.SetChannel(session.ID, 7)
			voice := &protocol.VoicePacket{SessionID: session.ID, SeqNum: 1, ChannelID: 7}
			voice.Payload = voiceCipher.Encrypt(voice.SessionID, voice.SeqNum, voice.MarshalHeader(), []byte("opus"))
			if channel, ok := srv.acceptVoicePacket(voice, remote); !ok || channel != 7 {
				t.Fatal("selected voice AEAD was not accepted")
			}
			started, err := srv.screenShare.Start(1, response.AuthResponse.SessionID, 1, "sharer", 640, 480)
			if err != nil {
				t.Fatal(err)
			}
			if started.MediaCipher != suite || len(started.EncryptionKey) != keySize || bytes.Equal(started.EncryptionKey, key) {
				t.Fatal("screen suite or per-share key is wrong")
			}
			cipher, err := gospeakCrypto.NewMediaCipher(started.MediaCipher, started.EncryptionKey)
			if err != nil {
				t.Fatal(err)
			}
			pkt := &protocol.ScreenPacket{SessionID: started.SessionID, SeqNum: 1}
			pkt.Payload = cipher.Encrypt(pkt.SessionID, pkt.SeqNum, pkt.MarshalHeader(), []byte("frame"))
			if !srv.screenShare.AcceptFrame(started.SessionID, pkt, 0) {
				t.Fatal("selected screen AEAD did not authenticate")
			}
		})
	}
}

func TestMediaCipherMismatchRejectsBeforeProvisioning(t *testing.T) {
	for _, offered := range [][]string{nil, {"aes128"}, {"AES256"}} {
		srv, st, handler := newTestServerWithConfig(t, func(cfg *Config) {
			*cfg = DefaultConfig()
			cfg.AllowNoToken = true
		})
		serverConn, clientConn := newControlPipe()
		done := make(chan struct{})
		go func() { srv.handleControlConn(handler, serverConn, st); close(done) }()
		if err := protocol.WriteControlMessage(clientConn, &pb.ControlMessage{AuthRequest: &pb.AuthRequest{
			Username: "mismatch", MediaCiphers: offered,
		}}); err != nil {
			t.Fatal(err)
		}
		response, err := protocol.ReadControlMessage(clientConn)
		if err != nil || response.ErrorResponse == nil || response.AuthResponse != nil {
			t.Fatalf("mismatch accepted: %#v %v", response, err)
		}
		_ = clientConn.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("rejected control session did not close")
		}
		if srv.sessions.Count() != 0 {
			t.Fatal("mismatch provisioned a session")
		}
		if users, err := st.NonTx().ListUsers(); err != nil || len(users) != 0 {
			t.Fatalf("mismatch provisioned users: count=%d err=%v", len(users), err)
		}
		srv.Shutdown()
	}
}
