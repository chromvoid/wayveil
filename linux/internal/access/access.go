package access

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"wayveil/linux/internal/profile"
)

// Failure carries only a machine code, never an invitation or a credential.
type Failure struct {
	Code string
}

func (f Failure) Error() string { return f.Code }

func (f Failure) Terminal() bool {
	switch f.Code {
	case "unauthorized", "access_expired", "access_revoked", "access_inactive":
		return true
	}
	return false
}

var invitationToken = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func IsInvitationLink(text string) bool {
	input := strings.TrimSpace(text)
	return strings.HasPrefix(input, "https://") || strings.HasPrefix(input, "wayveil://invite")
}

func ParseInvitation(text string) (string, error) {
	invalid := Failure{Code: "invalid_invitation"}
	if len(utf16.Encode([]rune(text))) > 2048 {
		return "", invalid
	}
	input := strings.TrimSpace(text)
	u, err := url.Parse(input)
	if err != nil || u.User != nil || u.RawQuery != "" || u.ForceQuery {
		return "", invalid
	}
	https := strings.HasPrefix(input, "https://") && u.Host == "link.chromvoid.com" && (u.Path == "" || u.Path == "/")
	app := strings.HasPrefix(input, "wayveil://") && u.Host == "invite" && u.Path == ""
	_, token, fragment := strings.Cut(input, "#")
	if (!https && !app) || !fragment || !invitationToken.MatchString(token) {
		return "", invalid
	}
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(decoded) != 32 {
		return "", invalid
	}
	return token, nil
}

type DeviceAccess struct {
	Installation string `json:"installation"`
	Token        string `json:"token"`
	Invitation   string `json:"invitation"`
	Device       string `json:"device"`
	Node         string `json:"node"`
	// Pinned marks Node as the user's explicit choice; otherwise Node is the last node that worked.
	Pinned bool `json:"pinned"`
}

// Pending is persisted before enrollment so a lost response cannot consume another device slot.
func Pending(invitation string) (DeviceAccess, error) {
	secret := func() (string, error) {
		var data [32]byte
		if _, err := rand.Read(data[:]); err != nil {
			return "", Failure{Code: "network_error"}
		}
		return base64.RawURLEncoding.EncodeToString(data[:]), nil
	}
	installation, err := secret()
	if err != nil {
		return DeviceAccess{}, err
	}
	token, err := secret()
	return DeviceAccess{Installation: installation, Token: token, Invitation: invitation}, err
}

func (a DeviceAccess) Enrolled(id string) DeviceAccess {
	a.Device, a.Invitation = id, ""
	return a
}

// Select pins a node the user chose.
func (a DeviceAccess) Select(id string) DeviceAccess {
	a.Node, a.Pinned = id, true
	return a
}

// Current records the node in use without pinning it.
func (a DeviceAccess) Current(id string) DeviceAccess {
	a.Node, a.Pinned = id, false
	return a
}

// Relay is a dial address for reaching this node with its Hysteria2 credentials.
type Relay struct {
	ID     string `json:"id"`
	Server string `json:"server"`
	Port   int    `json:"server_port"`
}

type CatalogNode struct {
	ID        string
	Name      string
	Profile   *profile.Profile
	ExpiresAt int64
	Location  string
	PortMbps  int
	Endpoints []json.RawMessage
	Relays    []Relay
	// A missing Online value comes from an older controller or cache and is treated as online.
	Online        *bool
	OnlineDevices *int
}

// RouteTier is zero for an endpoint from a legacy catalog or one without a known route.
func RouteTier(raw json.RawMessage) int {
	var endpoint struct {
		Tier int `json:"route_tier"`
	}
	if json.Unmarshal(raw, &endpoint) != nil || endpoint.Tier < 1 || endpoint.Tier > 4 {
		return 0
	}
	return endpoint.Tier
}

func RankedEndpoints(points []json.RawMessage) bool {
	for _, point := range points {
		if RouteTier(point) != 0 {
			return true
		}
	}
	return false
}

func (n CatalogNode) Ready() bool { return n.Profile != nil }

// Relay returns the unique usable dial address for id, or a zero Relay.
func (n CatalogNode) Relay(id string) Relay {
	var selected Relay
	for _, relay := range n.Relays {
		if relay.ID != id {
			continue
		}
		if selected.ID != "" || !profile.ValidRelayAddress(relay.Server, relay.Port) {
			return Relay{}
		}
		selected = relay
	}
	return selected
}

// Status JSON can cross the future IPC boundary without tickets or endpoint credentials.
func (n CatalogNode) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Ready     bool   `json:"ready"`
		ExpiresAt int64  `json:"expires_at"`
		Location  string `json:"location"`
		PortMbps  int    `json:"port_mbps"`
	}{n.ID, n.Name, n.Ready(), n.ExpiresAt, n.Location, n.PortMbps})
}

type Catalog struct {
	Label     string        `json:"label"`
	ExpiresAt int64         `json:"expires_at"`
	Nodes     []CatalogNode `json:"nodes"`
	Device    string        `json:"device_id"`
}

func (c Catalog) Selected(id string) *CatalogNode {
	for i := range c.Nodes {
		if c.Nodes[i].ID == id {
			return &c.Nodes[i]
		}
	}
	for i := range c.Nodes {
		if c.Nodes[i].Ready() {
			return &c.Nodes[i]
		}
	}
	return nil
}

func ParseCatalog(data []byte) (Catalog, error) {
	invalid := Failure{Code: "network_error"}
	var document struct {
		Grant *struct {
			Label     *string `json:"label"`
			ExpiresAt *int64  `json:"expires_at"`
		} `json:"grant"`
		Nodes  *[]json.RawMessage `json:"nodes"`
		Device *string            `json:"device_id"`
	}
	if json.Unmarshal(data, &document) != nil || document.Grant == nil || document.Grant.Label == nil ||
		document.Grant.ExpiresAt == nil || document.Nodes == nil || document.Device == nil {
		return Catalog{}, invalid
	}
	catalog := Catalog{Label: *document.Grant.Label, ExpiresAt: *document.Grant.ExpiresAt,
		Device: *document.Device, Nodes: make([]CatalogNode, 0, len(*document.Nodes))}
	ids := make(map[string]bool)
	for _, raw := range *document.Nodes {
		var fields struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			Ready         *bool  `json:"ready"`
			Location      string `json:"location"`
			PortMbps      int    `json:"port_mbps"`
			Online        *bool  `json:"online"`
			OnlineDevices *int   `json:"online_devices"`
		}
		if json.Unmarshal(raw, &fields) != nil || fields.Ready == nil || ids[fields.ID] {
			return Catalog{}, invalid
		}
		ids[fields.ID] = true
		node := CatalogNode{ID: fields.ID, Name: fields.Name, Location: fields.Location,
			PortMbps: fields.PortMbps, Endpoints: []json.RawMessage{}, Online: fields.Online, OnlineDevices: fields.OnlineDevices}
		if *fields.Ready {
			var ready struct {
				Server       string            `json:"server"`
				Port         *int              `json:"server_port"`
				Ticket       string            `json:"ticket"`
				ObfsPassword string            `json:"obfs_password"`
				ServerName   string            `json:"server_name"`
				Certificate  string            `json:"certificate"`
				Endpoints    []json.RawMessage `json:"endpoints"`
				Relays       []Relay           `json:"relays"`
			}
			if json.Unmarshal(raw, &ready) != nil || ready.Port == nil {
				return Catalog{}, invalid
			}
			candidate := profile.Profile{Name: fields.Name, Server: ready.Server, Port: *ready.Port,
				Password: ready.Ticket, ObfsPassword: ready.ObfsPassword, ServerName: ready.ServerName, Certificate: ready.Certificate}
			if candidate.Validate() != nil {
				return Catalog{}, invalid
			}
			parts := strings.Split(ready.Ticket, ".")
			if len(parts) < 2 {
				return Catalog{}, invalid
			}
			payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
			var claims struct {
				ExpiresAt *int64 `json:"exp"`
			}
			if err != nil || json.Unmarshal(payload, &claims) != nil || claims.ExpiresAt == nil {
				return Catalog{}, invalid
			}
			node.Profile, node.ExpiresAt = &candidate, *claims.ExpiresAt
			node.Relays = ready.Relays
			if ready.Endpoints != nil {
				node.Endpoints = ready.Endpoints
			}
		}
		catalog.Nodes = append(catalog.Nodes, node)
	}
	return catalog, nil
}

func CachedConnection(access *DeviceAccess, catalog *Catalog, failure Failure, now int64) *CatalogNode {
	if (failure.Code != "network_error" && failure.Code != "try_again_later") || access == nil || catalog == nil ||
		access.Device == "" || catalog.Device != access.Device || (catalog.ExpiresAt != 0 && catalog.ExpiresAt <= now) {
		return nil
	}
	node := catalog.Selected(access.Node)
	if node == nil || !node.Ready() {
		node = nil
		for i := range catalog.Nodes {
			if catalog.Nodes[i].Ready() {
				node = &catalog.Nodes[i]
				break
			}
		}
	}
	if node != nil && node.Ready() && node.ExpiresAt > now+60 {
		return node
	}
	return nil
}

// Candidates lists the ready nodes with valid tickets in connection order: the saved node first, then the catalog's order.
type Candidates struct {
	Nodes []CatalogNode
	// Node is the saved node; Pinned reports that the user chose it.
	Node   string
	Pinned bool
	// Cached reports that refresh failed and the nodes come from the saved catalog.
	Cached bool
}

func candidates(access *DeviceAccess, catalog Catalog, validAfter int64) Candidates {
	result := Candidates{Nodes: []CatalogNode{}}
	if access != nil {
		result.Node, result.Pinned = access.Node, access.Pinned
	}
	for _, node := range catalog.Nodes {
		if !node.Ready() || node.ExpiresAt <= validAfter {
			continue
		}
		if node.ID == result.Node {
			result.Nodes = append([]CatalogNode{node}, result.Nodes...)
		} else {
			result.Nodes = append(result.Nodes, node)
		}
	}
	return result
}

// CachedCandidates applies the conditions of CachedConnection to every node of the saved catalog.
func CachedCandidates(access *DeviceAccess, catalog *Catalog, failure Failure, now int64) Candidates {
	if (failure.Code != "network_error" && failure.Code != "try_again_later") || access == nil || catalog == nil ||
		access.Device == "" || catalog.Device != access.Device || (catalog.ExpiresAt != 0 && catalog.ExpiresAt <= now) {
		return Candidates{Nodes: []CatalogNode{}}
	}
	result := candidates(access, *catalog, now+60)
	result.Cached = true
	return result
}

func ShouldRenewTicket(ticketExpiresAt, expiresAt, now int64) bool {
	return ticketExpiresAt-now <= 300 && expiresAt > ticketExpiresAt
}

// AwaitManagedConnection retries connection while access is activating or the controller is unreachable,
// for at most 90 seconds. Nil clock functions use monotonic wall time and a context-cancellable timer.
func AwaitManagedConnection[T any](ctx context.Context, connection func(context.Context) (T, error),
	now func() time.Time, wait func(context.Context, time.Duration) error) (T, error) {
	var none T
	if now == nil {
		now = time.Now
	}
	if wait == nil {
		wait = func(ctx context.Context, duration time.Duration) error {
			timer := time.NewTimer(duration)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		}
	}
	bounded, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	deadline := now().Add(90 * time.Second)
	failure := Failure{Code: "activating"}
	timeout := func() (T, error) {
		if ctx.Err() != nil {
			return none, ctx.Err()
		}
		if failure.Code == "activating" {
			failure.Code = "server_not_ready"
		}
		return none, failure
	}
	for now().Before(deadline) {
		if ctx.Err() != nil {
			return none, ctx.Err()
		}
		node, err := connection(bounded)
		if ctx.Err() != nil {
			return none, ctx.Err()
		}
		if bounded.Err() != nil || !now().Before(deadline) {
			break
		}
		if err == nil {
			return node, nil
		}
		if !errors.As(err, &failure) || (failure.Code != "activating" && failure.Code != "network_error") {
			return none, err
		}
		remaining := deadline.Sub(now())
		if remaining <= 0 {
			break
		}
		if err := wait(bounded, min(3*time.Second, remaining)); err != nil {
			if bounded.Err() != nil {
				return timeout()
			}
			return none, err
		}
	}
	return timeout()
}
