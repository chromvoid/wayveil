package access

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type accessRawConn struct {
	err   error
	calls int
}

func (c *accessRawConn) Control(func(uintptr)) error { c.calls++; return c.err }
func (c *accessRawConn) Read(func(uintptr) bool) error {
	return errors.New("unexpected raw socket read")
}
func (c *accessRawConn) Write(func(uintptr) bool) error {
	return errors.New("unexpected raw socket write")
}

func TestAccessSocketProtectionWithoutCapabilities(t *testing.T) {
	for _, network := range []string{"tcp", "udp"} {
		for _, injected := range []error{syscall.EPERM, syscall.EACCES, os.NewSyscallError("setsockopt", syscall.EPERM), syscall.EBADF} {
			t.Run(network+"/"+injected.Error(), func(t *testing.T) {
				connection := &accessRawConn{err: injected}
				err := protectAccessSocket(network, "192.0.2.53:53", connection)
				if connection.calls != 1 {
					t.Fatalf("socket marking attempts = %d, want 1", connection.calls)
				}
				if errors.Is(injected, syscall.EBADF) {
					if !errors.Is(err, syscall.EBADF) {
						t.Fatalf("non-permission error was lost: %v", err)
					}
				} else if err != nil {
					t.Fatalf("access requires VPN capabilities: %v", err)
				}
			})
		}
	}
}

func TestAccessResolverCapturesOriginalUpstream(t *testing.T) {
	for _, test := range []struct {
		name, original, resolved string
		want                     []string
	}{
		{"plain", "nameserver 172.19.0.2\nnameserver 192.0.2.53\nnameserver 2001:db8::53\n", "", []string{"192.0.2.53", "2001:db8::53"}},
		{"resolved", "nameserver 127.0.0.53\n", "nameserver 172.19.0.2\nnameserver 192.0.2.54\n", []string{"192.0.2.54"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := upstreamDNS(func(path string) ([]byte, error) {
				if path == "/run/systemd/resolve/resolv.conf" {
					return []byte(test.resolved), nil
				}
				return []byte(test.original), nil
			})
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("upstream DNS = %v, want %v", got, test.want)
			}
		})
	}
}

func TestAccessTransportProtectsHTTPAndDNS(t *testing.T) {
	client := NewHTTPClient(nil)
	if _, ok := client.client.Transport.(*http.Transport); !ok {
		t.Fatal("default access transport is not protected")
	}
	if runtime.GOOS == "windows" {
		server := httptest.NewServer(http.HandlerFunc(func(output http.ResponseWriter, _ *http.Request) {
			output.WriteHeader(http.StatusNoContent)
		}))
		defer server.Close()
		response, err := client.client.Get(server.URL)
		if err != nil {
			t.Fatalf("Default Windows HTTP transport: %v", err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("Default Windows HTTP status = %d", response.StatusCode)
		}
	}
	for _, test := range []struct{ name, address, network, initialDNS, currentDNS, savedDNS, wantDNS string }{
		{"http", "127.0.0.1:443", "tcp", "", "", "", ""},
		{"no physical DNS", "wayveil-mark-test.invalid:443", "", "", "", "", ""},
		{"dns refresh", "wayveil-mark-test.invalid:443", "udp", "nameserver 192.0.2.53\n", "nameserver 172.19.0.2\nnameserver 192.0.2.54\n", "nameserver 192.0.2.53\n", "192.0.2.54:53"},
		{"connected after empty startup DNS", "wayveil-mark-test.invalid:443", "udp", "", "nameserver 172.19.0.2\n", "nameserver 192.0.2.54\n", "192.0.2.54:53"},
		{"connected after loopback startup DNS", "wayveil-mark-test.invalid:443", "udp", "nameserver 127.0.0.1\n", "nameserver 172.19.0.2\n", "nameserver 192.0.2.54\n", "192.0.2.54:53"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var networks []string
			var mu sync.Mutex
			blocked := errors.New("protected socket test")
			store := NewStore(t.TempDir())
			resolverContent := test.initialDNS
			transport := protectedTransport(func(network, address string, _ syscall.RawConn) error {
				if strings.HasPrefix(network, "udp") && address != test.wantDNS {
					t.Errorf("DNS socket destination = %s, want %s", address, test.wantDNS)
				}
				mu.Lock()
				networks = append(networks, network)
				mu.Unlock()
				return blocked
			}, func() []string {
				return store.upstreamDNS(func(string) ([]byte, error) { return []byte(resolverContent), nil })
			})
			resolverContent = test.savedDNS
			if err := store.write("resolv.conf.backup", []byte(resolverContent)); err != nil {
				t.Fatal(err)
			}
			resolverContent = test.currentDNS
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			connection, err := transport.DialContext(ctx, "tcp", test.address)
			if err == nil {
				connection.Close()
				t.Fatal("socket protection failure was ignored")
			}
			mu.Lock()
			defer mu.Unlock()
			if test.network == "" {
				if len(networks) != 0 || !strings.Contains(err.Error(), "The physical network is unavailable.") {
					t.Fatalf("empty DNS source: protected networks = %v, error = %v", networks, err)
				}
				return
			}
			if len(networks) == 0 {
				t.Fatal("socket protection was not called")
			}
			for _, network := range networks {
				if !strings.HasPrefix(network, test.network) {
					t.Fatalf("protected network = %q, want %s", network, test.network)
				}
			}
		})
	}
}

type httpRoundTripFunc func(*http.Request) (*http.Response, error)

func (f httpRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func httpResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestHTTPResponseHandling(t *testing.T) {
	for _, test := range []struct {
		name, body, code string
		status           int
	}{
		{"server error", `{"error":"access_expired"}`, "access_expired", 403},
		{"empty error body", "", "network_error", 503},
		{"missing error code", `{"message":"unavailable"}`, "network_error", 500},
		{"non-string error code", `{"error":123}`, "network_error", 400},
		{"oversized success", strings.Repeat(" ", maximumResponseBytes+1), "network_error", 200},
		{"oversized error", strings.Repeat(" ", maximumResponseBytes+1), "network_error", 500},
		{"maximum accepted", strings.Repeat(" ", maximumResponseBytes), "", 200},
		{"no content", "", "", 204},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := NewHTTPClient(httpRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return httpResponse(test.status, test.body), nil
			}))
			data, err := client.Request(context.Background(), "GET", "/v1/catalog", "", nil)
			if test.code != "" {
				var failure Failure
				if !errors.As(err, &failure) || failure.Code != test.code {
					t.Fatalf("error = %v, want %s", err, test.code)
				}
				return
			}
			want := test.body
			if test.status == http.StatusNoContent {
				want = "{}"
			}
			if err != nil || string(data) != want {
				t.Fatalf("response length = %d, error = %v, want length %d", len(data), err, len(want))
			}
		})
	}
	client := NewHTTPClient(httpRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("transport failure")
	}))
	_, err := client.Request(context.Background(), "GET", "/v1/catalog", "", nil)
	var failure Failure
	if !errors.As(err, &failure) || failure.Code != "network_error" {
		t.Fatalf("transport error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = client.Request(ctx, "GET", "/v1/catalog", "", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation error = %v", err)
	}
}

func TestHTTPVersionHeadersAndPolicy(t *testing.T) {
	original := AppVersion
	t.Cleanup(func() { AppVersion = original })
	for _, version := range []string{"0.1.0", "1.2.3+test", "invalid version", strings.Repeat("x", 33), "", "1.0\n"} {
		AppVersion = version
		wantVersion := ""
		if version == "0.1.0" || version == "1.2.3+test" {
			wantVersion = version
		}
		client := NewHTTPClient(httpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.String() != Origin+"/v1/devices/enroll" || request.Method != "POST" {
				t.Fatalf("request = %s %s", request.Method, request.URL)
			}
			if request.Header.Get("Authorization") != "Bearer secret" || request.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("headers missing: %v", request.Header)
			}
			if request.Header.Get("X-Wayveil-App-Version") != wantVersion {
				t.Fatalf("version header = %q, want %q", request.Header.Get("X-Wayveil-App-Version"), wantVersion)
			}
			return httpResponse(200, "{}"), nil
		}))
		if client.AppVersion() != wantVersion || client.client.Timeout != 10*time.Second || client.client.Jar != nil {
			t.Fatalf("unexpected client policy: %+v", client.client)
		}
		if client.client.CheckRedirect(&http.Request{}, nil) != http.ErrUseLastResponse {
			t.Fatal("redirects are enabled")
		}
		if _, err := client.Request(context.Background(), "POST", "/v1/devices/enroll", "secret", []byte("{}")); err != nil {
			t.Fatal(err)
		}
	}
	requests := 0
	client := NewHTTPClient(httpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		if request.Header.Get("Cookie") != "" || request.Header.Get("Authorization") != "" || request.Header.Get("Content-Type") != "" {
			t.Fatalf("unexpected headers: %v", request.Header)
		}
		result := httpResponse(302, `{"error":"redirect_rejected"}`)
		result.Header.Set("Location", "https://example.com/")
		result.Header.Set("Set-Cookie", "session=secret")
		return result, nil
	}))
	for range 2 {
		_, err := client.Request(context.Background(), "GET", "/v1/catalog", "", nil)
		var failure Failure
		if !errors.As(err, &failure) || failure.Code != "redirect_rejected" {
			t.Fatalf("redirect error = %v", err)
		}
	}
	if requests != 2 {
		t.Fatalf("transport calls = %d, want 2", requests)
	}
}
