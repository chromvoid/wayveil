//go:build !windows

package access

import (
	"net/http"
	"os"
)

const DefaultStateDirectory = "/var/lib/wayveil"

func openStateFile(path string) (*os.File, error) { return os.Open(path) }

func replaceStateFile(temporary, path string) error { return os.Rename(temporary, path) }

func defaultTransport(store *Store) *http.Transport {
	return protectedTransport(protectAccessSocket, physicalDNS(store))
}

// physicalDNS lists the physical network's DNS servers.
func physicalDNS(store *Store) func() []string {
	return func() []string {
		if store != nil {
			return store.upstreamDNS(os.ReadFile)
		}
		return upstreamDNS(os.ReadFile)
	}
}

func (s *Store) syncDirectory() error {
	file, err := os.Open(s.directory)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}
