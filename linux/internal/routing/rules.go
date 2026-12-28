package routing

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"io"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const MaxDocumentBytes = 65536

//go:embed default-rules.json
var bundledJSON []byte

type Failure struct{ Code string }

func (e *Failure) Error() string { return e.Code }

type Document struct {
	Format     int        `json:"format"`
	Version    int64      `json:"version"`
	Categories []Category `json:"categories"`
}

type Category struct {
	ID           string            `json:"id"`
	Title        map[string]string `json:"title"`
	DomainSuffix []string          `json:"domain_suffix,omitempty"`
	Domain       []string          `json:"domain,omitempty"`
}

type Exclusions struct {
	Format int      `json:"format"`
	Direct []string `json:"direct"`
	Proxy  []string `json:"proxy"`
}

type Rules struct {
	ProxySuffix  []string `json:"proxy_suffix"`
	DirectSuffix []string `json:"direct_suffix"`
	DirectDomain []string `json:"direct_domain"`
}

var categoryID = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
var label = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func decode(data []byte, target any) bool {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return utf8.Valid(data) && d.Decode(target) == nil && d.Decode(new(any)) == io.EOF
}

func object(data []byte, keys ...string) (map[string]json.RawMessage, bool) {
	var value map[string]json.RawMessage
	if !decode(data, &value) || value == nil {
		return nil, false
	}
	for key := range value {
		if !slices.Contains(keys, key) {
			return nil, false
		}
	}
	return value, true
}

func decodeNonNull(value json.RawMessage, target any) bool {
	return len(value) != 0 && !bytes.Equal(value, []byte("null")) && json.Unmarshal(value, target) == nil
}

func stringsOnly(data json.RawMessage) bool {
	var items []json.RawMessage
	if !decode(data, &items) || items == nil {
		return false
	}
	for _, item := range items {
		var value string
		if !decodeNonNull(item, &value) {
			return false
		}
	}
	return true
}

func checkFormat(fields map[string]json.RawMessage) error {
	var format int
	if !decodeNonNull(fields["format"], &format) {
		return &Failure{"invalid_document"}
	}
	if format != 1 {
		return &Failure{"format_unsupported"}
	}
	return nil
}

func ParseDocument(data []byte) (Document, error) {
	fail := func(code string) (Document, error) { return Document{}, &Failure{code} }
	if len(data) > MaxDocumentBytes {
		return fail("too_large")
	}
	fields, ok := object(data, "format", "version", "categories")
	if !ok {
		return fail("invalid_document")
	}
	if err := checkFormat(fields); err != nil {
		return Document{}, err
	}
	var result Document
	result.Format = 1
	if !decodeNonNull(fields["version"], &result.Version) || result.Version < 1 {
		return fail("invalid_version")
	}
	var categories []json.RawMessage
	if !decode(fields["categories"], &categories) || categories == nil {
		return fail("invalid_document")
	}
	if len(categories) < 1 || len(categories) > 32 {
		return fail("invalid_category")
	}
	ids, names := map[string]bool{}, map[string]bool{}
	for _, raw := range categories {
		fields, ok := object(raw, "id", "title", "domain_suffix", "domain")
		var category Category
		if !ok || !decode(raw, &category) {
			return fail("invalid_document")
		}
		if value, exists := fields["id"]; exists && bytes.Equal(value, []byte("null")) {
			return fail("invalid_document")
		}
		var title map[string]json.RawMessage
		if value := fields["title"]; len(value) != 0 && !decode(value, &title) {
			return fail("invalid_document")
		}
		for _, value := range title {
			if bytes.Equal(value, []byte("null")) {
				return fail("invalid_document")
			}
		}
		for key := range category.Title {
			if key != "ru" && key != "en" {
				return fail("invalid_document")
			}
		}
		for _, key := range []string{"domain_suffix", "domain"} {
			if value, exists := fields[key]; exists && !stringsOnly(value) {
				return fail("invalid_document")
			}
		}
		if !categoryID.MatchString(category.ID) || ids[category.ID] || len(category.Title) != 2 || utf8.RuneCountInString(category.Title["ru"]) < 1 || utf8.RuneCountInString(category.Title["ru"]) > 64 || utf8.RuneCountInString(category.Title["en"]) < 1 || utf8.RuneCountInString(category.Title["en"]) > 64 || len(category.DomainSuffix)+len(category.Domain) == 0 {
			return fail("invalid_category")
		}
		ids[category.ID] = true
		for _, field := range []struct {
			entries []string
			suffix  bool
		}{{category.DomainSuffix, true}, {category.Domain, false}} {
			for _, name := range field.entries {
				if err := validateDomain(name, field.suffix, true); err != nil {
					return Document{}, err
				}
				if names[name] {
					return fail("duplicate_entry")
				}
				names[name] = true
				if len(names) > 3000 {
					return fail("too_many_entries")
				}
			}
		}
		result.Categories = append(result.Categories, category)
	}
	return result, nil
}

func ParseExclusions(data []byte) (Exclusions, error) {
	fail := func(code string) (Exclusions, error) { return Exclusions{}, &Failure{code} }
	fields, ok := object(data, "format", "direct", "proxy")
	if !ok {
		return fail("invalid_document")
	}
	if err := checkFormat(fields); err != nil {
		return Exclusions{}, err
	}
	result := Exclusions{Format: 1}
	if !stringsOnly(fields["direct"]) || !stringsOnly(fields["proxy"]) || !decode(fields["direct"], &result.Direct) || !decode(fields["proxy"], &result.Proxy) {
		return fail("invalid_document")
	}
	if len(result.Direct) > 500 || len(result.Proxy) > 500 {
		return fail("too_many_entries")
	}
	names := map[string]bool{}
	for _, name := range append(slices.Clone(result.Direct), result.Proxy...) {
		if err := validateDomain(name, true, false); err != nil {
			return Exclusions{}, err
		}
		if names[name] {
			return fail("duplicate_entry")
		}
		names[name] = true
	}
	return result, nil
}

func validateDomain(name string, suffix, allowTLD bool) error {
	if len(name) < 1 || len(name) > 253 {
		return &Failure{"invalid_domain"}
	}
	labels := strings.Split(name, ".")
	for _, part := range labels {
		if !label.MatchString(part) {
			return &Failure{"invalid_domain"}
		}
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return &Failure{"invalid_domain"}
	}
	if len(labels) == 1 {
		if !suffix {
			return &Failure{"invalid_domain"}
		}
		if !allowTLD || name != "ru" && name != "su" && name != "xn--p1ai" {
			return &Failure{"tld_not_allowed"}
		}
	}
	return nil
}

func BundledJSON() []byte { return bytes.Clone(bundledJSON) }

func Bundled() Document {
	value, err := ParseDocument(bundledJSON)
	if err != nil {
		panic(err)
	}
	return value
}

func (e Exclusions) JSON() ([]byte, error) {
	e.Format = 1
	if e.Direct == nil {
		e.Direct = []string{}
	}
	if e.Proxy == nil {
		e.Proxy = []string{}
	}
	return json.Marshal(e)
}

func (e Exclusions) Add(input string, direct bool) (Exclusions, error) {
	name, err := NormalizeInput(input)
	if err != nil {
		return Exclusions{}, err
	}
	selected, other := e.Proxy, e.Direct
	if direct {
		selected, other = e.Direct, e.Proxy
	}
	if slices.Contains(other, name) {
		return Exclusions{}, &Failure{"conflicting_entry"}
	}
	if slices.Contains(selected, name) {
		return Exclusions{}, &Failure{"duplicate_entry"}
	}
	if len(selected) >= 500 {
		return Exclusions{}, &Failure{"too_many_entries"}
	}
	selected = append(slices.Clone(selected), name)
	if direct {
		e.Direct = selected
	} else {
		e.Proxy = selected
	}
	e.Format = 1
	return e, nil
}

func (e Exclusions) Remove(domain string, direct bool) Exclusions {
	selected := e.Proxy
	if direct {
		selected = e.Direct
	}
	selected = slices.DeleteFunc(slices.Clone(selected), func(name string) bool { return name == domain })
	if direct {
		e.Direct = selected
	} else {
		e.Proxy = selected
	}
	return e
}

func Merge(base Document, e Exclusions) Rules {
	unique := func(values []string) []string {
		result := []string{}
		for _, value := range values {
			if !slices.Contains(result, value) {
				result = append(result, value)
			}
		}
		return result
	}
	suffixes, domains := slices.Clone(e.Direct), []string{}
	for _, category := range base.Categories {
		suffixes = append(suffixes, category.DomainSuffix...)
		domains = append(domains, category.Domain...)
	}
	return Rules{unique(e.Proxy), unique(suffixes), unique(domains)}
}

func (r Rules) Decision(host string) string {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if ip, err := netip.ParseAddr(host); err == nil && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast()) {
		return "direct"
	}
	matches := func(suffixes []string) bool {
		for _, suffix := range suffixes {
			if host == suffix || strings.HasSuffix(host, "."+suffix) {
				return true
			}
		}
		return false
	}
	if matches(r.ProxySuffix) {
		return "proxy"
	}
	if matches(r.DirectSuffix) || slices.Contains(r.DirectDomain, host) {
		return "direct"
	}
	return "proxy"
}
