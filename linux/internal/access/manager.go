package access

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

type State struct {
	Catalog *Catalog `json:"catalog"`
	Loading bool     `json:"loading"`
	Error   string   `json:"error,omitempty"`
}

type Manager struct {
	mu              sync.Mutex
	stateMu         sync.RWMutex
	state           State
	store           *Store
	client          *HTTPClient
	now             func() time.Time
	productNamePath string
	relayExit       string
	relayID         string
}

func NewManager(store *Store, client *HTTPClient) *Manager {
	if store == nil {
		store = NewStore("")
	}
	if client == nil {
		client = NewHTTPClient(defaultTransport(store))
	}
	m := &Manager{store: store, client: client, now: time.Now, productNamePath: "/sys/class/dmi/id/product_name"}
	_, m.state.Catalog, _ = store.readCatalog()
	return m
}

// NewGatewayManager keeps a relay pin from reusing a catalog superseded by a verified response.
func NewGatewayManager(store *Store, client *HTTPClient, exit, relay string) *Manager {
	m := NewManager(store, client)
	m.relayExit, m.relayID = exit, relay
	return m
}

func (m *Manager) pinnedRelay(c *Catalog) Relay {
	if node := c.Selected(m.relayExit); node != nil && node.ID == m.relayExit && node.Ready() {
		return node.Relay(m.relayID)
	}
	return Relay{}
}

func (m *Manager) invalidateWithdrawnRelay(previous, fresh *Catalog) {
	// Another client may have updated the shared cache since this manager loaded it.
	if _, stored, err := m.store.readCatalog(); err == nil {
		previous = stored
	}
	if previous == nil || previous.Device != fresh.Device {
		return
	}
	if old := m.pinnedRelay(previous); old.ID != "" && old != m.pinnedRelay(fresh) {
		_ = m.store.RemoveCatalog()
	}
}

// Snapshot returns an independent copy and remains available while a request is in flight.
func (m *Manager) Snapshot() State {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return cloneState(m.state)
}

func cloneState(state State) State {
	if state.Catalog == nil {
		return state
	}
	catalog := *state.Catalog
	catalog.Nodes = append([]CatalogNode{}, catalog.Nodes...)
	for i := range catalog.Nodes {
		node := &catalog.Nodes[i]
		if node.Online != nil {
			online := *node.Online
			node.Online = &online
		}
		if node.OnlineDevices != nil {
			devices := *node.OnlineDevices
			node.OnlineDevices = &devices
		}
		if node.Profile != nil {
			p := *node.Profile
			node.Profile = &p
		}
		node.Relays = append([]Relay(nil), node.Relays...)
		node.Endpoints = append([]json.RawMessage{}, node.Endpoints...)
		for j := range node.Endpoints {
			node.Endpoints[j] = append(json.RawMessage{}, node.Endpoints[j]...)
		}
	}
	state.Catalog = &catalog
	return state
}

func (m *Manager) setState(state State) {
	m.stateMu.Lock()
	m.state = cloneState(state)
	m.stateMu.Unlock()
}

func (m *Manager) Activate(ctx context.Context, text string) (Catalog, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Catalog{}, err
	}
	invitation, err := ParseInvitation(text)
	if err != nil {
		return Catalog{}, err
	}
	saved, err := m.store.ReadAccess()
	if err != nil {
		return Catalog{}, Failure{Code: "network_error"}
	}
	if saved != nil && (saved.Device != "" || saved.Invitation != invitation) {
		return Catalog{}, Failure{Code: "already_activated"}
	}
	if saved == nil {
		pending, err := Pending(invitation)
		if err != nil {
			return Catalog{}, err
		}
		if err := m.store.SaveAccess(pending); err != nil {
			return Catalog{}, Failure{Code: "network_error"}
		}
	}
	return m.refreshLocked(ctx)
}

func (m *Manager) Refresh(ctx context.Context) (Catalog, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refreshLocked(ctx)
}

// Select pins a node the user chose; an empty id returns to the automatic choice and keeps the saved node as the
// current one.
func (m *Manager) Select(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if id == "" {
		access, err := m.store.ReadAccess()
		if err != nil {
			return Failure{Code: "network_error"}
		}
		if access == nil {
			return Failure{Code: "node_unavailable"}
		}
		if access.Pinned {
			if err := m.store.SaveAccess(access.Current(access.Node)); err != nil {
				return Failure{Code: "network_error"}
			}
		}
		return nil
	}
	state := m.Snapshot()
	var selected *CatalogNode
	if state.Catalog != nil {
		selected = state.Catalog.Selected(id)
	}
	if selected == nil || selected.ID != id || !selected.Ready() {
		return Failure{Code: "node_unavailable"}
	}
	access, err := m.store.ReadAccess()
	if err != nil {
		return Failure{Code: "network_error"}
	}
	if access == nil {
		return Failure{Code: "node_unavailable"}
	}
	if err := m.store.SaveAccess(access.Select(id)); err != nil {
		return Failure{Code: "network_error"}
	}
	return nil
}

func (m *Manager) Connection(ctx context.Context) (CatalogNode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	catalog, err := m.refreshLocked(ctx)
	access, readErr := m.store.ReadAccess()
	if readErr != nil {
		return CatalogNode{}, Failure{Code: "network_error"}
	}
	if err != nil {
		var failure Failure
		if errors.As(err, &failure) {
			if node := CachedConnection(access, m.Snapshot().Catalog, failure, m.now().Unix()); node != nil {
				return *node, nil
			}
		}
		return CatalogNode{}, err
	}
	id := ""
	if access != nil {
		id = access.Node
	}
	node := catalog.Selected(id)
	if node == nil || !node.Ready() || node.ExpiresAt <= m.now().Unix() {
		return CatalogNode{}, Failure{Code: "activating"}
	}
	return *node, nil
}

// Candidates refreshes the catalog and lists the nodes a client may connect to; with the controller unreachable
// it lists the saved catalog under the conditions of CachedConnection.
func (m *Manager) Candidates(ctx context.Context) (Candidates, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	catalog, err := m.refreshLocked(ctx)
	access, readErr := m.store.ReadAccess()
	if readErr != nil {
		return Candidates{}, Failure{Code: "network_error"}
	}
	now := m.now().Unix()
	if err != nil {
		var failure Failure
		if errors.As(err, &failure) {
			if cached := CachedCandidates(access, m.Snapshot().Catalog, failure, now); len(cached.Nodes) > 0 {
				return cached, nil
			}
		}
		return Candidates{}, err
	}
	result := candidates(access, catalog, now)
	if len(result.Nodes) == 0 {
		return Candidates{}, Failure{Code: "activating"}
	}
	return result, nil
}

// SaveCurrent records the node in use without pinning it; a pinned node is left alone.
func (m *Manager) SaveCurrent(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	access, err := m.store.ReadAccess()
	if err != nil {
		return Failure{Code: "network_error"}
	}
	if access == nil || access.Pinned || access.Node == id {
		return nil
	}
	if err := m.store.SaveAccess(access.Current(id)); err != nil {
		return Failure{Code: "network_error"}
	}
	return nil
}

func (m *Manager) Remove(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	access, err := m.store.ReadAccess()
	if err != nil {
		return Failure{Code: "network_error"}
	}
	if access == nil {
		return nil
	}
	_, err = m.client.Request(ctx, http.MethodDelete, "/v1/devices/self", access.Token, nil)
	if err != nil {
		var failure Failure
		if !errors.As(err, &failure) || failure.Code != "unauthorized" {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.store.RemoveAccess(); err != nil {
		return Failure{Code: "network_error"}
	}
	m.setState(State{})
	return nil
}

func (m *Manager) refreshLocked(ctx context.Context) (catalog Catalog, err error) {
	if err := ctx.Err(); err != nil {
		return Catalog{}, err
	}
	previous := m.Snapshot().Catalog
	m.setState(State{Catalog: previous, Loading: true})
	var original *DeviceAccess
	defer func() {
		if err == nil {
			m.setState(State{Catalog: &catalog})
			return
		}
		state := State{Catalog: previous}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			m.setState(state)
			return
		}
		var failure Failure
		if !errors.As(err, &failure) {
			failure = Failure{Code: "network_error"}
			err = failure
		}
		state.Error = failure.Code
		if failure.Terminal() {
			state.Catalog = nil
			if original != nil {
				if _, matching := m.currentAccess(*original); matching == nil {
					_ = m.store.RemoveCatalog()
				}
			}
		}
		m.setState(state)
	}()
	access, err := m.store.ReadAccess()
	if err != nil {
		return Catalog{}, err
	}
	if access == nil {
		return Catalog{}, Failure{Code: "unauthorized"}
	}
	original = access
	if access.Device == "" {
		body := map[string]string{"invite_token": access.Invitation, "api_token": access.Token,
			"installation_id": access.Installation, "name": deviceName(m.productNamePath), "platform": "linux"}
		if version := m.client.AppVersion(); version != "" {
			body["app_version"] = version
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			return Catalog{}, err
		}
		data, err := m.client.Request(ctx, http.MethodPost, "/v1/devices/enroll", "", encoded)
		if err != nil {
			return Catalog{}, err
		}
		var response struct {
			Device *string `json:"device_id"`
		}
		if json.Unmarshal(data, &response) != nil || response.Device == nil {
			return Catalog{}, Failure{Code: "network_error"}
		}
		current, err := m.currentAccess(*access)
		if err != nil {
			return Catalog{}, err
		}
		enrolled := current.Enrolled(*response.Device)
		access = &enrolled
		if err := m.store.SaveAccess(enrolled); err != nil {
			return Catalog{}, err
		}
	}
	data, err := m.client.Request(ctx, http.MethodGet, "/v1/catalog", access.Token, nil)
	if err != nil {
		return Catalog{}, err
	}
	catalog, err = ParseCatalog(data)
	if err != nil {
		return Catalog{}, err
	}
	if catalog.Device != access.Device {
		return Catalog{}, Failure{Code: "network_error"}
	}
	if err := ctx.Err(); err != nil {
		return Catalog{}, err
	}
	access, err = m.currentAccess(*access)
	if err != nil {
		return Catalog{}, err
	}
	err = m.store.SaveCatalog(data)
	if m.relayID != "" {
		if err != nil {
			m.invalidateWithdrawnRelay(previous, &catalog)
		}
		previous = nil
	}
	if err != nil {
		return Catalog{}, err
	}
	// A pinned node stays pinned while it is missing from the catalog.
	if selected := catalog.Selected(access.Node); !access.Pinned && selected != nil && selected.ID != access.Node {
		if err := m.store.SaveAccess(access.Current(selected.ID)); err != nil {
			return Catalog{}, err
		}
	}
	m.refreshRoutingRules(ctx, data, access.Token)
	if err := ctx.Err(); err != nil {
		return Catalog{}, err
	}
	return catalog, nil
}

func (m *Manager) currentAccess(expected DeviceAccess) (*DeviceAccess, error) {
	current, err := m.store.ReadAccess()
	if err != nil {
		return nil, err
	}
	if current == nil || current.Installation != expected.Installation || current.Token != expected.Token {
		return nil, Failure{Code: "unauthorized"}
	}
	return current, nil
}

func (m *Manager) refreshRoutingRules(ctx context.Context, catalog []byte, token string) {
	var response struct {
		Version *int64 `json:"routing_rules_version"`
	}
	if json.Unmarshal(catalog, &response) != nil || response.Version == nil {
		return
	}
	current, err := m.store.ReadRoutingDocument()
	if err != nil || *response.Version <= current.Version {
		return
	}
	data, err := m.client.Request(ctx, http.MethodGet, "/v1/routing-rules", token, nil)
	if err == nil {
		// Routing updates must not turn a successful catalog refresh into a connection failure.
		_, _ = m.store.SaveRoutingDocument(data)
	}
}

func deviceName(productNamePath string) string {
	data, err := os.ReadFile(productNamePath)
	if err != nil {
		return "Linux"
	}
	model := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, string(data)))
	if model == "" {
		return "Linux"
	}
	name := "Linux " + model
	// Enrollment limits the UTF-8 representation to 80 bytes.
	for offset, r := range name {
		if offset+utf8.RuneLen(r) > 80 {
			return name[:offset]
		}
	}
	return name
}
