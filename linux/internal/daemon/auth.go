package daemon

import "context"

type Peer struct {
	PID uint32
	UID uint32
	GID uint32

	SID           string
	SessionID     uint32
	Administrator bool
	Elevated      bool
	LocalSystem   bool
	WayveilGroup  bool
}

// Authorizer checks each accepted connection against current local authority.
// Nil checks use the current platform's group and local-session authority.
type Authorizer struct {
	GroupMember  func(Peer) bool
	LocalSession func(context.Context, uint32) bool
}

// authorizeWindows uses only the facts collected from the peer token and console.
func authorizeWindows(peer Peer, consoleSession uint32, consoleActive bool) (bool, string) {
	if peer.LocalSystem || peer.Administrator && peer.Elevated {
		return true, "root"
	}
	if peer.WayveilGroup {
		return true, "group"
	}
	if consoleActive && consoleSession != ^uint32(0) && peer.SessionID == consoleSession {
		return true, "session"
	}
	return false, "forbidden"
}
