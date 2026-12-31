package server

import (
	"bytes"
	"io"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/NicolasHaas/gospeak/pkg/datastore"
	"github.com/NicolasHaas/gospeak/pkg/model"
	"github.com/NicolasHaas/gospeak/pkg/protocol"
	pb "github.com/NicolasHaas/gospeak/pkg/protocol/pb"
)

type nopConn struct{}

func (c *nopConn) Read(_ []byte) (int, error)         { return 0, io.EOF }
func (c *nopConn) Write(p []byte) (int, error)        { return len(p), nil }
func (c *nopConn) Close() error                       { return nil }
func (c *nopConn) LocalAddr() net.Addr                { return &net.IPAddr{} }
func (c *nopConn) RemoteAddr() net.Addr               { return &net.IPAddr{} }
func (c *nopConn) SetDeadline(_ time.Time) error      { return nil }
func (c *nopConn) SetReadDeadline(_ time.Time) error  { return nil }
func (c *nopConn) SetWriteDeadline(_ time.Time) error { return nil }

type closeTrackingConn struct {
	nopConn
	once   sync.Once
	closed chan struct{}
}

type bufferConn struct {
	nopConn
	buffer bytes.Buffer
}

func (c *bufferConn) Read(p []byte) (int, error)  { return c.buffer.Read(p) }
func (c *bufferConn) Write(p []byte) (int, error) { return c.buffer.Write(p) }

func newCloseTrackingConn() *closeTrackingConn {
	return &closeTrackingConn{closed: make(chan struct{})}
}

func (c *closeTrackingConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func newTestServer(t *testing.T) (*Server, datastore.DataProviderFactory, *ControlHandler) {
	return newTestServerWithConfig(t, nil)
}

func newTestServerWithConfig(t *testing.T, configure func(*Config)) (*Server, datastore.DataProviderFactory, *ControlHandler) {
	t.Helper()
	cfg := DefaultConfig()
	// Historical control and media fixtures advertise aes128 and use 16-byte keys.
	cfg.MediaCipher = "aes128"
	if configure != nil {
		configure(&cfg)
	}
	cfg.DBPath = filepath.Join(t.TempDir(), "gospeak.db")
	st, err := datastore.NewProviderFactory(cfg.DBPath)
	if err != nil {
		t.Fatalf("Could not start datastore: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close datastore: %v", err)
		}
	})
	srv := New(cfg, Dependencies{Store: st})
	handler := newControlHandler(srv, st)
	t.Cleanup(func() {
		handler.mu.RLock()
		clients := make([]*controlClient, 0, len(handler.connMap))
		for _, client := range handler.connMap {
			clients = append(clients, client)
		}
		handler.mu.RUnlock()
		for _, client := range clients {
			_ = client.Close()
		}
		srv.Shutdown()
	})
	return srv, st, handler
}

func registerTestConn(handler *ControlHandler, sessionID uint32) *closeTrackingConn {
	conn := newCloseTrackingConn()
	handler.setConn(sessionID, conn)
	return conn
}

func requireClosed(t *testing.T, conn *closeTrackingConn) {
	t.Helper()
	select {
	case <-conn.closed:
	case <-time.After(time.Second):
		t.Fatal("connection was not closed")
	}
}

func TestHandleJoinLeaveChannel(t *testing.T) {
	srv, st, handler := newTestServer(t)
	conn := &bufferConn{}

	ch := model.NewChannel()
	if err := st.NonTx().CreateChannel(ch); err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}

	session := mustCreateSession(t, srv.sessions, 1, "johndoe", model.RoleUser)

	srv.handleJoinChannel(handler, session.ID, &pb.JoinChannelRequest{ChannelID: ch.ID}, st, conn)
	response, err := protocol.ReadControlMessage(conn)
	if err != nil {
		t.Fatalf("ReadControlMessage: %v", err)
	}
	if response.ChannelJoinResponse == nil || !response.ChannelJoinResponse.Success || response.ChannelJoinResponse.ChannelID != ch.ID {
		t.Fatalf("join response = %#v, want successful response for channel %d", response, ch.ID)
	}
	joinedChannel := srv.channels.ChannelOf(session.ID)
	if joinedChannel != ch.ID {
		t.Fatalf("JoinChannel: expected channel %d got %d", ch.ID, joinedChannel)
	}

	snap, ok := srv.sessions.GetSnapshot(session.ID)
	if !ok {
		t.Fatalf("GetSnapshot: missing session")
	}
	if snap.ChannelID != ch.ID {
		t.Fatalf("JoinChannel: session channel mismatch want=%d got=%d", ch.ID, snap.ChannelID)
	}

	srv.handleLeaveChannel(handler, session.ID, st, conn)
	leftChannel := srv.channels.ChannelOf(session.ID)
	if leftChannel != 0 {
		t.Fatalf("LeaveChannel: expected channel 0 got %d", leftChannel)
	}

	snap, ok = srv.sessions.GetSnapshot(session.ID)
	if !ok {
		t.Fatalf("GetSnapshot: missing session")
	}
	if snap.ChannelID != 0 {
		t.Fatalf("LeaveChannel: session channel mismatch want=0 got=%d", snap.ChannelID)
	}
}

func TestHandleJoinChannelEnforcesSessionScope(t *testing.T) {
	srv, st, handler := newTestServer(t)
	scopedChannel := model.NewChannel()
	scopedChannel.Name = "scoped"
	if err := st.NonTx().CreateChannel(scopedChannel); err != nil {
		t.Fatalf("CreateChannel(scoped): %v", err)
	}
	otherChannel := model.NewChannel()
	otherChannel.Name = "other"
	if err := st.NonTx().CreateChannel(otherChannel); err != nil {
		t.Fatalf("CreateChannel(other): %v", err)
	}

	session := mustCreateScopedSession(t, srv.sessions, 1, "scoped-user", model.RoleUser, scopedChannel.ID)
	rejection := &bufferConn{}
	srv.handleJoinChannel(handler, session.ID, &pb.JoinChannelRequest{ChannelID: otherChannel.ID}, st, rejection)
	response, err := protocol.ReadControlMessage(rejection)
	if err != nil {
		t.Fatalf("ReadControlMessage: %v", err)
	}
	if response.ChannelJoinResponse == nil || response.ChannelJoinResponse.Success {
		t.Fatalf("out-of-scope join returned %#v, want rejection", response)
	}
	if got := srv.channels.ChannelOf(session.ID); got != 0 {
		t.Fatalf("out-of-scope join moved session to channel %d", got)
	}

	srv.handleJoinChannel(handler, session.ID, &pb.JoinChannelRequest{ChannelID: scopedChannel.ID}, st, &nopConn{})
	if got := srv.channels.ChannelOf(session.ID); got != scopedChannel.ID {
		t.Fatalf("scoped join moved session to channel %d, want %d", got, scopedChannel.ID)
	}
}

func TestHandleUserState(t *testing.T) {
	srv, st, handler := newTestServer(t)

	session := mustCreateSession(t, srv.sessions, 1, "johndoe", model.RoleUser)

	srv.handleUserState(handler, session.ID, &pb.UserStateUpdate{Muted: true, Deafened: true}, st)

	snap, ok := srv.sessions.GetSnapshot(session.ID)
	if !ok {
		t.Fatalf("GetSnapshot: missing session")
	}
	if !snap.Muted || !snap.Deafened {
		t.Fatalf("HandleUserState: expected muted/deafened true, got muted=%t deafened=%t", snap.Muted, snap.Deafened)
	}
}

func TestHandleKickUserClosesEverySession(t *testing.T) {
	srv, st, handler := newTestServer(t)
	adminUser, err := st.NonTx().CreateUser("admin", model.RoleAdmin)
	if err != nil {
		t.Fatalf("CreateUser(admin): %v", err)
	}
	targetUser, err := st.NonTx().CreateUser("target", model.RoleUser)
	if err != nil {
		t.Fatalf("CreateUser(target): %v", err)
	}
	admin := mustCreateSession(t, srv.sessions, adminUser.ID, adminUser.Username, adminUser.Role)
	targetOne := mustCreateSession(t, srv.sessions, targetUser.ID, targetUser.Username, targetUser.Role)
	targetTwo := mustCreateSession(t, srv.sessions, targetUser.ID, targetUser.Username, targetUser.Role)
	connOne := registerTestConn(handler, targetOne.ID)
	connTwo := registerTestConn(handler, targetTwo.ID)

	srv.handleKickUser(handler, admin.ID, &pb.KickUserRequest{UserID: targetUser.ID, Reason: "test"}, st, &nopConn{})

	requireClosed(t, connOne)
	requireClosed(t, connTwo)
}

func TestHandleBanUserClosesEverySession(t *testing.T) {
	srv, st, handler := newTestServer(t)
	adminUser, err := st.NonTx().CreateUser("admin", model.RoleAdmin)
	if err != nil {
		t.Fatalf("CreateUser(admin): %v", err)
	}
	targetUser, err := st.NonTx().CreateUser("target", model.RoleUser)
	if err != nil {
		t.Fatalf("CreateUser(target): %v", err)
	}
	admin := mustCreateSession(t, srv.sessions, adminUser.ID, adminUser.Username, adminUser.Role)
	targetOne := mustCreateSession(t, srv.sessions, targetUser.ID, targetUser.Username, targetUser.Role)
	targetTwo := mustCreateSession(t, srv.sessions, targetUser.ID, targetUser.Username, targetUser.Role)
	connOne := registerTestConn(handler, targetOne.ID)
	connTwo := registerTestConn(handler, targetTwo.ID)

	srv.handleBanUser(handler, admin.ID, &pb.BanUserRequest{UserID: targetUser.ID, Reason: "test"}, st, &nopConn{})

	requireClosed(t, connOne)
	requireClosed(t, connTwo)
}

func TestBanCommittedDuringAuthenticationPreventsPreparedSessionActivation(t *testing.T) {
	srv, st, handler := newTestServer(t)
	adminUser, err := st.NonTx().CreateUser("admin-race", model.RoleAdmin)
	if err != nil {
		t.Fatalf("CreateUser(admin): %v", err)
	}
	targetUser, err := st.NonTx().CreateUser("target-race", model.RoleUser)
	if err != nil {
		t.Fatalf("CreateUser(target): %v", err)
	}
	admin := mustCreateSession(t, srv.sessions, adminUser.ID, adminUser.Username, adminUser.Role)
	reservation, err := srv.sessions.Reserve(targetUser.ID, "127.0.0.1")
	if err != nil {
		t.Fatalf("Reserve(target): %v", err)
	}
	defer reservation.Release()
	prepared, err := reservation.Prepare(targetUser.Username, targetUser.Role, 0)
	if err != nil {
		t.Fatalf("Prepare(target): %v", err)
	}

	srv.beginSessionBanCheck(targetUser.ID)
	srv.handleBanUser(handler, admin.ID, &pb.BanUserRequest{UserID: targetUser.ID, Reason: "race"}, st, &nopConn{})
	session, banned := srv.activateAfterBanCheck(targetUser.ID, reservation, false, nil)
	if !banned || session != nil {
		t.Fatalf("activation = (%#v, banned=%t), want rejected as banned", session, banned)
	}
	if _, ok := srv.sessions.GetSnapshot(prepared.ID); ok {
		t.Fatalf("prepared session %d became visible after concurrent ban", prepared.ID)
	}
	if len(srv.sessionBanChecks) != 0 || len(srv.sessionBanPending) != 0 {
		t.Fatalf("ban coordination state leaked: checks=%v pending=%v", srv.sessionBanChecks, srv.sessionBanPending)
	}
}

func TestBanStartedDuringActivationClosesAtomicallyRegisteredConnection(t *testing.T) {
	srv, st, handler := newTestServer(t)
	adminUser, err := st.NonTx().CreateUser("admin-register-race", model.RoleAdmin)
	if err != nil {
		t.Fatalf("CreateUser(admin): %v", err)
	}
	targetUser, err := st.NonTx().CreateUser("target-register-race", model.RoleUser)
	if err != nil {
		t.Fatalf("CreateUser(target): %v", err)
	}
	admin := mustCreateSession(t, srv.sessions, adminUser.ID, adminUser.Username, adminUser.Role)
	reservation, err := srv.sessions.Reserve(targetUser.ID, "127.0.0.1")
	if err != nil {
		t.Fatalf("Reserve(target): %v", err)
	}
	defer reservation.Release()
	if _, err := reservation.Prepare(targetUser.Username, targetUser.Role, 0); err != nil {
		t.Fatalf("Prepare(target): %v", err)
	}

	conn := newCloseTrackingConn()
	registered := make(chan struct{})
	releaseActivation := make(chan struct{})
	activationDone := make(chan struct{})
	srv.beginSessionBanCheck(targetUser.ID)
	go func() {
		defer close(activationDone)
		session, banned := srv.activateAfterBanCheck(targetUser.ID, reservation, false, func(session *model.Session) {
			handler.setConn(session.ID, conn)
			close(registered)
			<-releaseActivation
		})
		if banned || session == nil {
			t.Errorf("activation = (%#v, banned=%t), want active", session, banned)
		}
	}()
	<-registered

	banStarted := make(chan struct{})
	banDone := make(chan struct{})
	go func() {
		close(banStarted)
		srv.handleBanUser(handler, admin.ID, &pb.BanUserRequest{UserID: targetUser.ID, Reason: "registration race"}, st, &nopConn{})
		close(banDone)
	}()
	<-banStarted
	close(releaseActivation)
	<-activationDone
	<-banDone
	requireClosed(t, conn)
}

func TestHandleSetUserRoleUpdatesEverySession(t *testing.T) {
	srv, st, handler := newTestServer(t)
	adminUser, err := st.NonTx().CreateUser("admin", model.RoleAdmin)
	if err != nil {
		t.Fatalf("CreateUser(admin): %v", err)
	}
	targetUser, err := st.NonTx().CreateUser("target", model.RoleAdmin)
	if err != nil {
		t.Fatalf("CreateUser(target): %v", err)
	}
	admin := mustCreateSession(t, srv.sessions, adminUser.ID, adminUser.Username, adminUser.Role)
	targetOne := mustCreateSession(t, srv.sessions, targetUser.ID, targetUser.Username, targetUser.Role)
	targetTwo := mustCreateSession(t, srv.sessions, targetUser.ID, targetUser.Username, targetUser.Role)

	srv.handleSetUserRole(handler, admin.ID, &pb.SetUserRoleRequest{TargetUserID: targetUser.ID, NewRole: model.RoleUser.String()}, st, &nopConn{})

	for _, sessionID := range []uint32{targetOne.ID, targetTwo.ID} {
		snapshot, ok := srv.sessions.GetSnapshot(sessionID)
		if !ok {
			t.Fatalf("session %d not found", sessionID)
		}
		if snapshot.Role != model.RoleUser {
			t.Errorf("session %d role = %s, want %s", sessionID, snapshot.Role, model.RoleUser)
		}
	}

	responseConn := &bufferConn{}
	srv.handleCreateToken(targetTwo.ID, &pb.CreateTokenRequest{Role: model.RoleUser.String()}, st, responseConn)
	response, err := protocol.ReadControlMessage(responseConn)
	if err != nil {
		t.Fatalf("ReadControlMessage: %v", err)
	}
	if response.ErrorResponse == nil || response.ErrorResponse.Code != 30 {
		t.Fatalf("demoted second session received %#v, want permission error", response)
	}
}
