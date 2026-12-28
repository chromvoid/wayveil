package routing

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const fixtures = "../../../routing/testdata"

func read(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSharedFixtures(t *testing.T) {
	canonical := read(t, "../../../routing/default-rules.json")
	if !bytes.Equal(canonical, BundledJSON()) {
		t.Fatal("embedded rules differ from canonical document")
	}
	if Bundled().Version != 1 {
		t.Fatal("unexpected bundled version")
	}
	for _, entry := range []struct {
		name  string
		parse func([]byte) error
	}{
		{"documents", func(data []byte) error { _, err := ParseDocument(data); return err }},
		{"overrides", func(data []byte) error { _, err := ParseExclusions(data); return err }},
	} {
		for _, kind := range []string{"valid", "invalid"} {
			paths, err := filepath.Glob(filepath.Join(fixtures, entry.name, kind, "*.json"))
			if err != nil || len(paths) == 0 {
				t.Fatal("missing fixtures", entry.name, kind, err)
			}
			for _, path := range paths {
				t.Run(entry.name+"/"+kind+"/"+filepath.Base(path), func(t *testing.T) {
					err := entry.parse(read(t, path))
					if kind == "valid" {
						if err != nil {
							t.Fatal(err)
						}
						return
					}
					want := strings.TrimSpace(string(read(t, strings.TrimSuffix(path, ".json")+".error")))
					var failure *Failure
					if !errors.As(err, &failure) || failure.Code != want {
						t.Fatalf("got %v; want %s", err, want)
					}
				})
			}
		}
	}
	var inputs []struct {
		Name, Input string
		Expected    *string
	}
	if err := json.Unmarshal(read(t, filepath.Join(fixtures, "input.json")), &inputs); err != nil || len(inputs) == 0 {
		t.Fatal("invalid input fixtures", err)
	}
	for _, input := range inputs {
		t.Run("input/"+input.Name, func(t *testing.T) {
			got, err := NormalizeInput(input.Input)
			if input.Expected == nil {
				if err == nil {
					t.Fatal("accepted invalid input", got)
				}
				return
			}
			if err != nil || got != *input.Expected {
				t.Fatalf("got %q, %v; want %q", got, err, *input.Expected)
			}
		})
	}
	for _, input := range []string{"café.fr", "cafe\u0301.fr"} {
		if got, err := NormalizeInput(input); err != nil || got != "xn--caf-dma.fr" {
			t.Fatalf("NFC input %q: got %q, %v; want xn--caf-dma.fr", input, got, err)
		}
	}
	var merges []struct {
		Name            string
		Base, Overrides json.RawMessage
		Expected        Rules
	}
	if err := json.Unmarshal(read(t, filepath.Join(fixtures, "merge.json")), &merges); err != nil || len(merges) == 0 {
		t.Fatal("invalid merge fixtures", err)
	}
	for _, merge := range merges {
		t.Run("merge/"+merge.Name, func(t *testing.T) {
			base, err := ParseDocument(merge.Base)
			if err != nil {
				t.Fatal(err)
			}
			overrides, err := ParseExclusions(merge.Overrides)
			if err != nil {
				t.Fatal(err)
			}
			got := Merge(base, overrides)
			for _, entries := range [][]string{got.ProxySuffix, got.DirectSuffix, got.DirectDomain, merge.Expected.ProxySuffix, merge.Expected.DirectSuffix, merge.Expected.DirectDomain} {
				slices.Sort(entries)
			}
			if !reflect.DeepEqual(got, merge.Expected) {
				t.Fatalf("got %+v; want %+v", got, merge.Expected)
			}
		})
	}
	var decisions []struct {
		Name  string
		Rules Rules
		Cases []struct{ Host, Expected string }
	}
	if err := json.Unmarshal(read(t, filepath.Join(fixtures, "decisions.json")), &decisions); err != nil || len(decisions) == 0 {
		t.Fatal("invalid decision fixtures", err)
	}
	for _, decision := range decisions {
		t.Run("decision/"+decision.Name, func(t *testing.T) {
			for _, c := range decision.Cases {
				if got := decision.Rules.Decision(c.Host); got != c.Expected {
					t.Errorf("%s: got %s; want %s", c.Host, got, c.Expected)
				}
			}
		})
	}
}

func TestExclusionsEdits(t *testing.T) {
	var exclusions Exclusions
	added, err := exclusions.Add("https://WWW.Example.com/path", true)
	if err != nil || !slices.Equal(added.Direct, []string{"example.com"}) || len(exclusions.Direct) != 0 {
		t.Fatalf("add: %+v, %v", added, err)
	}
	for _, direct := range []bool{true, false} {
		_, err := added.Add("example.com", direct)
		want := "conflicting_entry"
		if direct {
			want = "duplicate_entry"
		}
		if err == nil || err.Error() != want {
			t.Fatalf("got %v; want %s", err, want)
		}
	}
	data, err := added.JSON()
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := ParseExclusions(data)
	if err != nil || !slices.Equal(reloaded.Direct, added.Direct) || !slices.Equal(reloaded.Proxy, added.Proxy) {
		t.Fatalf("round trip: %+v, %v", reloaded, err)
	}
	removed := added.Remove("example.com", true)
	if len(removed.Direct) != 0 || len(added.Direct) != 1 {
		t.Fatal("remove mutated original", added, removed)
	}
}
