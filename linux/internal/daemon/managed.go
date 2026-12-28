package daemon

import (
	"context"
	"encoding/json"
	"time"

	"wayveil/linux/internal/access"
	"wayveil/linux/internal/tunnel"
)

// ManagedConnection shares transport preferences and renewal decisions across managed clients.
type ManagedConnection struct {
	// Store holds transport preferences. A gateway forced to one relay leaves it nil.
	Store    *access.Store
	Tunnel   tunnel.Tunnel
	Now      func() time.Time
	UDPRetry time.Duration
	// A gateway's local Hysteria2 relay still needs periodic direct UDP probes.
	FallbackRelay string
}

func (m ManagedConnection) preferences() (*tunnel.EndpointPreferences, error) {
	if m.Store == nil {
		return nil, nil
	}
	values, err := m.Store.ReadEndpointPreferences()
	if err != nil {
		return nil, err
	}
	networkKey := func() string { return "other" }
	if aware, ok := m.Tunnel.(interface{ NetworkKey() string }); ok {
		networkKey = aware.NetworkKey
	}
	return tunnel.NewEndpointPreferences(networkKey, func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}, func(key, value string) error {
		values[key] = value
		return m.Store.SaveEndpointPreferences(values)
	}), nil
}

func (m ManagedConnection) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m ManagedConnection) Preferred(nodeID string) (*string, error) {
	p, err := m.preferences()
	if err != nil || p == nil {
		return nil, err
	}
	if value, ok := p.Preferred(nodeID, p.CaptureNetworkKey()); ok && value != "" {
		return &value, nil
	}
	return nil, nil
}

func ConnectionPhase(t tunnel.Tunnel) string {
	if observed, ok := t.(interface{ Reconnecting() bool }); ok && observed.Reconnecting() {
		return "reconnecting"
	}
	return "connected"
}

func EndpointKind(node *access.CatalogNode, id string) string {
	if node == nil {
		return ""
	}
	for _, raw := range node.Endpoints {
		var endpoint struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		}
		if json.Unmarshal(raw, &endpoint) == nil && endpoint.ID == id {
			return endpoint.Kind
		}
	}
	return ""
}

func (m ManagedConnection) retryKind(node *access.CatalogNode, id string) string {
	if m.FallbackRelay != "" && id == m.FallbackRelay {
		return "relay"
	}
	return EndpointKind(node, id)
}

func (m ManagedConnection) Remember(node *access.CatalogNode) {
	if node == nil || ConnectionPhase(m.Tunnel) == "reconnecting" {
		return
	}
	stats := m.Tunnel.Stats()
	if stats.ActiveEndpoint == nil {
		return
	}
	p, err := m.preferences()
	if err != nil || p == nil {
		return
	}
	_ = p.Remember(node.ID, p.CaptureNetworkKey(), *stats.ActiveEndpoint, m.retryKind(node, *stats.ActiveEndpoint), m.now().UnixMilli())
}

func (m ManagedConnection) LastUDPAttempt(nodeID string) *int64 {
	p, err := m.preferences()
	if err != nil || p == nil {
		return nil
	}
	return p.LastUDPAttempt(nodeID, p.CaptureNetworkKey())
}

func (m ManagedConnection) RetryUDP(ctx context.Context, node *access.CatalogNode) (bool, error) {
	switcher, ok := m.Tunnel.(interface {
		TryUDP(context.Context, string) (bool, error)
	})
	if !ok || node == nil || ConnectionPhase(m.Tunnel) == "reconnecting" {
		return false, nil
	}
	stats := m.Tunnel.Stats()
	if stats.ActiveEndpoint == nil {
		return false, nil
	}
	udpID := ""
	for _, raw := range node.Endpoints {
		var endpoint struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		}
		if json.Unmarshal(raw, &endpoint) == nil && endpoint.Kind == "hysteria2" && endpoint.ID != m.FallbackRelay {
			udpID = endpoint.ID
			break
		}
	}
	p, err := m.preferences()
	if err != nil || p == nil {
		return false, err
	}
	key, now := p.CaptureNetworkKey(), m.now().UnixMilli()
	interval := m.UDPRetry.Milliseconds()
	if m.UDPRetry == 0 {
		interval = tunnel.UDPRetryInterval
	}
	if !tunnel.ShouldRetryUDPWithInterval(m.retryKind(node, *stats.ActiveEndpoint), udpID != "", p.LastUDPAttempt(node.ID, key), now, interval) {
		return false, nil
	}
	if err := p.RecordUDPAttempt(node.ID, key, now); err != nil {
		return false, err
	}
	switched, err := switcher.TryUDP(ctx, udpID)
	if switched && err == nil {
		m.Remember(node)
	}
	return switched, err
}

// ManagedRestart ignores renewed tickets until the active ticket is due for renewal.
func ManagedRestart(node, replacement access.CatalogNode, now int64) (bool, error) {
	changed, err := ManagedConfigurationChanged(node, replacement)
	if err != nil {
		return false, err
	}
	return changed || access.ShouldRenewTicket(node.ExpiresAt, replacement.ExpiresAt, now), nil
}

func ManagedConfigurationChanged(node, replacement access.CatalogNode) (bool, error) {
	changed, err := tunnel.EndpointsChanged(node.Endpoints, replacement.Endpoints)
	if err != nil {
		return false, err
	}
	p, q := *node.Profile, *replacement.Profile
	p.Password, q.Password = "", ""
	return changed || p != q || node.ID != replacement.ID, nil
}
