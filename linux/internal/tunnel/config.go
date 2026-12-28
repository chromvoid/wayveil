// Package tunnel builds core configuration without starting a tunnel.
package tunnel

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"

	"wayveil/linux/internal/access"
	"wayveil/linux/internal/profile"
)

func Create(p profile.Profile, rules json.RawMessage, endpoints []json.RawMessage, preferredEndpoint *string) ([]byte, error) {
	return create(p, "RUSSIAN_DIRECT", rules, endpoints, preferredEndpoint, "")
}

func CreateGateway(p profile.Profile, endpoints []json.RawMessage, preferredEndpoint *string, relay string) ([]byte, error) {
	return create(p, "ALL", json.RawMessage(`{}`), endpoints, preferredEndpoint, relay)
}

func create(p profile.Profile, routing string, rules json.RawMessage, endpoints []json.RawMessage, preferredEndpoint *string, relay string) ([]byte, error) {
	var rulesObject map[string]json.RawMessage
	if json.Unmarshal(rules, &rulesObject) != nil || rulesObject == nil {
		return nil, errors.New("Invalid routing rules object.")
	}
	profileJSON, err := p.ToJSON()
	if err != nil {
		return nil, err
	}
	config := struct {
		Profile   json.RawMessage   `json:"profile"`
		Routing   string            `json:"routing"`
		Rules     json.RawMessage   `json:"rules"`
		Endpoints []json.RawMessage `json:"endpoints,omitempty"`
		Preferred *string           `json:"preferred_endpoint,omitempty"`
		// Adaptive makes the core order attempts by each endpoint's history and keep the CDN
		// endpoints as the last fallback.
		Adaptive bool   `json:"adaptive_endpoints,omitempty"`
		Relay    string `json:"gateway_relay,omitempty"`
	}{Relay: relay, Profile: profileJSON, Routing: routing, Rules: rules}
	if len(endpoints) > 0 {
		config.Endpoints = endpoints
		config.Preferred = preferredEndpoint
		config.Adaptive = !access.RankedEndpoints(endpoints)
		if !config.Adaptive && preferredEndpoint != nil && access.RouteTier(endpoints[0]) != 0 {
			if !slices.ContainsFunc(endpoints, func(raw json.RawMessage) bool {
				var point struct{ ID string }
				return json.Unmarshal(raw, &point) == nil && point.ID == *preferredEndpoint &&
					access.RouteTier(raw) == access.RouteTier(endpoints[0])
			}) {
				config.Preferred = nil
			}
		}
	}
	return json.Marshal(config)
}

// EndpointsChanged ignores renewed passwords but preserves every other field and fallback order.
func EndpointsChanged(current, replacement []json.RawMessage) (bool, error) {
	withoutTickets := func(endpoints []json.RawMessage) ([]map[string]any, error) {
		values := make([]map[string]any, 0, len(endpoints))
		for _, raw := range endpoints {
			var endpoint map[string]any
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			if err := decoder.Decode(&endpoint); err != nil {
				return nil, err
			}
			if endpoint == nil {
				return nil, errors.New("Invalid endpoint object.")
			}
			delete(endpoint, "password")
			values = append(values, endpoint)
		}
		return values, nil
	}
	a, err := withoutTickets(current)
	if err != nil {
		return false, err
	}
	b, err := withoutTickets(replacement)
	if err != nil {
		return false, err
	}
	return !reflect.DeepEqual(a, b), nil
}

// UDPRetryInterval is measured in milliseconds, matching the stored attempt time.
const UDPRetryInterval int64 = 6 * 60 * 60 * 1000

func ShouldRetryUDP(activeKind string, hasHysteria2 bool, lastAttempt *int64, now int64) bool {
	return ShouldRetryUDPWithInterval(activeKind, hasHysteria2, lastAttempt, now, UDPRetryInterval)
}

func ShouldRetryUDPWithInterval(activeKind string, hasHysteria2 bool, lastAttempt *int64, now, interval int64) bool {
	return activeKind != "hysteria2" && hasHysteria2 && (lastAttempt == nil || now-*lastAttempt >= interval)
}

type EndpointPreferences struct {
	networkKey func() string
	read       func(string) (string, bool)
	write      func(string, string) error
}

func NewEndpointPreferences(networkKey func() string, read func(string) (string, bool), write func(string, string) error) *EndpointPreferences {
	return &EndpointPreferences{networkKey: networkKey, read: read, write: write}
}

func (p *EndpointPreferences) CaptureNetworkKey() string { return p.networkKey() }

func (p *EndpointPreferences) Preferred(nodeID, networkKey string) (string, bool) {
	return p.read(nodeID + "/" + networkKey)
}

func (p *EndpointPreferences) Remember(nodeID, networkKey, endpointID, kind string, now int64) error {
	key := nodeID + "/" + networkKey
	if previous, ok := p.read(key); !ok || previous != endpointID {
		if err := p.write(key, endpointID); err != nil {
			return err
		}
		if kind != "hysteria2" {
			return p.RecordUDPAttempt(nodeID, networkKey, now)
		}
	}
	return nil
}

func (p *EndpointPreferences) LastUDPAttempt(nodeID, networkKey string) *int64 {
	value, ok := p.read(nodeID + "/" + networkKey + "/udp_attempt")
	if !ok {
		return nil
	}
	attempt, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return nil
	}
	return &attempt
}

func (p *EndpointPreferences) RecordUDPAttempt(nodeID, networkKey string, now int64) error {
	return p.write(nodeID+"/"+networkKey+"/udp_attempt", strconv.FormatInt(now, 10))
}
