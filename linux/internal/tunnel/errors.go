package tunnel

import "errors"

var (
	ErrWindowsNotReady  = errors.New("The VPN tunnel on Windows is not ready yet.")
	ErrPermissionDenied = errors.New("permission_denied")
	ErrRoutingConflict  = errors.New("routing_conflict")
	ErrDNSConflict      = errors.New("dns_conflict")
	ErrRPFilterStrict   = errors.New("rp_filter_strict")
	ErrIPv6Disabled     = errors.New("ipv6_disabled")
)
