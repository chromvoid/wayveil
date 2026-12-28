// Package profile imports the static profiles accepted by the Android client.
package profile

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
)

const MaximumLength = 65_536

var (
	ErrInvalid            = errors.New("Invalid profile. Check the server, credentials, and TLS settings.")
	ErrTooLarge           = errors.New("The profile is too large.")
	ErrUnsupported        = errors.New("Unsupported profile fields. Import a Wayveil profile, not a complete sing-box configuration.")
	ErrTLSRequired        = errors.New("TLS verification is required. Import a Wayveil profile with the server certificate.")
	ErrFingerprint        = errors.New("Certificate fingerprint links are not supported. Import a Wayveil profile with its PEM certificate.")
	ErrUnsupportedOptions = errors.New("This Hysteria2 link uses unsupported options.")
)

type Profile struct {
	Name         string `json:"name"`
	Server       string `json:"server"`
	Port         int    `json:"server_port"`
	Password     string `json:"password"`
	ObfsPassword string `json:"obfs_password"`
	ServerName   string `json:"server_name"`
	Certificate  string `json:"certificate"`
}

// ToJSON includes every field, in the same order as ConnectionProfile.toJson().
func (p Profile) ToJSON() ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(struct {
		Version int `json:"version"`
		Profile
	}{1, p})
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), err
}

func (p Profile) ExportLink() string {
	data, _ := p.ToJSON()
	return "wayveil://profile?data=" + base64.RawURLEncoding.EncodeToString(data)
}

func Parse(text string) (Profile, error) {
	if textLength(text) > MaximumLength {
		return Profile{}, ErrTooLarge
	}
	input := strings.TrimSpace(text)
	var p Profile
	var err error
	switch {
	case strings.HasPrefix(input, "{"):
		p, err = parseJSON([]byte(input))
	case strings.HasPrefix(input, "wayveil://"), strings.HasPrefix(input, "hysteria2://"), strings.HasPrefix(input, "hy2://"):
		var uri *url.URL
		uri, err = url.Parse(input)
		if err != nil {
			return Profile{}, ErrInvalid
		}
		var params map[string]string
		params, err = query(uri.RawQuery)
		if err != nil {
			return Profile{}, ErrInvalid
		}
		if uri.Scheme == "wayveil" {
			if uri.Hostname() != "profile" {
				return Profile{}, ErrInvalid
			}
			var data []byte
			data, err = base64.URLEncoding.DecodeString(padded(params["data"]))
			if err != nil {
				return Profile{}, ErrInvalid
			}
			p, err = parseJSON(data)
		} else {
			p, err = parseURI(uri, params)
		}
	default:
		return Profile{}, ErrInvalid
	}
	if err != nil {
		return Profile{}, err
	}
	if err = p.Validate(); err != nil {
		return Profile{}, err
	}
	return p, nil
}

func parseJSON(data []byte) (Profile, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return Profile{}, ErrInvalid
	}
	allowed := map[string]bool{"version": true, "name": true, "server": true, "server_port": true, "password": true, "obfs_password": true, "server_name": true, "certificate": true}
	for key := range fields {
		if !allowed[key] {
			return Profile{}, ErrUnsupported
		}
	}
	field := func(key, fallback string) (string, error) {
		raw, ok := fields[key]
		if !ok {
			return fallback, nil
		}
		var value any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if decoder.Decode(&value) != nil {
			return "", ErrInvalid
		}
		switch v := value.(type) {
		case string:
			return v, nil
		case json.Number:
			return string(v), nil
		case bool:
			return strconv.FormatBool(v), nil
		case nil:
			return "null", nil
		default:
			return "", ErrInvalid
		}
	}
	integer := func(key string, fallback int) (int, error) {
		value, err := field(key, strconv.Itoa(fallback))
		if err != nil {
			return 0, err
		}
		number, err := strconv.Atoi(value)
		if err != nil {
			return 0, ErrInvalid
		}
		return number, nil
	}
	version, err := integer("version", 1)
	if err != nil || version != 1 {
		return Profile{}, ErrInvalid
	}
	server, err := field("server", "")
	if err != nil {
		return Profile{}, err
	}
	p := Profile{Server: server}
	values := []struct {
		key, fallback string
		target        *string
	}{
		{"name", server, &p.Name}, {"password", "", &p.Password}, {"obfs_password", "", &p.ObfsPassword}, {"server_name", server, &p.ServerName}, {"certificate", "", &p.Certificate},
	}
	for _, value := range values {
		*value.target, err = field(value.key, value.fallback)
		if err != nil {
			return Profile{}, err
		}
	}
	p.Port, err = integer("server_port", 443)
	if err != nil {
		return Profile{}, err
	}
	return p, nil
}

func parseURI(uri *url.URL, params map[string]string) (Profile, error) {
	if value, ok := params["insecure"]; ok && value != "0" && value != "false" {
		return Profile{}, ErrTLSRequired
	}
	if _, ok := params["pinSHA256"]; ok {
		return Profile{}, ErrFingerprint
	}
	for key := range params {
		if key != "sni" && key != "obfs" && key != "obfs-password" && key != "insecure" {
			return Profile{}, ErrUnsupportedOptions
		}
	}
	obfs, ok := params["obfs"]
	if ok && obfs != "salamander" {
		return Profile{}, ErrInvalid
	}
	if obfs == "salamander" && strings.TrimSpace(params["obfs-password"]) == "" {
		return Profile{}, ErrInvalid
	}
	if !ok && params["obfs-password"] != "" {
		return Profile{}, ErrInvalid
	}
	host := uri.Hostname()
	if !uriHost(host) {
		return Profile{}, ErrInvalid
	}
	if strings.Contains(host, ":") {
		// java.net.URI preserves the encoded IPv6 scope in its host.
		host = strings.Replace(host, "%", "%25", 1)
	}
	p := Profile{Name: host, Server: host, Port: 443, ObfsPassword: params["obfs-password"], ServerName: host}
	if strings.TrimSpace(uri.Fragment) != "" {
		p.Name = uri.Fragment
	}
	if value, ok := params["sni"]; ok {
		p.ServerName = value
	}
	if uri.Port() != "" {
		var err error
		p.Port, err = strconv.Atoi(uri.Port())
		if err != nil {
			return Profile{}, ErrInvalid
		}
	}
	if uri.User != nil {
		p.Password = uri.User.Username()
		if password, ok := uri.User.Password(); ok {
			p.Password += ":" + password
		}
	}
	return p, nil
}

func query(raw string) (map[string]string, error) {
	params := make(map[string]string)
	for _, part := range strings.Split(raw, "&") {
		if part == "" {
			continue
		}
		pair := strings.SplitN(part, "=", 2)
		key, err := url.PathUnescape(pair[0])
		if err != nil {
			return nil, err
		}
		value := ""
		if len(pair) == 2 {
			value, err = url.PathUnescape(pair[1])
			if err != nil {
				return nil, err
			}
		}
		params[key] = value
	}
	return params, nil
}

func uriHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}
	if scope := strings.IndexByte(host, '%'); scope > 0 && strings.Contains(host[:scope], ":") {
		return scope < len(host)-1 && net.ParseIP(host[:scope]) != nil
	}
	if host == "" {
		return false
	}
	labels := strings.Split(strings.TrimSuffix(host, "."), ".")
	if len(labels) > 1 {
		last := labels[len(labels)-1]
		if last == "" {
			return false
		}
		c := last[0]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	for _, label := range labels {
		if !hostnameLabel(label) {
			return false
		}
	}
	return true
}

func hostnameLabel(label string) bool {
	if label == "" || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for _, c := range label {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

func withinServerLimits(server string, port int) bool {
	return textLength(server) <= 253 && port >= 1 && port <= 65535
}

// ValidRelayAddress accepts a hostname or IPv4 literal and a single dial port.
func ValidRelayAddress(server string, port int) bool {
	if !withinServerLimits(server, port) {
		return false
	}
	for label := range strings.SplitSeq(strings.TrimSuffix(server, "."), ".") {
		if len(label) > 63 || !hostnameLabel(label) {
			return false
		}
	}
	return true
}

func (p Profile) Validate() error {
	invalidHost := func(value string) bool {
		return strings.TrimSpace(value) == "" || strings.ContainsFunc(value, func(c rune) bool { return unicode.IsSpace(c) || strings.ContainsRune("/@?#", c) })
	}
	if strings.TrimSpace(p.Name) == "" || textLength(p.Name) > 80 || invalidHost(p.Server) || !withinServerLimits(p.Server, p.Port) || strings.TrimSpace(p.Password) == "" || invalidHost(p.ServerName) {
		return ErrInvalid
	}
	if strings.TrimSpace(p.Certificate) != "" {
		if !strings.Contains(p.Certificate, "-----BEGIN CERTIFICATE-----") {
			return ErrInvalid
		}
		data := []byte(p.Certificate)
		count := 0
		for {
			block, rest := pem.Decode(data)
			if block == nil {
				break
			}
			if block.Type != "CERTIFICATE" {
				return ErrInvalid
			}
			if _, err := x509.ParseCertificate(block.Bytes); err != nil {
				return ErrInvalid
			}
			count++
			data = rest
		}
		if count == 0 || bytes.Contains(data, []byte("-----BEGIN")) {
			return ErrInvalid
		}
	}
	return nil
}

func textLength(value string) int { return len(utf16.Encode([]rune(value))) }
func padded(value string) string  { return value + strings.Repeat("=", (4-len(value)%4)%4) }
