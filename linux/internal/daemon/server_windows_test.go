//go:build windows

package daemon

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"wayveil/linux/internal/access"
	"wayveil/linux/internal/testutil"
)

func TestWindowsLockState(t *testing.T) {
	directory := testutil.SocketDirectory(t)
	socket := filepath.Join(directory, "missing.sock")
	first, err := LockState(directory, socket)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if second, err := LockState(directory, socket); err == nil {
		second.Close()
		t.Fatal("A second daemon acquired the state lock.")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := LockState(directory, socket)
	if err != nil {
		t.Fatalf("Acquire the released lock: %v", err)
	}
	defer restarted.Close()
	store := access.NewStore(directory)
	stateFile := filepath.Join(directory, "endpoint-preferences.json")
	if err := store.SaveEndpointPreferences(map[string]string{"node": "old"}); err != nil {
		t.Fatal(err)
	}
	metadata, err := openMetadata(stateFile, windows.READ_CONTROL|windows.WRITE_DAC)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(metadata)
	if err := store.SaveEndpointPreferences(map[string]string{"node": "new"}); err != nil {
		t.Fatalf("Replace state while a metadata handle is open: %v", err)
	}
	if value, err := store.ReadEndpointPreferences(); err != nil || value["node"] != "new" {
		t.Fatalf("Replaced state = %v, error = %v", value, err)
	}
}

func TestWindowsPrecreatedFiles(t *testing.T) {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_ADJUST_PRIVILEGES, &token); err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if !token.IsElevated() || user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		t.Skip("Requires an elevated user account to reproduce files owned by an ordinary user.")
	}
	for _, name := range []string{"SeBackupPrivilege", "SeRestorePrivilege", "SeTakeOwnershipPrivilege"} {
		var privileges windows.Tokenprivileges
		privileges.PrivilegeCount = 1
		if err := windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr(name), &privileges.Privileges[0].Luid); err != nil {
			t.Fatal(err)
		}
		privileges.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
		var previous windows.Tokenprivileges
		var size uint32
		if err := windows.AdjustTokenPrivileges(token, false, &privileges, uint32(unsafe.Sizeof(previous)), &previous, &size); err != nil {
			t.Fatal(err)
		}
		defer windows.AdjustTokenPrivileges(token, false, &previous, 0, nil, nil)
	}
	administrators, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name     string
		socket   bool
		trusted  bool
		hardlink bool
		file     string
	}{
		{"untrusted live socket", true, false, false, "profile.json"},
		{"untrusted state lock", false, false, false, "daemon.lock"},
		{"trusted state with public ACL", false, true, false, "profile.json"},
		{"hardlinked state file", false, true, true, "profile.json"},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := testutil.SocketDirectory(t)
			originalSocket := DefaultSocket
			DefaultSocket = filepath.Join(directory, "wayveil.sock")
			defer func() { DefaultSocket = originalSocket }()
			state := filepath.Join(directory, "state")
			if err := os.Mkdir(state, 0700); err != nil {
				t.Fatal(err)
			}
			stateFile := filepath.Join(state, test.file)
			if err := os.WriteFile(stateFile, []byte("unmodified"), 0600); err != nil {
				t.Fatal(err)
			}
			owner := user.User.Sid
			if test.trusted {
				owner = administrators
			}
			var listener *net.UnixListener
			if test.socket {
				listener, err = net.ListenUnix("unix", &net.UnixAddr{Name: DefaultSocket, Net: "unix"})
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
			}
			paths := []string{stateFile}
			if test.socket {
				paths = append(paths, DefaultSocket)
			}
			for _, path := range paths {
				handle, err := openMetadata(path, windows.READ_CONTROL|windows.WRITE_OWNER|windows.WRITE_DAC)
				if err != nil {
					t.Fatal(err)
				}
				ownerErr := windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, owner, nil, nil, nil)
				sddl := "D:P(A;;FA;;;WD)"
				if path == DefaultSocket {
					sddl = "D:P(A;;FA;;;" + user.User.Sid.String() + ")"
				}
				aclErr := setDACL(handle, sddl)
				windows.CloseHandle(handle)
				if ownerErr != nil || aclErr != nil {
					t.Fatalf("Set the precreated file security: owner=%v ACL=%v", ownerErr, aclErr)
				}
			}
			if test.hardlink {
				if err := os.Link(stateFile, filepath.Join(directory, "outside.json")); err != nil {
					t.Fatal(err)
				}
			}
			allowed := test.trusted && !test.hardlink
			startupErr := PrepareDirectories(state, DefaultSocket)
			if startupErr == nil {
				var lock *os.File
				lock, startupErr = LockState(state, DefaultSocket)
				if startupErr == nil {
					defer lock.Close()
					startupErr = PrepareStateFiles(state)
				}
			}
			if (startupErr == nil) != allowed {
				t.Fatalf("Prepare service state = %v, allowed=%t", startupErr, allowed)
			}
			if test.socket || test.trusted {
				path := stateFile
				if test.socket {
					path = DefaultSocket
				}
				handle, err := openMetadata(path, windows.READ_CONTROL)
				if err != nil {
					t.Fatal(err)
				}
				descriptor, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
				windows.CloseHandle(handle)
				if err != nil {
					t.Fatal(err)
				}
				wantPrefix := "O:BAD:P"
				if test.socket {
					wantPrefix = "O:SYD:P"
				}
				prefix, aces, _ := strings.Cut(descriptor.String(), "(")
				wantACL := "A;;FA;;;SY)(A;;FA;;;BA)"
				if test.hardlink {
					wantACL = "A;;FA;;;WD)"
				}
				if !strings.HasPrefix(prefix, wantPrefix) || aces != wantACL {
					t.Fatalf("File security = %s, want a protected SYSTEM/Administrators ACL and owner %s", descriptor.String(), wantPrefix)
				}
			}
			if data, err := os.ReadFile(stateFile); err != nil || string(data) != "unmodified" {
				t.Fatalf("Precreated state changed: %q, %v", data, err)
			}
		})
	}
}
