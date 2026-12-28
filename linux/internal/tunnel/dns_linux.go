//go:build linux

package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

type resolvedBus interface {
	Call(context.Context, string, ...any) error
	Domains(context.Context) ([]resolvedDomain, error)
	Close() error
}

type resolvedConnection struct{ connection *dbus.Conn }

func (r resolvedConnection) Call(ctx context.Context, method string, args ...any) error {
	return r.connection.Object("org.freedesktop.resolve1", "/org/freedesktop/resolve1").CallWithContext(ctx, "org.freedesktop.resolve1.Manager."+method, 0, args...).Err
}

func (r resolvedConnection) Domains(ctx context.Context) ([]resolvedDomain, error) {
	var value dbus.Variant
	err := r.connection.Object("org.freedesktop.resolve1", "/org/freedesktop/resolve1").CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, "org.freedesktop.resolve1.Manager", "Domains").Store(&value)
	if err != nil {
		return nil, err
	}
	var domains []resolvedDomain
	if err := value.Store(&domains); err != nil {
		return nil, err
	}
	return domains, nil
}

func (r resolvedConnection) Close() error { return r.connection.Close() }

func activeResolved(ctx context.Context) (resolvedBus, error) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		// A machine without a system bus cannot run systemd-resolved.
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ECONNREFUSED) {
			return nil, nil
		}
		return nil, err
	}
	var active bool
	err = conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.NameHasOwner", 0, "org.freedesktop.resolve1").Store(&active)
	if err != nil || !active {
		_ = conn.Close()
		return nil, err
	}
	return resolvedConnection{conn}, nil
}

type dnsAddress struct {
	Family  int32
	Address []byte
}

type dnsDomain struct {
	Domain    string
	RouteOnly bool
}

// The manager's Domains property includes the interface index for each domain.
type resolvedDomain struct {
	Index     int32
	Domain    string
	RouteOnly bool
}

type linkDNS struct {
	stateDir string
	resolv   string
	connect  func(context.Context) (resolvedBus, error)
	bus      resolvedBus
	index    int
}

func newLinkDNS(stateDir string) *linkDNS {
	return &linkDNS{stateDir: stateDir, resolv: "/etc/resolv.conf", connect: activeResolved}
}

func (d *linkDNS) backupPath() string { return filepath.Join(d.stateDir, "resolv.conf.backup") }

func (d *linkDNS) Apply(ctx context.Context, index int) error {
	bus, err := d.connect(ctx)
	if err != nil {
		return err
	}
	if bus != nil {
		domains, err := bus.Domains(ctx)
		if err != nil {
			return errors.Join(err, bus.Close())
		}
		for _, domain := range domains {
			if domain.Index != 0 && domain.Index != int32(index) && domain.RouteOnly && domain.Domain == "." {
				return errors.Join(fmt.Errorf("%w: interface %d already routes all DNS (~.)", ErrDNSConflict, domain.Index), bus.Close())
			}
		}
		d.bus, d.index = bus, index
		calls := []struct {
			method string
			args   []any
		}{
			{"SetLinkDNS", []any{int32(index), []dnsAddress{{Family: unix.AF_INET, Address: []byte(net.ParseIP("172.19.0.2").To4())}}}},
			// "." with RouteOnly=true is resolved's D-Bus representation of "~.".
			// It outranks ordinary default-route DNS; more-specific split-DNS domains retain precedence.
			{"SetLinkDomains", []any{int32(index), []dnsDomain{{Domain: ".", RouteOnly: true}}}},
			{"SetLinkDefaultRoute", []any{int32(index), true}},
		}
		for _, call := range calls {
			if err := bus.Call(ctx, call.method, call.args...); err != nil {
				return err
			}
		}
		return nil
	}
	if err := os.MkdirAll(d.stateDir, 0700); err != nil {
		return err
	}
	data, err := os.ReadFile(d.resolv)
	if err != nil {
		return err
	}
	// Publish and sync the backup before changing the resolver, so SIGKILL is recoverable.
	if _, err := os.Stat(d.backupPath()); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return errors.New("DNS backup already exists; restore it before connecting")
		}
		return err
	}
	backup, err := os.CreateTemp(d.stateDir, ".resolv.conf-*")
	if err != nil {
		return err
	}
	defer os.Remove(backup.Name())
	if _, err = backup.Write(data); err == nil {
		err = backup.Sync()
	}
	err = errors.Join(err, backup.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(backup.Name(), d.backupPath()); err != nil {
		return err
	}
	if err := syncDNSDirectory(d.stateDir); err != nil {
		return err
	}
	return writeResolver(d.resolv, []byte("nameserver 172.19.0.2\n"))
}

func writeResolver(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

func syncDNSDirectory(directory string) error {
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (d *linkDNS) Restore(ctx context.Context, index int) error {
	var failures []error
	bus := d.bus
	if bus == nil && index != 0 {
		var err error
		bus, err = d.connect(ctx)
		if err != nil {
			failures = append(failures, err)
		}
	}
	if bus != nil {
		if d.index != 0 {
			index = d.index
		}
		if index != 0 {
			if err := bus.Call(ctx, "RevertLink", int32(index)); err != nil {
				failures = append(failures, err)
			}
		}
		if err := bus.Close(); err != nil {
			failures = append(failures, err)
		}
		d.bus, d.index = nil, 0
	}
	data, err := os.ReadFile(d.backupPath())
	if err == nil {
		if err = writeResolver(d.resolv, data); err == nil {
			err = os.Remove(d.backupPath())
		}
		if err == nil {
			err = syncDNSDirectory(d.stateDir)
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		failures = append(failures, fmt.Errorf("restore resolv.conf: %w", err))
	}
	return errors.Join(failures...)
}
