//go:build !windows

package daemon

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestAuthorize(t *testing.T) {
	for _, test := range []struct {
		name    string
		uid     uint32
		group   bool
		session bool
		allowed bool
		reason  string
	}{
		{"root", 0, false, false, true, "root"},
		{"group", 1000, true, false, true, "group"},
		{"active session", 1000, false, true, true, "session"},
		{"foreign user", 1001, false, false, false, "forbidden"},
	} {
		t.Run(test.name, func(t *testing.T) {
			a := Authorizer{
				GroupMember: func(peer Peer) bool { return test.group },
				LocalSession: func(ctx context.Context, uid uint32) bool {
					if uid != test.uid {
						t.Fatalf("session lookup uid = %d", uid)
					}
					return test.session
				},
			}
			allowed, reason := a.Authorize(context.Background(), Peer{UID: test.uid})
			if allowed != test.allowed || reason != test.reason {
				t.Fatalf("Authorize = %t, %q", allowed, reason)
			}
		})
	}
}

func TestActiveLocalSession(t *testing.T) {
	for _, test := range []struct {
		name       string
		list       string
		properties string
		err        error
		want       bool
	}{
		{"local", "7\n", "Active=yes\nRemote=no\nSeat=seat0\nUser=1000\n", nil, true},
		{"remote", "7\n", "Active=yes\nRemote=yes\nSeat=seat0\nUser=1000\n", nil, false},
		{"inactive", "7\n", "Active=no\nRemote=no\nSeat=seat0\nUser=1000\n", nil, false},
		{"no seat", "7\n", "Active=yes\nRemote=no\nUser=1000\n", nil, false},
		{"seat disappeared", "7\n", "Active=yes\nRemote=no\nSeat=\nUser=1000\n", nil, false},
		{"foreign user", "7\n", "Active=yes\nRemote=no\nSeat=seat0\nUser=1001\n", nil, false},
		{"missing remote", "7\n", "Active=yes\nSeat=seat0\nUser=1000\n", nil, false},
		{"no sessions", "", "", nil, false},
		{"unavailable", "", "", errors.New("not available"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			got := activeLocalSession(context.Background(), 1000, func(ctx context.Context, args ...string) ([]byte, error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("logind command has no deadline")
				}
				calls++
				if calls == 1 {
					if !slices.Equal(args, []string{"show-user", "--no-pager", "--property=Sessions", "--value", "--", "1000"}) {
						t.Fatalf("unexpected command: %q", args)
					}
					return []byte(test.list), test.err
				}
				if !slices.Equal(args, []string{"show-session", "--no-pager", "--property=Active", "--property=Remote", "--property=Seat", "--property=User", "--", "7"}) {
					t.Fatalf("unexpected command: %q", args)
				}
				return []byte(test.properties), test.err
			})
			if got != test.want {
				t.Fatalf("activeLocalSession = %t after %d commands", got, calls)
			}
		})
	}
}

func TestPeerCredentials(t *testing.T) {
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(t.TempDir(), "peer.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := net.DialUnix("unix", nil, listener.Addr().(*net.UnixAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	peer, err := PeerCredentials(server)
	if runtime.GOOS != "linux" {
		if err == nil || !strings.Contains(err.Error(), "Linux") {
			t.Fatalf("non-Linux credentials error = %v", err)
		}
		return
	}
	if err != nil || peer.UID != uint32(os.Getuid()) || peer.GID != uint32(os.Getgid()) || peer.PID != uint32(os.Getpid()) {
		t.Fatalf("credentials = %+v, error = %v", peer, err)
	}
}
