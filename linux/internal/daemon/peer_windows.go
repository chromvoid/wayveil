package daemon

import (
	"errors"
	"net"
	"unsafe"

	"golang.org/x/sys/windows"
)

func PeerCredentials(conn *net.UnixConn) (Peer, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return Peer{}, err
	}
	var pid, size uint32
	var credentialErr error
	const sioAFUnixGetPeerPID = windows.IOC_OUT | windows.IOC_VENDOR | 256
	if err := raw.Control(func(fd uintptr) {
		credentialErr = windows.WSAIoctl(windows.Handle(fd), sioAFUnixGetPeerPID, nil, 0, (*byte)(unsafe.Pointer(&pid)), uint32(unsafe.Sizeof(pid)), &size, nil, 0)
	}); err != nil {
		return Peer{}, err
	}
	if credentialErr != nil {
		return Peer{}, credentialErr
	}
	// Windows AF_UNIX returns the PID but can leave the byte count at zero.
	if pid == 0 || size != 0 && size != uint32(unsafe.Sizeof(pid)) {
		return Peer{}, errors.New("The socket returned invalid peer credentials.")
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return Peer{}, err
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE, &token); err != nil {
		return Peer{}, err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return Peer{}, err
	}
	session, err := tokenUint32(token, windows.TokenSessionId)
	if err != nil {
		return Peer{}, err
	}
	elevated, err := tokenUint32(token, windows.TokenElevation)
	if err != nil {
		return Peer{}, err
	}
	// CheckTokenMembership requires an impersonation token, not the primary token.
	var membershipToken windows.Token
	if err := windows.DuplicateTokenEx(token, windows.TOKEN_QUERY, nil, windows.SecurityIdentification, windows.TokenImpersonation, &membershipToken); err != nil {
		return Peer{}, err
	}
	defer membershipToken.Close()
	administrators, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return Peer{}, err
	}
	admin, err := membershipToken.IsMember(administrators)
	if err != nil {
		return Peer{}, err
	}
	groupMember, err := tokenWayveilGroupMember(membershipToken)
	if err != nil {
		return Peer{}, err
	}
	sid := user.User.Sid.String()
	if sid == "" {
		return Peer{}, errors.New("The process token has no user SID.")
	}
	return Peer{
		PID: pid, SID: sid, SessionID: session,
		Administrator: admin, Elevated: elevated != 0,
		LocalSystem: user.User.Sid.IsWellKnown(windows.WinLocalSystemSid), WayveilGroup: groupMember,
	}, nil
}

func tokenUint32(token windows.Token, class uint32) (uint32, error) {
	var value, size uint32
	if err := windows.GetTokenInformation(token, class, (*byte)(unsafe.Pointer(&value)), uint32(unsafe.Sizeof(value)), &size); err != nil {
		return 0, err
	}
	if size != uint32(unsafe.Sizeof(value)) {
		return 0, errors.New("The process token returned invalid information.")
	}
	return value, nil
}

func tokenWayveilGroupMember(token windows.Token) (bool, error) {
	host, err := windows.ComputerName()
	if err != nil {
		return false, err
	}
	// Qualify the name so a domain group cannot substitute for the local group.
	sid, _, accountType, err := windows.LookupSID("", host+`\Wayveil`)
	if errors.Is(err, windows.ERROR_NONE_MAPPED) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if accountType != windows.SidTypeAlias {
		return false, nil
	}
	return token.IsMember(sid)
}
