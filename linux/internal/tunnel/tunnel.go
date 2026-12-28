package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

var ErrPacketWorkerStopped = errors.New("The packet worker stopped during restart")

// Tunnel is owned by the daemon; configurations never cross the client socket.
type Tunnel interface {
	Start(context.Context, []byte) error
	Stop(context.Context) error
	Restart(context.Context, []byte) error
	Refresh(context.Context, []byte) error
	Stats() Stats
	Failures() <-chan error
}

type Stats struct {
	TX             uint64  `json:"tx"`
	RX             uint64  `json:"rx"`
	ConnectedAt    *int64  `json:"connected_at"`
	ActiveEndpoint *string `json:"active_endpoint"`
}

// Fake exercises the daemon lifecycle without creating TUN, routes, or DNS state.
type Fake struct {
	mu       sync.Mutex
	running  bool
	stats    Stats
	failures chan error
}

func NewFake() *Fake { return &Fake{failures: make(chan error, 1)} }

func (f *Fake) Start(ctx context.Context, config []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.running {
		return errors.New("Tunnel is already running.")
	}
	return f.start(config)
}

func (f *Fake) start(config []byte) error {
	var value struct {
		Profile   json.RawMessage `json:"profile"`
		Endpoints []struct {
			ID string `json:"id"`
		} `json:"endpoints"`
		Preferred *string `json:"preferred_endpoint"`
	}
	if json.Unmarshal(config, &value) != nil || len(value.Profile) == 0 {
		return errors.New("Invalid tunnel configuration.")
	}
	f.running = true
	now := time.Now().Unix()
	f.stats = Stats{ConnectedAt: &now}
	if len(value.Endpoints) != 0 {
		id := value.Endpoints[0].ID
		for _, endpoint := range value.Endpoints {
			if value.Preferred != nil && endpoint.ID == *value.Preferred {
				id = endpoint.ID
				break
			}
		}
		if id != "" {
			f.stats.ActiveEndpoint = &id
		}
	}
	return nil
}

func (f *Fake) Stop(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	f.running = false
	f.stats = Stats{}
	return nil
}

func (f *Fake) Restart(ctx context.Context, config []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !f.running {
		return errors.New("Tunnel is not running.")
	}
	return f.start(config)
}

func (f *Fake) Refresh(ctx context.Context, config []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !f.running {
		return errors.New("Tunnel is not running.")
	}
	var value struct {
		Profile json.RawMessage `json:"profile"`
	}
	if json.Unmarshal(config, &value) != nil || len(value.Profile) == 0 {
		return errors.New("Invalid tunnel configuration.")
	}
	return nil
}

func (f *Fake) Stats() Stats {
	f.mu.Lock()
	defer f.mu.Unlock()
	stats := f.stats
	if stats.ConnectedAt != nil {
		value := *stats.ConnectedAt
		stats.ConnectedAt = &value
	}
	if stats.ActiveEndpoint != nil {
		value := *stats.ActiveEndpoint
		stats.ActiveEndpoint = &value
	}
	return stats
}

func (f *Fake) Failures() <-chan error { return f.failures }

// Fail supplies an asynchronous failure to exercise daemon recovery.
func (f *Fake) Fail(err error) {
	select {
	case f.failures <- err:
	default:
	}
}
