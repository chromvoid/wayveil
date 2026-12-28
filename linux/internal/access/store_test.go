package access

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"wayveil/linux/internal/profile"
	"wayveil/linux/internal/routing"
)

func TestStorePersistsSeparatePrivateFiles(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(directory, 0755); err != nil {
		t.Fatal(err)
	}
	store := NewStore(directory)
	access := DeviceAccess{Installation: "installation", Token: "token", Device: "device", Node: "node"}
	if err := store.SaveAccess(access); err != nil {
		t.Fatal(err)
	}
	catalog := []byte(`{"grant":{"label":"Test","expires_at":0},"device_id":"device","nodes":[]}`)
	if err := store.SaveCatalog(catalog); err != nil {
		t.Fatal(err)
	}
	static, err := profile.Parse(`{"server":"vpn.example.com","server_port":443,"password":"secret","obfs_password":"obfs","server_name":"vpn.example.com"}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveProfile(static); err != nil {
		t.Fatal(err)
	}
	base := routing.Bundled()
	base.Version++
	rules, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if accepted, err := store.SaveRoutingDocument(rules); err != nil || !accepted {
		t.Fatalf("save routing: accepted=%v error=%v", accepted, err)
	}
	exclusions := routing.Exclusions{Format: 1, Direct: []string{"example.com"}, Proxy: []string{}}
	if err := store.SaveExclusions(exclusions); err != nil {
		t.Fatal(err)
	}
	preferences := map[string]string{"node/wifi": "tcp", "node/wifi/udp_attempt": "123"}
	if err := store.SaveEndpointPreferences(preferences); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(directory); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0700 {
		t.Fatalf("state mode: %v %v", info, err)
	}
	files, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 6 {
		t.Fatalf("got %d state files, want 6", len(files))
	}
	for _, file := range files {
		info, err := file.Info()
		if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
			t.Fatalf("%s mode: %v %v", file.Name(), info, err)
		}
	}
	reopened := NewStore(directory)
	if saved, err := reopened.ReadAccess(); err != nil || !reflect.DeepEqual(saved, &access) {
		t.Fatalf("access round trip: %v %v", saved, err)
	}
	if saved, err := reopened.ReadCatalog(); err != nil || !bytes.Equal(saved, catalog) {
		t.Fatalf("catalog round trip: %s %v", saved, err)
	}
	if saved, err := reopened.ReadProfile(); err != nil || !reflect.DeepEqual(saved, &static) {
		t.Fatalf("profile round trip: %v %v", saved, err)
	}
	savedRules, err := reopened.ReadRoutingDocument()
	if err != nil {
		t.Fatal(err)
	}
	savedRulesJSON, err := json.Marshal(savedRules)
	if err != nil || !bytes.Equal(savedRulesJSON, rules) {
		t.Fatalf("routing round trip: %s %v", savedRulesJSON, err)
	}
	if saved, err := reopened.ReadExclusions(); err != nil || !reflect.DeepEqual(saved, exclusions) {
		t.Fatalf("exclusions round trip: %v %v", saved, err)
	}
	if saved, err := reopened.ReadEndpointPreferences(); err != nil || !reflect.DeepEqual(saved, preferences) {
		t.Fatalf("preferences round trip: %v %v", saved, err)
	}
	if err := reopened.RemoveAccess(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"access.json", "catalog.json"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatalf("%s still exists: %v", name, err)
		}
	}
	if saved, err := reopened.ReadProfile(); err != nil || saved == nil {
		t.Fatalf("removing access removed static profile: %v", err)
	}
}

func TestStoreAccessPinIsOptional(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.write("access.json", []byte(`{"installation":"installation","token":"token","invitation":"","device":"device","node":"nl-01"}`)); err != nil {
		t.Fatal(err)
	}
	if saved, err := store.ReadAccess(); err != nil || saved.Node != "nl-01" || saved.Pinned {
		t.Fatalf("access saved before pinning = %+v, %v", saved, err)
	}
	if err := store.SaveAccess(DeviceAccess{Installation: "installation", Token: "token", Device: "device"}.Select("us-01")); err != nil {
		t.Fatal(err)
	}
	data, err := store.read("access.json")
	if err != nil {
		t.Fatal(err)
	}
	// Earlier versions read the five string fields and ignore the flag.
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil || len(fields) != 6 || fields["pinned"] != true {
		t.Fatalf("saved access = %s, %v", data, err)
	}
	for _, key := range []string{"installation", "token", "invitation", "device", "node"} {
		if _, ok := fields[key].(string); !ok {
			t.Fatalf("%s is not a string: %s", key, data)
		}
	}
	if saved, err := store.ReadAccess(); err != nil || saved.Node != "us-01" || !saved.Pinned {
		t.Fatalf("pinned access = %+v, %v", saved, err)
	}
}

func TestStoreCatalogMatchesEnrolledDevice(t *testing.T) {
	store := NewStore(t.TempDir())
	catalog := []byte(`{"grant":{"label":"Test","expires_at":0},"device_id":"device","nodes":[]}`)
	if err := store.SaveCatalog(catalog); err != nil {
		t.Fatal(err)
	}
	for _, device := range []string{"", "other", "device"} {
		if err := store.SaveAccess(DeviceAccess{Device: device}); err != nil {
			t.Fatal(err)
		}
		saved, err := store.ReadCatalog()
		if err != nil || (saved != nil) != (device == "device") {
			t.Fatalf("device %q catalog=%s error=%v", device, saved, err)
		}
	}
}

func TestStoreRoutingAcceptsOnlyNewValidDocument(t *testing.T) {
	store := NewStore(t.TempDir())
	bundled := routing.Bundled()
	if value, err := store.ReadRoutingDocument(); err != nil || value.Version != bundled.Version {
		t.Fatalf("missing document: %v %v", value, err)
	}
	for _, data := range [][]byte{[]byte(`{broken`), routing.BundledJSON()} {
		if err := store.write("routing-rules.json", data); err != nil {
			t.Fatal(err)
		}
		if value, err := store.ReadRoutingDocument(); err != nil || value.Version != bundled.Version {
			t.Fatalf("invalid or old cache: %v %v", value, err)
		}
	}
	newer := bundled
	newer.Version++
	data, err := json.Marshal(newer)
	if err != nil {
		t.Fatal(err)
	}
	if accepted, err := store.SaveRoutingDocument(data); err != nil || !accepted {
		t.Fatalf("new document: %v %v", accepted, err)
	}
	for _, candidate := range [][]byte{data, routing.BundledJSON(), []byte(`{broken`)} {
		accepted, _ := store.SaveRoutingDocument(candidate)
		if accepted {
			t.Fatal("accepted old or invalid rules")
		}
		if saved, err := store.read("routing-rules.json"); err != nil || !bytes.Equal(saved, data) {
			t.Fatalf("last good document changed: %v", err)
		}
	}
	if err := store.write("routing-exclusions.json", []byte(`{"format":1,"direct":["INVALID"],"proxy":[]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReadExclusions(); err == nil {
		t.Fatal("damaged personal exclusions were accepted")
	}
}

func TestStoreAtomicReplacement(t *testing.T) {
	store := NewStore(t.TempDir())
	payload := func(i int) []byte {
		data, err := json.Marshal(map[string]string{"value": strings.Repeat(fmt.Sprint(i%10), 128*1024)})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if err := store.write("atomic.json", payload(0)); err != nil {
		t.Fatal(err)
	}
	reader, err := openStateFile(filepath.Join(store.directory, "atomic.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := store.write("atomic.json", payload(1)); err != nil {
		t.Fatal(err)
	}
	if data, err := io.ReadAll(reader); err != nil || !bytes.Equal(data, payload(0)) {
		t.Fatalf("replaced file's open reader: bytes=%d error=%v", len(data), err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		for i := range 20 {
			data, _ := json.Marshal(map[string]string{"value": strings.Repeat(fmt.Sprint(i%10), 128*1024)})
			if err := store.write("atomic.json", data); err != nil {
				finished <- err
				return
			}
		}
		finished <- nil
	}()
	reads := 0
	for {
		select {
		case err := <-finished:
			if err != nil {
				t.Fatal(err)
			}
			if reads == 0 {
				t.Fatal("did not read during replacement")
			}
			files, err := os.ReadDir(store.directory)
			if err != nil || len(files) != 1 || files[0].Name() != "atomic.json" {
				t.Fatalf("temporary files left: %v %v", files, err)
			}
			return
		default:
			data, err := store.read("atomic.json")
			var value map[string]string
			if err != nil || json.Unmarshal(data, &value) != nil || len(value["value"]) != 128*1024 {
				t.Fatalf("torn replacement: bytes=%d error=%v", len(data), err)
			}
			if value["value"] != strings.Repeat(value["value"][:1], 128*1024) {
				t.Fatal("mixed replacement contents")
			}
			reads++
		}
	}
}

func TestStoreFailedReplacementCleansTemporaryFile(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := os.Mkdir(filepath.Join(store.directory, "blocked.json"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := store.write("blocked.json", []byte(`{"secret":"value"}`)); err == nil {
		t.Fatal("replacement of directory unexpectedly succeeded")
	}
	files, err := os.ReadDir(store.directory)
	if err != nil || len(files) != 1 || files[0].Name() != "blocked.json" {
		t.Fatalf("temporary files left after failure: %v %v", files, err)
	}
}
