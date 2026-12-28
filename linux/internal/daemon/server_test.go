package daemon

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"wayveil/linux/internal/access"
	"wayveil/linux/internal/profile"
	"wayveil/linux/internal/testutil"
	"wayveil/linux/internal/tunnel"
)

type lockedBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *lockedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(data)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}

type socketTransport struct {
	mu      sync.Mutex
	catalog []byte
	failure string
}

func (f *socketTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	status, body := http.StatusOK, f.catalog
	if f.failure != "" {
		status = http.StatusForbidden
		body, _ = json.Marshal(map[string]string{"error": f.failure})
	} else if request.URL.Path == "/v1/devices/enroll" {
		body = []byte(`{"device_id":"socket-device"}`)
	} else if request.Method == http.MethodDelete {
		status, body = http.StatusNoContent, nil
	}
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
}

type socketHarness struct {
	t       *testing.T
	path    string
	store   *access.Store
	service *Service
	tunnel  *tunnel.Fake
	logs    *lockedBuffer
	wire    *lockedBuffer
	cancel  context.CancelFunc
	stopped chan error
}

func startSocketHarness(t *testing.T, store *access.Store, transport http.RoundTripper, options ServerOptions) *socketHarness {
	t.Helper()
	if store == nil {
		store = access.NewStore(filepath.Join(t.TempDir(), "state"))
	}
	fake := tunnel.NewFake()
	service, err := NewService(Options{Store: store, Access: access.NewManager(store, access.NewHTTPClient(transport)), Tunnel: fake, Version: "test-version"})
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	options.Logger = log.New(logs, "", 0)
	if options.Peer == nil {
		options.Peer = func(*net.UnixConn) (Peer, error) { return Peer{UID: 0, PID: 27, LocalSystem: true}, nil }
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &socketHarness{t: t, path: filepath.Join(testutil.SocketDirectory(t), "run", "wayveil.sock"), store: store, service: service, tunnel: fake, logs: logs, wire: &lockedBuffer{}, cancel: cancel, stopped: make(chan error, 1)}
	ready := make(chan error, 1)
	onReady := options.Ready
	options.Ready = func() {
		err := testutil.AllowSocketUser(h.path)
		if err == nil && onReady != nil {
			onReady()
		}
		ready <- err
	}
	go func() { h.stopped <- Serve(ctx, service, h.path, options) }()
	t.Cleanup(func() { h.stop() })
	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("prepare test socket: %v", err)
		}
	case err := <-h.stopped:
		h.cancel = nil
		cancel()
		t.Fatalf("server stopped before listening: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("server did not listen")
	}
	return h
}

func (h *socketHarness) stop() {
	h.t.Helper()
	if h.cancel == nil {
		return
	}
	h.cancel()
	h.cancel = nil
	select {
	case err := <-h.stopped:
		if err != nil {
			h.t.Fatalf("Serve shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		h.t.Fatal("Serve shutdown exceeded five seconds")
	}
}

func (h *socketHarness) dial() net.Conn {
	h.t.Helper()
	conn, err := net.Dial("unix", h.path)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		h.t.Fatal(err)
	}
	return conn
}

func (h *socketHarness) read(reader *bufio.Reader) map[string]json.RawMessage {
	h.t.Helper()
	line, err := reader.ReadBytes('\n')
	if err != nil {
		h.t.Fatalf("read socket: %v", err)
	}
	h.wire.Write(line)
	var value map[string]json.RawMessage
	if json.Unmarshal(line, &value) != nil {
		h.t.Fatalf("response is not JSON: %q", line)
	}
	return value
}

func (h *socketHarness) rpc(method string, params any, wantCode string) map[string]json.RawMessage {
	h.t.Helper()
	if params == nil {
		params = struct{}{}
	}
	conn := h.dial()
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(map[string]any{"id": 13, "method": method, "params": params}); err != nil {
		h.t.Fatal(err)
	}
	reply := h.read(bufio.NewReader(conn))
	var failure RPCError
	if len(reply["error"]) != 0 && json.Unmarshal(reply["error"], &failure) != nil {
		h.t.Fatal("invalid error response")
	}
	if failure.Code != wantCode {
		h.t.Fatalf("%s error = %q, want %q", method, failure.Code, wantCode)
	}
	return reply
}

func (h *socketHarness) state() State {
	h.t.Helper()
	reply := h.rpc("status", nil, "")
	var state State
	if err := json.Unmarshal(reply["result"], &state); err != nil {
		h.t.Fatal(err)
	}
	return state
}

func (h *socketHarness) phase(want string) State {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		state := h.state()
		if state.Phase == want {
			return state
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("phase = %q, want %q", state.Phase, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func socketProfile(t *testing.T) (profile.Profile, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(19), NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return profile.Profile{Name: "Static", Server: "static.example.com", Port: 443, Password: "static-password-secret", ObfsPassword: "static-obfs-secret", ServerName: "static.example.com", Certificate: string(cert)}, strings.Split(string(cert), "\n")[1]
}

func socketCatalog(t *testing.T) ([]byte, string) {
	t.Helper()
	ticket := "secret-header." + base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"exp":%d}`, time.Now().Add(time.Hour).Unix())) + ".secret-signature"
	var nodes []any
	for _, id := range []string{"node-one", "node-two"} {
		nodes = append(nodes, map[string]any{"id": id, "name": id, "ready": true, "location": "Test", "port_mbps": 1000, "server": "managed.example.com", "server_port": 443, "ticket": ticket, "obfs_password": "managed-obfs-secret", "server_name": "managed.example.com", "certificate": "", "endpoints": []any{map[string]any{"id": "hy2", "kind": "hysteria2", "password": "endpoint-password-secret"}}})
	}
	data, err := json.Marshal(map[string]any{"device_id": "socket-device", "grant": map[string]any{"label": "Test access", "expires_at": 0}, "nodes": nodes})
	if err != nil {
		t.Fatal(err)
	}
	return data, ticket
}

func TestSocketMethodsSubscriptionsAndSecretBoundary(t *testing.T) {
	catalog, ticket := socketCatalog(t)
	transport := &socketTransport{catalog: catalog}
	h := startSocketHarness(t, nil, transport, ServerOptions{})
	for path, want := range map[string]os.FileMode{h.path: 0666, filepath.Dir(h.path): 0755} {
		info, err := os.Stat(path)
		if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != want {
			t.Fatalf("socket permissions for %s: %v, %v", path, info, err)
		}
	}
	if state := h.state(); state.Mode != "none" || state.Phase != "disconnected" || state.Version != "test-version" {
		t.Fatalf("initial state = %+v", state)
	}
	subscriber := h.dial()
	defer subscriber.Close()
	if err := json.NewEncoder(subscriber).Encode(map[string]any{"id": 1, "method": "subscribe", "params": struct{}{}}); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(subscriber)
	if reply := h.read(reader); len(reply["result"]) == 0 {
		t.Fatal("subscribe has no response")
	}
	initial := h.read(reader)
	var state State
	if string(initial["event"]) != `"state"` || json.Unmarshal(initial["state"], &state) != nil || state.Phase != "disconnected" {
		t.Fatal("subscribe did not send current state")
	}
	h.rpc("activate", map[string]string{"text": "invalid-invitation-secret"}, "invalid_invitation")
	h.rpc("import_profile", map[string]string{"text": "invalid-profile-secret"}, "invalid_profile")
	h.rpc("select", map[string]string{"node": "missing"}, "node_unavailable")
	h.rpc("refresh", nil, "unauthorized")
	h.rpc("connect", nil, "profile_required")
	p, certificateFragment := socketProfile(t)
	profileJSON, err := p.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	h.rpc("import_profile", map[string]string{"text": string(profileJSON)}, "")
	for {
		event := h.read(reader)
		if json.Unmarshal(event["state"], &state) == nil && state.Mode == "static" {
			break
		}
	}
	if err := subscriber.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		for {
			line, err := reader.ReadBytes('\n')
			h.wire.Write(line)
			if err != nil {
				return
			}
		}
	}()
	h.rpc("connect", nil, "")
	connected := h.phase("connected")
	h.rpc("refresh", nil, "unauthorized")
	state = h.state()
	if state.Phase != "connected" || state.Mode != "static" || state.Error != nil ||
		connected.Stats.ConnectedAt == nil || state.Stats.ConnectedAt == nil ||
		*state.Stats.ConnectedAt != *connected.Stats.ConnectedAt || h.tunnel.Stats().ConnectedAt == nil {
		t.Fatal("refresh stopped or changed the static connection")
	}
	invitationToken := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{29}, 32))
	invitation := "wayveil://invite#" + invitationToken
	for _, method := range []string{"activate", "import_profile", "remove_profile", "remove_access"} {
		params := any(struct{}{})
		if method == "activate" {
			params = map[string]string{"text": invitation}
		} else if method == "import_profile" {
			params = map[string]string{"text": string(profileJSON)}
		}
		h.rpc(method, params, "disconnect_first")
	}
	h.rpc("routing", nil, "")
	h.rpc("set_overrides", map[string]any{"direct": []string{"direct.example.com"}, "proxy": []string{"proxy.example.com"}}, "")
	h.rpc("set_overrides", map[string]any{"direct": []string{"invalid domain"}, "proxy": []string{}}, "invalid_domain")
	h.rpc("disconnect", nil, "")
	h.phase("disconnected")
	h.rpc("activate", map[string]string{"text": invitation}, "")
	accessValue, err := h.store.ReadAccess()
	if err != nil || accessValue == nil {
		t.Fatalf("saved access: %v", err)
	}
	if state := h.state(); state.Mode != "managed" || !state.Access.Activated || state.Profile == nil || state.Catalog == nil || len(state.Catalog.Nodes) != 2 {
		t.Fatalf("managed state = %+v", state)
	}
	h.rpc("activate", map[string]string{"text": invitation}, "already_activated")
	h.rpc("select", map[string]string{"node": "node-two"}, "")
	if state := h.state(); state.SelectedNode != "node-two" {
		t.Fatalf("selected node = %q", state.SelectedNode)
	}
	h.rpc("refresh", nil, "")
	transport.mu.Lock()
	transport.failure = "backend-error-secret"
	transport.mu.Unlock()
	h.rpc("refresh", nil, "network_error")
	if state := h.state(); state.AccessError == nil || *state.AccessError != "network_error" {
		t.Fatalf("safe access error = %v", state.AccessError)
	}
	transport.mu.Lock()
	transport.failure = ""
	transport.mu.Unlock()
	h.rpc("refresh", nil, "")
	h.rpc("remove_access", nil, "")
	if state := h.state(); state.Mode != "static" || state.Access.Activated || state.Catalog != nil {
		t.Fatalf("removed access state = %+v", state)
	}
	h.rpc("remove_profile", nil, "")
	if state := h.state(); state.Mode != "none" || state.Profile != nil {
		t.Fatalf("removed profile state = %+v", state)
	}
	h.rpc("import_profile", map[string]string{"text": string(profileJSON)}, "")
	h.rpc("activate", map[string]string{"text": invitation}, "")
	h.rpc("connect", nil, "")
	h.phase("connected")
	h.stop()
	if h.tunnel.Stats().ConnectedAt != nil {
		t.Fatal("shutdown left fake tunnel running")
	}
	if _, err := os.Stat(h.path); !os.IsNotExist(err) {
		t.Fatalf("shutdown left socket: %v", err)
	}
	select {
	case <-eventsDone:
	case <-time.After(time.Second):
		t.Fatal("subscriber did not close on shutdown")
	}
	allOutput := h.wire.String() + h.logs.String()
	for _, secret := range []string{p.Password, p.ObfsPassword, certificateFragment, invitationToken, invitation, accessValue.Token, accessValue.Installation, ticket, "secret-header", "secret-signature", "managed-obfs-secret", "endpoint-password-secret", "invalid-invitation-secret", "invalid-profile-secret", "backend-error-secret"} {
		if secret != "" && strings.Contains(allOutput, secret) {
			t.Fatalf("a secret escaped the daemon boundary (length %d)", len(secret))
		}
	}
	for _, field := range []string{`"password"`, `"certificate"`, `"token"`, `"ticket"`, `"invitation"`, `"endpoints"`, `"device_id"`} {
		if strings.Contains(h.wire.String(), field) {
			t.Fatalf("private field escaped daemon boundary: %s", field)
		}
	}
	restarted := startSocketHarness(t, h.store, transport, ServerOptions{})
	if state := restarted.state(); state.Phase != "disconnected" || state.Mode != "managed" || state.Profile == nil || !state.Access.Activated {
		t.Fatalf("restart state = %+v", state)
	}
	if restarted.tunnel.Stats().ConnectedAt != nil {
		t.Fatal("restart restored tunnel automatically")
	}
}

func TestSocketAuthorization(t *testing.T) {
	for _, test := range []struct {
		name    string
		uid     uint32
		group   bool
		session bool
		code    string
	}{
		{"root", 0, false, false, ""},
		{"group", 1001, true, false, ""},
		{"local session", 1002, false, true, ""},
		{"forbidden", 1003, false, false, "forbidden"},
	} {
		t.Run(test.name, func(t *testing.T) {
			a := Authorizer{GroupMember: func(Peer) bool { return test.group }, LocalSession: func(context.Context, uint32) bool { return test.session }}
			h := startSocketHarness(t, nil, &socketTransport{}, ServerOptions{Peer: func(*net.UnixConn) (Peer, error) { return Peer{UID: test.uid, PID: 9, LocalSystem: test.uid == 0}, nil }, Authorize: a.Authorize})
			if test.code == "" {
				h.rpc("status", nil, "")
				return
			}
			conn := h.dial()
			defer conn.Close()
			reply := h.read(bufio.NewReader(conn))
			var failure RPCError
			if json.Unmarshal(reply["error"], &failure) != nil || failure.Code != "forbidden" {
				t.Fatal("foreign uid did not receive forbidden")
			}
			var extra [1]byte
			if n, err := conn.Read(extra[:]); n != 0 || err != io.EOF {
				t.Fatalf("forbidden connection was not closed: n=%d err=%v", n, err)
			}
		})
	}
}

func TestSocketCatalogPollingFollowsSubscribers(t *testing.T) {
	service, manager, _, clock, path := stateService(t, 0)
	h := &socketHarness{t: t, path: path, wire: &lockedBuffer{}}
	select {
	case wait := <-clock.waits:
		t.Fatalf("scheduled catalog polling without subscribers: %v", wait.duration)
	case <-time.After(20 * time.Millisecond):
	}
	manager.mu.Lock()
	refreshes := manager.refreshes
	manager.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("catalog refreshes without subscribers = %d", refreshes)
	}
	conn := h.dial()
	defer conn.Close()
	if _, err := io.WriteString(conn, "{\"id\":1,\"method\":\"subscribe\",\"params\":{}}\n"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	h.read(reader)
	if initial := h.read(reader); string(initial["event"]) != `"state"` {
		t.Fatal("subscribe did not emit initial state")
	}
	clock.tick(t, 5*time.Second)
	deadline := time.Now().Add(3 * time.Second)
	for {
		state := h.state()
		if state.Catalog != nil && len(state.Catalog.Nodes) > 0 && state.Catalog.Nodes[0].Ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("five-second catalog poll did not publish the ready node")
		}
		time.Sleep(time.Millisecond)
	}
	clock.tick(t, 60*time.Second)
	deadline = time.Now().Add(3 * time.Second)
	for {
		manager.mu.Lock()
		refreshes = manager.refreshes
		manager.mu.Unlock()
		if refreshes == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("catalog refreshes after 5s and 60s polls = %d", refreshes)
		}
		time.Sleep(time.Millisecond)
	}
	// A third wait must be canceled when the last socket subscriber disappears.
	var pending serviceWait
	deadline = time.Now().Add(3 * time.Second)
	for pending.fire == nil {
		select {
		case wait := <-clock.waits:
			if wait.ctx.Err() == nil && wait.duration == 60*time.Second {
				pending = wait
			}
		case <-time.After(time.Until(deadline)):
			t.Fatal("ready catalog did not schedule the next 60-second poll")
		}
	}
	conn.Close()
	select {
	case <-pending.ctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("unsubscribing did not cancel catalog polling")
	}
	service.mu.Lock()
	subscribers := len(service.subscribers)
	service.mu.Unlock()
	manager.mu.Lock()
	refreshes = manager.refreshes
	manager.mu.Unlock()
	if subscribers != 0 || refreshes != 2 {
		t.Fatalf("after unsubscribe: subscribers=%d refreshes=%d", subscribers, refreshes)
	}
	select {
	case wait := <-clock.waits:
		if wait.ctx.Err() == nil {
			t.Fatalf("scheduled catalog polling after unsubscribe: %v", wait.duration)
		}
	case <-time.After(20 * time.Millisecond):
	}
}

func TestSocketValidationAndClientLimit(t *testing.T) {
	h := startSocketHarness(t, nil, &socketTransport{}, ServerOptions{})
	h.rpc("unknown", nil, "unknown_method")
	for _, method := range []string{"status", "subscribe", "activate", "import_profile", "remove_profile", "refresh", "select", "remove_access", "connect", "disconnect", "routing", "set_overrides"} {
		h.rpc(method, map[string]bool{"unknown": true}, "invalid_request")
	}
	for _, raw := range []string{
		`{"id":1,"method":"status","params":{},"unknown":true}`,
		`{"ID":1,"method":"status","params":{}}`,
		`{"id":1,"Method":"status","params":{}}`,
		`{"id":1,"method":"status","Params":{}}`,
		`{"id":1,"method":"status","params":null}`,
		`{"id":1,"method":"status","params":[]}`,
		`{"id":1,"method":"status"}`,
		`{"method":"status","params":{}}`,
		`{"id":1,"method":"status","params":{}} {}`,
		`{"id":1,"method":"activate","params":{"text":null}}`,
		`{"id":1,"method":"activate","params":{"Text":"secret"}}`,
		`{"id":1,"method":"select","params":{"node":null}}`,
		`{"id":1,"method":"select","params":{"Node":"node-one"}}`,
		`{"id":1,"method":"set_overrides","params":{"Direct":[],"proxy":[]}}`,
	} {
		conn := h.dial()
		if _, err := io.WriteString(conn, raw+"\n"); err != nil {
			t.Fatal(err)
		}
		reply := h.read(bufio.NewReader(conn))
		conn.Close()
		var failure RPCError
		if json.Unmarshal(reply["error"], &failure) != nil || failure.Code != "invalid_request" {
			t.Fatalf("invalid input accepted: %s", raw)
		}
	}
	// A full 64-KiB line is parsed; one byte more is rejected and closed.
	for _, length := range []int{MaxLineBytes, MaxLineBytes + 1} {
		conn := h.dial()
		prefix := `{"id":1,"method":"unknown","params":{"padding":"`
		suffix := `"}}`
		line := prefix + strings.Repeat("x", length-len(prefix)-len(suffix)) + suffix + "\n"
		if _, err := io.WriteString(conn, line); err != nil {
			t.Fatal(err)
		}
		reply := h.read(bufio.NewReader(conn))
		var failure RPCError
		if json.Unmarshal(reply["error"], &failure) != nil {
			t.Fatal("length validation did not return an error")
		}
		want := "unknown_method"
		if length > MaxLineBytes {
			want = "invalid_request"
		}
		if failure.Code != want {
			t.Fatalf("line length %d error=%q want=%q", length, failure.Code, want)
		}
		conn.Close()
	}
	h.stop()
	h = startSocketHarness(t, nil, &socketTransport{}, ServerOptions{})
	var clients []net.Conn
	defer func() {
		for _, conn := range clients {
			conn.Close()
		}
	}()
	for range MaxClients {
		conn := h.dial()
		clients = append(clients, conn)
		if _, err := io.WriteString(conn, "{\"id\":1,\"method\":\"status\",\"params\":{}}\n"); err != nil {
			t.Fatal(err)
		}
		if reply := h.read(bufio.NewReader(conn)); len(reply["result"]) == 0 {
			t.Fatal("client below limit rejected")
		}
	}
	conn := h.dial()
	defer conn.Close()
	reply := h.read(bufio.NewReader(conn))
	var failure RPCError
	if json.Unmarshal(reply["error"], &failure) != nil || failure.Code != "too_many_clients" {
		t.Fatal("33rd client did not receive too_many_clients")
	}
}
