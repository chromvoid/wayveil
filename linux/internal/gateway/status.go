// Package gateway runs a managed client inside an externally configured network namespace.
package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Endpoint struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}
type Transition struct {
	Seq    uint64    `json:"seq"`
	At     int64     `json:"at"`
	From   *Endpoint `json:"from"`
	To     Endpoint  `json:"to"`
	Reason string    `json:"reason"`
}

// NodeTransition records a move to another node after a failure, start_failed or unreachable,
// or a planned move to a notably faster node, faster.
type NodeTransition struct {
	Seq    uint64 `json:"seq"`
	At     int64  `json:"at"`
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason"`
}
type UDPRetry struct {
	IntervalSeconds int64  `json:"interval_seconds"`
	LastAttemptAt   *int64 `json:"last_attempt_at"`
}
type State struct {
	PolicySocksPort int             `json:"policy_socks_port,omitempty"`
	Schema          int             `json:"schema"`
	Instance        string          `json:"instance"`
	PID             int             `json:"pid"`
	Version         string          `json:"version"`
	UpdatedAt       int64           `json:"updated_at"`
	Phase           string          `json:"phase"`
	PhaseSince      int64           `json:"phase_since"`
	Error           *string         `json:"error"`
	Node            string          `json:"node"`
	Catalog         *string         `json:"catalog"`
	TicketExpiresAt *int64          `json:"ticket_expires_at"`
	Endpoint        *Endpoint       `json:"endpoint"`
	EndpointSince   *int64          `json:"endpoint_since"`
	ConnectedAt     *int64          `json:"connected_at"`
	Servers         []string        `json:"servers"`
	UDPRetry        UDPRetry        `json:"udp_retry"`
	LastStart       json.RawMessage `json:"last_start"`
	// EndpointHistory lists the endpoints the core holds back: penalty_until and start_failed_at
	// in Unix seconds and strikes, the short runs in a row.
	EndpointHistory json.RawMessage  `json:"endpoint_history,omitempty"`
	Transitions     []Transition     `json:"transitions"`
	NodeSelection   string           `json:"node_selection"`
	NodeTransitions []NodeTransition `json:"node_transitions"`
}

type statusFile struct {
	mu           sync.Mutex
	path         string
	now          func() time.Time
	state        State
	lastEndpoint *Endpoint
	connectedAt  *int64
	seq          uint64
	nodeSeq      uint64
	ready        bool
	writeError   string
	policyPort   func() int
}

func newStatus(path, version string, interval time.Duration, now func() time.Time) (*statusFile, error) {
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	at := now().Unix()
	return &statusFile{path: path, now: now, state: State{Schema: 1, Instance: hex.EncodeToString(random[:]), PID: os.Getpid(), Version: version, UpdatedAt: at, Phase: "connecting", PhaseSince: at, Servers: []string{}, UDPRetry: UDPRetry{IntervalSeconds: int64(interval / time.Second)}, LastStart: json.RawMessage(`[]`), Transitions: []Transition{}, NodeSelection: "auto", NodeTransitions: []NodeTransition{}}}, nil
}

func (s *statusFile) update(change func(*State)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.state)
	s.state.PolicySocksPort = 0
	if s.state.Phase == "connected" && s.policyPort != nil {
		s.state.PolicySocksPort = s.policyPort()
	}
	s.state.UpdatedAt = s.now().Unix()
	data, err := json.Marshal(s.state)
	if err != nil {
		return err
	}
	err = writeStatus(s.path, data)
	if err == nil {
		s.writeError = ""
	} else if s.ready {
		cause := err
		for errors.Unwrap(cause) != nil {
			cause = errors.Unwrap(cause)
		}
		if key := cause.Error(); key != s.writeError {
			fmt.Fprintln(os.Stderr, "status_write_failed: Could not write the gateway status file.")
			s.writeError = key
		}
		return nil
	}
	return err
}

func (s *statusFile) phase(phase string, code *string) error {
	return s.update(func(state *State) {
		if state.Phase != phase {
			state.PhaseSince = s.now().Unix()
		}
		state.Phase, state.Error = phase, code
		if phase == "error" || phase == "stopped" {
			state.Endpoint = nil
			state.EndpointSince = nil
			state.ConnectedAt = nil
		}
	})
}

func (s *statusFile) active(endpoint *Endpoint, reason string, report, history json.RawMessage, lastUDP *int64) error {
	return s.update(func(state *State) {
		now := s.now().Unix()
		state.EndpointHistory = nil
		if len(history) > 0 && string(history) != "[]" {
			state.EndpointHistory = append(json.RawMessage{}, history...)
		}
		if len(report) > 0 {
			state.LastStart = append(json.RawMessage{}, report...)
		}
		state.UDPRetry.LastAttemptAt = nil
		if lastUDP != nil {
			seconds := *lastUDP / 1000
			state.UDPRetry.LastAttemptAt = &seconds
		}
		if endpoint == nil {
			state.Endpoint = nil
			state.EndpointSince = nil
			state.ConnectedAt = nil
			return
		}
		if s.connectedAt == nil {
			s.connectedAt = &now
		}
		state.ConnectedAt = s.connectedAt
		if state.Endpoint == nil || *state.Endpoint != *endpoint {
			state.EndpointSince = &now
		}
		state.Endpoint = endpoint
		if s.lastEndpoint == nil || *s.lastEndpoint != *endpoint {
			s.seq++
			transition := Transition{Seq: s.seq, At: now, From: s.lastEndpoint, To: *endpoint, Reason: reason}
			state.Transitions = append(state.Transitions, transition)
			if len(state.Transitions) > 20 {
				state.Transitions = state.Transitions[len(state.Transitions)-20:]
			}
			copy := *endpoint
			s.lastEndpoint = &copy
		}
	})
}

func (s *statusFile) selection(mode string) error {
	s.mu.Lock()
	unchanged := s.state.NodeSelection == mode
	s.mu.Unlock()
	if unchanged {
		return nil
	}
	return s.update(func(state *State) { state.NodeSelection = mode })
}

func (s *statusFile) nodeTransition(from, to, reason string) error {
	return s.update(func(state *State) {
		s.nodeSeq++
		state.NodeTransitions = append(state.NodeTransitions, NodeTransition{Seq: s.nodeSeq, At: s.now().Unix(), From: from, To: to, Reason: reason})
		if len(state.NodeTransitions) > 16 {
			state.NodeTransitions = state.NodeTransitions[len(state.NodeTransitions)-16:]
		}
	})
}

func writeStatus(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer os.Remove(temporary)
	defer file.Close()
	if err := file.Chmod(0600); err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}

func notifyReady() error {
	address := os.Getenv("NOTIFY_SOCKET")
	if address == "" {
		return nil
	}
	if strings.HasPrefix(address, "@") {
		address = "\x00" + address[1:]
	}
	connection, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: address, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer connection.Close()
	_ = connection.SetWriteDeadline(time.Now().Add(time.Second))
	_, err = connection.Write([]byte("READY=1"))
	return err
}
