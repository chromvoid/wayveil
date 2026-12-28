package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"

	"wayveil/linux/internal/access"
)

var DefaultSocket = filepath.Join(filepath.Dir(access.DefaultStateDirectory), "wayveil.sock")

const unixReparseTag = 0x80000023 // IO_REPARSE_TAG_AF_UNIX

func lockFile(file *os.File) error {
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
}

func socketAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, windows.WSAECONNREFUSED)
}

type attributeTagInfo struct {
	Attributes uint32
	ReparseTag uint32
}

func fileTag(handle windows.Handle) (attributeTagInfo, error) {
	var info attributeTagInfo
	err := windows.GetFileInformationByHandleEx(handle, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	return info, err
}

func openMetadata(path string, access uint32) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
}

func isSocket(path string, info os.FileInfo) bool {
	if info.Mode()&os.ModeSocket != 0 {
		return true
	}
	handle, err := openMetadata(path, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(handle)
	tag, err := fileTag(handle)
	return err == nil && tag.ReparseTag == unixReparseTag
}

func prepareSocketDirectory(path string) error { return os.MkdirAll(path, 0755) }

func setSocketPermissions(path string) error {
	handle, err := openMetadata(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	tag, err := fileTag(handle)
	if err != nil {
		return err
	}
	if tag.ReparseTag != unixReparseTag {
		return errors.New("The service socket is not an AF_UNIX socket.")
	}
	return setDACL(handle, "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FRFW;;;IU)")
}

func setDACL(handle windows.Handle, sddl string) error {
	descriptor, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	return windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

// PrepareDirectories takes control of pre-existing directories before opening any state or socket.
func PrepareDirectories(stateDirectory, socket string) error {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	// Backup reads existing security descriptors; restore permits assigning SYSTEM as owner.
	for _, name := range []string{"SeBackupPrivilege", "SeRestorePrivilege", "SeTakeOwnershipPrivilege"} {
		namePtr, err := windows.UTF16PtrFromString(name)
		if err != nil {
			return err
		}
		var privileges windows.Tokenprivileges
		privileges.PrivilegeCount = 1
		if err := windows.LookupPrivilegeValue(nil, namePtr, &privileges.Privileges[0].Luid); err != nil {
			return err
		}
		privileges.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
		var previous windows.Tokenprivileges
		var size uint32
		if err := windows.AdjustTokenPrivileges(token, false, &privileges, uint32(unsafe.Sizeof(previous)), &previous, &size); err != nil {
			return err
		}
		defer windows.AdjustTokenPrivileges(token, false, &previous, 0, nil, nil)
	}
	root := filepath.Dir(DefaultSocket)
	handle, err := secureDirectory(root, false)
	if err != nil {
		return fmt.Errorf("Secure the Wayveil directory: %w", err)
	}
	defer windows.CloseHandle(handle)
	if parent := filepath.Dir(socket); !samePath(parent, root) {
		parentHandle, err := secureDirectory(parent, false)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(parentHandle)
	}
	if err := secureExistingSocket(socket); err != nil {
		return err
	}
	if samePath(stateDirectory, root) || samePath(stateDirectory, filepath.Dir(socket)) {
		return errors.New("The state directory must be separate from the socket directory.")
	}
	state, err := secureDirectory(stateDirectory, true)
	if err != nil {
		return fmt.Errorf("Secure the Wayveil state directory: %w", err)
	}
	defer windows.CloseHandle(state)
	// The permanent lock file must be trusted before LockState opens it.
	if err := secureStateFile(filepath.Join(stateDirectory, "daemon.lock")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// PrepareStateFiles validates mutable state only while the caller holds the daemon lock.
func PrepareStateFiles(stateDirectory string) error {
	entries, err := os.ReadDir(stateDirectory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := secureStateFile(filepath.Join(stateDirectory, entry.Name())); err != nil {
			return fmt.Errorf("Secure the Wayveil state file %s: %w", entry.Name(), err)
		}
	}
	return nil
}

func trustedFileOwner(handle windows.Handle) (bool, error) {
	descriptor, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	owner, _, err := descriptor.Owner()
	if err != nil {
		return false, err
	}
	return owner != nil && (owner.IsWellKnown(windows.WinLocalSystemSid) || owner.IsWellKnown(windows.WinBuiltinAdministratorsSid)), nil
}

func secureExistingSocket(path string) error {
	handle, err := openMetadata(path, windows.READ_CONTROL|windows.WRITE_OWNER|windows.WRITE_DAC)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	trusted, err := trustedFileOwner(handle)
	if err != nil || trusted {
		return err
	}
	owner, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return err
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;SY)(A;;FA;;;BA)")
	if err != nil {
		return err
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	// Disable the impostor before refusing startup, including when its listener is still open.
	if err := windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		owner, nil, dacl, nil); err != nil {
		return err
	}
	return errors.New("An untrusted service socket was disabled. Remove it before restarting the service.")
}

func secureStateFile(path string) error {
	handle, err := openMetadata(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	tag, err := fileTag(handle)
	if err != nil {
		return err
	}
	if tag.Attributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return errors.New("State entries must be regular files without reparse points.")
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.NumberOfLinks != 1 {
		return errors.New("State files must not have additional hard links.")
	}
	trusted, err := trustedFileOwner(handle)
	if err != nil {
		return err
	}
	if !trusted {
		return errors.New("The state file has an untrusted owner.")
	}
	return setDACL(handle, "D:P(A;;FA;;;SY)(A;;FA;;;BA)")
}

func samePath(left, right string) bool {
	return strings.EqualFold(filepath.Clean(left), filepath.Clean(right))
}

func secureDirectory(path string, private bool) (windows.Handle, error) {
	if err := os.MkdirAll(path, 0700); err != nil {
		return windows.InvalidHandle, err
	}
	handle, err := openMetadata(path, windows.READ_CONTROL|windows.WRITE_OWNER|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return windows.InvalidHandle, err
	}
	fail := func(err error) (windows.Handle, error) {
		windows.CloseHandle(handle)
		return windows.InvalidHandle, err
	}
	tag, err := fileTag(handle)
	if err != nil {
		return fail(err)
	}
	if tag.Attributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || tag.Attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fail(errors.New("The service directory must be a directory without a reparse point."))
	}
	owner, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return fail(err)
	}
	if err := windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, owner, nil, nil, nil); err != nil {
		return fail(err)
	}
	dacl := "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
	if !private {
		dacl += "(A;;FRFX;;;BU)"
	}
	if err := setDACL(handle, dacl); err != nil {
		return fail(err)
	}
	return handle, nil
}
