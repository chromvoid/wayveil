package daemon

import (
	"context"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	wtsAPI                     = windows.NewLazySystemDLL("wtsapi32.dll")
	wtsQuerySessionInformation = wtsAPI.NewProc("WTSQuerySessionInformationW")
	wtsFreeMemory              = wtsAPI.NewProc("WTSFreeMemory")
)

func (a Authorizer) Authorize(ctx context.Context, peer Peer) (bool, string) {
	if a.GroupMember != nil {
		peer.WayveilGroup = a.GroupMember(peer)
	}
	console, active := activeConsoleSession()
	if a.LocalSession != nil {
		console, active = peer.SessionID, a.LocalSession(ctx, peer.SessionID)
	}
	return authorizeWindows(peer, console, active)
}

func activeConsoleSession() (uint32, bool) {
	session := windows.WTSGetActiveConsoleSessionId()
	if session == ^uint32(0) {
		return session, false
	}
	var data *uint32
	var size uint32
	const wtsConnectState = 8
	ok, _, _ := wtsQuerySessionInformation.Call(0, uintptr(session), wtsConnectState, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&size)))
	if ok == 0 {
		return session, false
	}
	defer wtsFreeMemory.Call(uintptr(unsafe.Pointer(data)))
	return session, data != nil && size == uint32(unsafe.Sizeof(*data)) && *data == windows.WTSActive
}
