package access

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
	"wayveil/linux/internal/winnet"
)

var DefaultStateDirectory = func() string {
	directory, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		panic(fmt.Errorf("Could not locate ProgramData: %w", err))
	}
	return filepath.Join(directory, "Wayveil", "state")
}()

func openStateFile(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	// Readers must allow atomic replacement of the state file while they hold it open.
	handle, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

func replaceStateFile(temporary, path string) error {
	source, err := windows.UTF16PtrFromString(temporary)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: temporary, New: path, Err: err}
	}
	target, err := filepath.Abs(path)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: temporary, New: path, Err: err}
	}
	name, err := windows.UTF16FromString(target)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: temporary, New: path, Err: err}
	}
	handle, err := windows.CreateFile(source, windows.DELETE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: temporary, New: path, Err: err}
	}
	defer windows.CloseHandle(handle)
	type renameInfo struct {
		Flags          uint32
		RootDirectory  windows.Handle
		FileNameLength uint32
		FileName       [1]uint16
	}
	buffer := make([]byte, int(unsafe.Offsetof(renameInfo{}.FileName))+len(name)*2)
	info := (*renameInfo)(unsafe.Pointer(&buffer[0]))
	// POSIX semantics preserve existing readers while atomically replacing their directory entry.
	info.Flags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS
	info.FileNameLength = uint32((len(name) - 1) * 2)
	copy(unsafe.Slice(&info.FileName[0], len(name)), name)
	if err := windows.SetFileInformationByHandle(handle, windows.FileRenameInfoEx, &buffer[0], uint32(len(buffer))); err != nil {
		return &os.LinkError{Op: "rename", Old: temporary, New: path, Err: err}
	}
	return nil
}

func defaultTransport(store *Store) *http.Transport {
	return protectedTransport(protectAccessSocket, physicalDNS(store))
}

// physicalDNS lists the DNS servers of the physical interface.
func physicalDNS(*Store) func() []string {
	return func() []string {
		link, err := winnet.PhysicalInterface(windows.AF_UNSPEC)
		if err != nil {
			return nil
		}
		servers, _ := winnet.DNSServers(link)
		return servers
	}
}

func (s *Store) syncDirectory() error {
	// FlushFileBuffers does not support directory handles; writes sync the file.
	return nil
}
