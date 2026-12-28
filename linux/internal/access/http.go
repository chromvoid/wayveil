package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"wayveil/linux/internal/socketmark"
)

const Origin = "https://link.chromvoid.com"
const maximumResponseBytes = 256 * 1024

// AppVersion is set with -ldflags '-X wayveil/linux/internal/access.AppVersion=...'.
var AppVersion = "0.1.0"

var validAppVersion = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,32}$`)

type HTTPClient struct {
	client     *http.Client
	appVersion string
}

func NewHTTPClient(transport http.RoundTripper) *HTTPClient {
	if transport == nil {
		transport = defaultTransport(nil)
	}
	version := ""
	if validAppVersion.MatchString(AppVersion) {
		version = AppVersion
	}
	return &HTTPClient{
		client: &http.Client{
			Transport: transport,
			Timeout:   10 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		appVersion: version,
	}
}

// ProtectSocket prepares a socket of the controller client so that it leaves through the physical network,
// outside the tunnel.
func ProtectSocket(network, address string, connection syscall.RawConn) error {
	return protectAccessSocket(network, address, connection)
}

// Resolver resolves names over the physical network's DNS servers, outside the tunnel, as the controller client does.
func Resolver(store *Store) *net.Resolver {
	return protectedResolver(protectAccessSocket, physicalDNS(store))
}

func protectAccessSocket(network, address string, connection syscall.RawConn) error {
	err := socketmark.Control(network, address, connection)
	// Access remains usable without the capabilities required to connect the VPN.
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		return nil
	}
	return err
}

func protectedTransport(control func(string, string, syscall.RawConn) error, source func() []string) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   control,
	}
	if source != nil {
		dialer.Resolver = protectedResolver(control, source)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = dialer.DialContext
	return transport
}

func protectedResolver(control func(string, string, syscall.RawConn) error, source func() []string) *net.Resolver {
	var next atomic.Uint64
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: control}
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		servers := source()
		if len(servers) == 0 {
			return nil, errors.New("The physical network is unavailable.")
		}
		server := servers[(next.Add(1)-1)%uint64(len(servers))]
		return dialer.DialContext(ctx, network, net.JoinHostPort(server, "53"))
	}}
}

func (s *Store) upstreamDNS(readFile func(string) ([]byte, error)) []string {
	servers := upstreamDNS(readFile)
	if len(servers) == 0 {
		backup, _ := s.read("resolv.conf.backup")
		servers = resolverServers(backup)
	}
	return servers
}

// Read the physical network's current DNS configuration.
func upstreamDNS(readFile func(string) ([]byte, error)) []string {
	data, _ := readFile("/etc/resolv.conf")
	servers := resolverServers(data)
	for _, server := range servers {
		if server == "127.0.0.53" || server == "127.0.0.54" {
			data, _ = readFile("/run/systemd/resolve/resolv.conf")
			return resolverServers(data)
		}
	}
	return servers
}

func resolverServers(data []byte) []string {
	var servers []string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" && fields[1] != "172.19.0.2" && net.ParseIP(fields[1]) != nil {
			servers = append(servers, fields[1])
		}
	}
	return servers
}

func (c *HTTPClient) AppVersion() string { return c.appVersion }

func (c *HTTPClient) Request(ctx context.Context, method, path, token string, body []byte) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, method, Origin+path, bytes.NewReader(body))
	if err != nil {
		return nil, Failure{Code: "network_error"}
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if c.appVersion != "" {
		request.Header.Set("X-Wayveil-App-Version", c.appVersion)
	}
	if path == "/v1/catalog" {
		request.Header.Set("X-Wayveil-Endpoint-Policy", "ipv6-first")
	}
	response, err := c.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, Failure{Code: "network_error"}
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maximumResponseBytes+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || len(data) > maximumResponseBytes {
		return nil, Failure{Code: "network_error"}
	}
	if response.StatusCode == http.StatusNoContent {
		return []byte("{}"), nil
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var failure struct {
			Error *string `json:"error"`
		}
		if json.Unmarshal(data, &failure) == nil && failure.Error != nil {
			return nil, Failure{Code: *failure.Error}
		}
		return nil, Failure{Code: "network_error"}
	}
	return data, nil
}
