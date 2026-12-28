// Package engine adapts the shared in-process transport and packet adapter.
package engine

type Platform interface {
	ProtectSocket(int64) error
	PhysicalDNSServers() string
}

type Engine interface {
	Check() error
	Reconnect() error
	Refresh(string) error
	TrySwitch(string) bool
	// TryBetter moves to a healthy endpoint configured ahead of the active one, leaving out
	// endpoints of the given kind, and returns its ID, or an empty string.
	TryBetter(skipKind string) string
	ResetEndpointHistory()
	EndpointHistory() string
	HEVConfig() string
	ActiveEndpoint() string
	TxBytes() int64
	RxBytes() int64
	Close() error
}
