package access

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"

	"wayveil/linux/internal/profile"
	"wayveil/linux/internal/routing"
)

type Store struct {
	directory string
	rulesMu   sync.Mutex
}

func NewStore(directory string) *Store {
	if directory == "" {
		directory = DefaultStateDirectory
	}
	return &Store{directory: directory}
}

func (s *Store) Directory() string { return s.directory }

func (s *Store) ReadAccess() (*DeviceAccess, error) {
	data, err := s.read("access.json")
	if err != nil || data == nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	var value DeviceAccess
	for key, target := range map[string]*string{
		"installation": &value.Installation, "token": &value.Token, "invitation": &value.Invitation,
		"device": &value.Device, "node": &value.Node,
	} {
		var field *string
		if err := json.Unmarshal(fields[key], &field); err != nil {
			return nil, err
		}
		if field == nil {
			return nil, errors.New("Invalid saved device access.")
		}
		*target = *field
	}
	// Files written before pinning existed have no flag: their node is the last one that worked.
	if raw, ok := fields["pinned"]; ok {
		if err := json.Unmarshal(raw, &value.Pinned); err != nil {
			return nil, err
		}
	}
	return &value, nil
}

func (s *Store) SaveAccess(value DeviceAccess) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.write("access.json", data)
}

func (s *Store) ReadCatalog() ([]byte, error) {
	data, _, err := s.readCatalog()
	return data, err
}

func (s *Store) readCatalog() ([]byte, *Catalog, error) {
	access, err := s.ReadAccess()
	if err != nil || access == nil || access.Device == "" {
		return nil, nil, err
	}
	data, err := s.read("catalog.json")
	if err != nil || data == nil {
		return nil, nil, err
	}
	catalog, err := ParseCatalog(data)
	if err != nil {
		return nil, nil, err
	}
	if catalog.Device != access.Device {
		return nil, nil, nil
	}
	return data, &catalog, nil
}

func (s *Store) SaveCatalog(data []byte) error { return s.write("catalog.json", data) }
func (s *Store) RemoveCatalog() error          { return s.remove("catalog.json") }

func (s *Store) RemoveAccess() error {
	if err := s.RemoveCatalog(); err != nil {
		return err
	}
	return s.remove("access.json")
}

func (s *Store) ReadProfile() (*profile.Profile, error) {
	data, err := s.read("profile.json")
	if err != nil || data == nil {
		return nil, err
	}
	value, err := profile.Parse(string(data))
	if err != nil {
		return nil, err
	}
	return &value, nil
}

func (s *Store) SaveProfile(value profile.Profile) error {
	if err := value.Validate(); err != nil {
		return err
	}
	data, err := value.ToJSON()
	if err != nil {
		return err
	}
	return s.write("profile.json", data)
}

func (s *Store) RemoveProfile() error { return s.remove("profile.json") }

func (s *Store) ReadRoutingDocument() (routing.Document, error) {
	bundled := routing.Bundled()
	data, err := s.read("routing-rules.json")
	if err != nil || data == nil {
		return bundled, nil
	}
	value, err := routing.ParseDocument(data)
	if err != nil || value.Version <= bundled.Version {
		return bundled, nil
	}
	return value, nil
}

func (s *Store) SaveRoutingDocument(data []byte) (bool, error) {
	candidate, err := routing.ParseDocument(data)
	if err != nil {
		return false, err
	}
	s.rulesMu.Lock()
	defer s.rulesMu.Unlock()
	current, err := s.ReadRoutingDocument()
	if err != nil {
		return false, err
	}
	if candidate.Version <= current.Version {
		return false, nil
	}
	if err := s.write("routing-rules.json", data); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) ReadExclusions() (routing.Exclusions, error) {
	data, err := s.read("routing-exclusions.json")
	if err != nil {
		return routing.Exclusions{}, err
	}
	if data == nil {
		return routing.Exclusions{Format: 1, Direct: []string{}, Proxy: []string{}}, nil
	}
	return routing.ParseExclusions(data)
}

func (s *Store) SaveExclusions(value routing.Exclusions) error {
	data, err := value.JSON()
	if err != nil {
		return err
	}
	if _, err := routing.ParseExclusions(data); err != nil {
		return err
	}
	return s.write("routing-exclusions.json", data)
}

func (s *Store) ReadEndpointPreferences() (map[string]string, error) {
	data, err := s.read("endpoint-preferences.json")
	if err != nil {
		return nil, err
	}
	value := map[string]string{}
	if data == nil {
		return value, nil
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, err
	}
	if value == nil {
		value = map[string]string{}
	}
	return value, nil
}

func (s *Store) SaveEndpointPreferences(value map[string]string) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.write("endpoint-preferences.json", data)
}

func (s *Store) ensureDirectory() error {
	if err := os.MkdirAll(s.directory, 0700); err != nil {
		return err
	}
	return os.Chmod(s.directory, 0700)
}

func (s *Store) read(name string) ([]byte, error) {
	if err := s.ensureDirectory(); err != nil {
		return nil, err
	}
	file, err := openStateFile(filepath.Join(s.directory, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if err := file.Chmod(0600); err != nil {
		return nil, err
	}
	return io.ReadAll(file)
}

func (s *Store) write(name string, data []byte) error {
	if err := s.ensureDirectory(); err != nil {
		return err
	}
	file, err := os.CreateTemp(s.directory, "."+name+"-*")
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
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := replaceStateFile(temporary, filepath.Join(s.directory, name)); err != nil {
		return err
	}
	return s.syncDirectory()
}

func (s *Store) remove(name string) error {
	if err := s.ensureDirectory(); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(s.directory, name)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return s.syncDirectory()
}
