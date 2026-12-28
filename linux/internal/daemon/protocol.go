// Package daemon owns the service and its credential-free local API.
package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"

	"wayveil/linux/internal/access"
	"wayveil/linux/internal/profile"
	"wayveil/linux/internal/routing"
	"wayveil/linux/internal/tunnel"
)

const MaxLineBytes = 64 * 1024
const MaxClients = 32

type ProfileSummary struct {
	Name   string `json:"name"`
	Server string `json:"server"`
}

type AccessSummary struct {
	Pending   bool `json:"pending"`
	Activated bool `json:"activated"`
}

type NodeSummary struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Location        string `json:"location"`
	PortMbps        int    `json:"port_mbps"`
	Ready           bool   `json:"ready"`
	TicketExpiresAt int64  `json:"ticket_expires_at"`
}

type CatalogSummary struct {
	Label     string        `json:"label"`
	ExpiresAt int64         `json:"expires_at"`
	Nodes     []NodeSummary `json:"nodes"`
}

type State struct {
	Phase        string          `json:"phase"`
	Error        *string         `json:"error"`
	Mode         string          `json:"mode"`
	Profile      *ProfileSummary `json:"profile"`
	Access       AccessSummary   `json:"access"`
	Catalog      *CatalogSummary `json:"catalog"`
	SelectedNode string          `json:"selected_node"`
	// NodeSelection is "pinned" while the user's chosen node is pinned, and "auto" while the service chooses nodes.
	NodeSelection string       `json:"node_selection"`
	Loading       bool         `json:"loading"`
	AccessError   *string      `json:"access_error"`
	Stats         tunnel.Stats `json:"stats"`
	Version       string       `json:"version"`
}

type RPCError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return e.Code + ": " + e.Message }

var messages = map[string]string{
	"invalid_request":         "Invalid request fields or message length.",
	"unknown_method":          "Unknown method.",
	"forbidden":               "This user is not authorized to control Wayveil.",
	"too_many_clients":        "The service already has 32 clients.",
	"unavailable":             "Cannot reach the Wayveil service.",
	"invalid_invitation":      "Invalid invitation link.",
	"already_activated":       "Access is already activated. Remove it before activating another invitation.",
	"disconnect_first":        "Disconnect before changing access or the static profile.",
	"device_limit_reached":    "The access device limit has been reached.",
	"installation_conflict":   "This installation conflicts with an existing activation.",
	"credential_conflict":     "The access credentials conflict with an existing activation.",
	"unauthorized":            "Access is no longer authorized.",
	"access_expired":          "Access has expired.",
	"access_inactive":         "Access is inactive.",
	"access_revoked":          "Access has been revoked.",
	"activating":              "Waiting for a server to become ready.",
	"server_not_ready":        "The server did not become ready in time.",
	"node_unavailable":        "The selected node is unavailable.",
	"try_again_later":         "Too many requests. Try again later.",
	"other_vpn_active":        "Another VPN is active.",
	"network_error":           "The access service could not be reached. Try again.",
	"invalid_profile":         "Invalid profile. Check the server, credentials, and TLS settings.",
	"profile_too_large":       "The profile is too large.",
	"unsupported_profile":     "Unsupported profile fields. Import a Wayveil profile.",
	"tls_required":            "TLS verification is required.",
	"unsupported_fingerprint": "Certificate fingerprint links are not supported.",
	"unsupported_options":     "The profile uses unsupported options.",
	"profile_required":        "Activate access or import a profile first.",
	"tunnel_unavailable":      tunnel.ErrWindowsNotReady.Error(),
	"permission_denied":       "The service requires CAP_NET_ADMIN and permission to mark sockets.",
	"routing_conflict":        "The Wayveil routing table or rule priorities are already in use.",
	"dns_conflict":            "Another interface already routes all DNS queries through its DNS servers.",
	"rp_filter_strict":        "Strict reverse-path filtering blocked the VPN transport.",
	"ipv6_disabled":           "IPv6 is disabled or unavailable. The tunnel requires IPv4 and IPv6 support.",
	"start_failed":            "The tunnel could not be started.",
	"tunnel_failed":           "The tunnel has stopped unexpectedly.",
	"invalid_document":        "Invalid routing document.",
	"format_unsupported":      "Unsupported routing document format.",
	"invalid_version":         "Invalid routing document version.",
	"invalid_category":        "Invalid routing category.",
	"invalid_domain":          "Invalid routing domain.",
	"duplicate_entry":         "The routing domain is already present.",
	"conflicting_entry":       "The routing domain has a conflicting rule.",
	"too_many_entries":        "Too many routing entries.",
	"too_large":               "The routing document is too large.",
	"tld_not_allowed":         "A top-level domain cannot be used as a personal exception.",
}

// ErrorCode never forwards backend messages, OS errors, or unknown error codes.
func ErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var rpc *RPCError
	var failure access.Failure
	var route *routing.Failure
	code := "network_error"
	switch {
	case errors.As(err, &rpc):
		code = rpc.Code
	case errors.As(err, &failure):
		code = failure.Code
	case errors.As(err, &route):
		code = route.Code
	case errors.Is(err, tunnel.ErrWindowsNotReady):
		code = "tunnel_unavailable"
	case errors.Is(err, tunnel.ErrPermissionDenied):
		code = "permission_denied"
	case errors.Is(err, tunnel.ErrRoutingConflict):
		code = "routing_conflict"
	case errors.Is(err, tunnel.ErrDNSConflict):
		code = "dns_conflict"
	case errors.Is(err, tunnel.ErrRPFilterStrict):
		code = "rp_filter_strict"
	case errors.Is(err, tunnel.ErrIPv6Disabled):
		code = "ipv6_disabled"
	case errors.Is(err, profile.ErrInvalid):
		code = "invalid_profile"
	case errors.Is(err, profile.ErrTooLarge):
		code = "profile_too_large"
	case errors.Is(err, profile.ErrUnsupported):
		code = "unsupported_profile"
	case errors.Is(err, profile.ErrTLSRequired):
		code = "tls_required"
	case errors.Is(err, profile.ErrFingerprint):
		code = "unsupported_fingerprint"
	case errors.Is(err, profile.ErrUnsupportedOptions):
		code = "unsupported_options"
	}
	if _, ok := messages[code]; !ok {
		return "network_error"
	}
	return code
}

func rpcError(code string) *RPCError {
	message, ok := messages[code]
	if !ok {
		code, message = "network_error", messages["network_error"]
	}
	return &RPCError{Code: code, Message: message}
}

func safeError(err error) *RPCError { return rpcError(ErrorCode(err)) }

// DecodeParams accepts exactly one JSON object with only the declared fields.
func DecodeParams(raw json.RawMessage, target any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !utf8.Valid(raw) {
		return rpcError("invalid_request")
	}
	// encoding/json also matches Go field names and case variants; the wire API does not.
	if value := reflect.TypeOf(target); value != nil && value.Kind() == reflect.Pointer && value.Elem().Kind() == reflect.Struct {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return rpcError("invalid_request")
		}
		allowed := make(map[string]bool)
		for index := 0; index < value.Elem().NumField(); index++ {
			field := value.Elem().Field(index)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name != "" && name != "-" {
				allowed[name] = true
			}
		}
		for name := range fields {
			if !allowed[name] {
				return rpcError("invalid_request")
			}
		}
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(target) != nil || d.Decode(new(any)) != io.EOF {
		return rpcError("invalid_request")
	}
	return nil
}

type request struct {
	ID     *int64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type response struct {
	ID     *int64    `json:"id"`
	Result any       `json:"result,omitempty"`
	Error  *RPCError `json:"error,omitempty"`
}

type stateEvent struct {
	Event string `json:"event"`
	State State  `json:"state"`
}
