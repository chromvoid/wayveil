//go:build windows

package daemon

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"wayveil/linux/internal/access"
	"wayveil/linux/internal/testutil"
	"wayveil/linux/internal/tunnel"
)

func TestWindowsServePeerCredentials(t *testing.T) {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token); err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	session, err := tokenUint32(token, windows.TokenSessionId)
	if err != nil {
		t.Fatal(err)
	}
	directory := testutil.SocketDirectory(t)
	service, err := NewService(Options{Store: access.NewStore(filepath.Join(directory, "state")), Tunnel: tunnel.NewFake()})
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		peer Peer
		err  error
	}
	peers := make(chan result, 1)
	ready := make(chan error, 1)
	logs := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	path := filepath.Join(directory, "peer.sock")
	go func() {
		stopped <- Serve(ctx, service, path, ServerOptions{
			Logger: log.New(logs, "", 0),
			Peer: func(conn *net.UnixConn) (Peer, error) {
				peer, err := PeerCredentials(conn)
				peers <- result{peer, err}
				return peer, err
			},
			Authorize: func(context.Context, Peer) (bool, string) { return true, "session" },
			Ready: func() {
				ready <- testutil.AllowSocketUser(path)
			},
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-stopped:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
			want := fmt.Sprintf("sid=%s session=%d pid=%d", user.User.Sid.String(), session, os.Getpid())
			if line := logs.String(); !strings.Contains(line, want) || strings.Contains(line, "uid=") {
				t.Errorf("Authorization log = %q, want %q without a Unix UID", line, want)
			}
		case <-time.After(6 * time.Second):
			t.Error("The service did not stop after cancellation.")
		}
	})
	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("Prepare the test socket: %v", err)
		}
	case err := <-stopped:
		stopped <- err
		t.Fatalf("The service stopped before listening: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("The service did not listen.")
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	select {
	case got := <-peers:
		if got.err != nil || got.peer.PID != uint32(os.Getpid()) || got.peer.SID != user.User.Sid.String() || got.peer.SessionID != session {
			t.Fatalf("credentials = %+v, error = %v; want pid=%d sid=%s session=%d", got.peer, got.err, os.Getpid(), user.User.Sid.String(), session)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("The service did not inspect its client's credentials.")
	}
}
