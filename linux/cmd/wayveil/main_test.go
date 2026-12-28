package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"testing"
	"time"
	"wayveil/linux/internal/daemon"
	"wayveil/linux/internal/testutil"
)

func TestCLICommandsUseSocket(t *testing.T) {
	profileFile := filepath.Join(t.TempDir(), "profile.json")
	if err := os.WriteFile(profileFile, []byte("profile-input"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, input, method, parameter, value, expected string
		errorCode                                       string
		exitCode                                        int
		args                                            []string
	}{
		{name: "status", args: []string{"status"}, method: "status", expected: "State: disconnected"},
		{name: "json", args: []string{"status", "--json"}, method: "status", expected: `"phase":"disconnected"`},
		{name: "nodes", args: []string{"nodes"}, method: "status", expected: "* node-1"},
		{name: "activation stdin", args: []string{"activate"}, input: "invitation-secret\n", method: "activate", parameter: "text", value: "invitation-secret", expected: "Access activated."},
		{name: "activation argument", args: []string{"activate", "argument-secret"}, method: "activate", parameter: "text", value: "argument-secret", expected: "Access activated."},
		{name: "import stdin", args: []string{"import", "-"}, input: "profile-secret", method: "import_profile", parameter: "text", value: "profile-secret", expected: "Profile imported."},
		{name: "import file", args: []string{"import", profileFile}, method: "import_profile", parameter: "text", value: "profile-input", expected: "Profile imported."},
		{name: "remove profile", args: []string{"remove-profile"}, method: "remove_profile", expected: "Profile removed."},
		{name: "select", args: []string{"select", "node-1"}, method: "select", parameter: "node", value: "node-1", expected: "Node selected."},
		{name: "refresh", args: []string{"refresh"}, method: "refresh", expected: "Access refreshed."},
		{name: "remove access", args: []string{"remove-access"}, input: "yes\n", method: "remove_access", expected: "Access removed."},
		{name: "remove access yes", args: []string{"remove-access", "--yes"}, method: "remove_access", expected: "Access removed."},
		{name: "connect", args: []string{"connect"}, method: "connect", expected: "Connection requested."},
		{name: "disconnect", args: []string{"disconnect"}, method: "disconnect", expected: "Disconnected."},
		{name: "error code and message", args: []string{"activate", "argument-secret"}, method: "activate", errorCode: "disconnect_first", exitCode: 1, expected: "disconnect_first: Disconnect before changing access or the static profile."},
		{name: "unknown server error sanitized", args: []string{"refresh"}, method: "refresh", errorCode: "secret-backend-code", exitCode: 1, expected: "network_error: The access service could not be reached."},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(testutil.SocketDirectory(t), "wayveil.sock")
			listener, err := net.Listen("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				connection, err := listener.Accept()
				if err != nil {
					t.Error(err)
					return
				}
				defer connection.Close()
				_ = connection.SetDeadline(time.Now().Add(3 * time.Second))
				var request struct {
					ID     int64             `json:"id"`
					Method string            `json:"method"`
					Params map[string]string `json:"params"`
				}
				if err := json.NewDecoder(bufio.NewReader(connection)).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				if request.Method != test.method || test.parameter != "" && request.Params[test.parameter] != test.value {
					t.Errorf("Unexpected method or params for %s", test.name)
				}
				if test.errorCode != "" {
					if err := json.NewEncoder(connection).Encode(map[string]any{"id": request.ID, "error": map[string]string{"code": test.errorCode, "message": "secret-backend-message"}}); err != nil {
						t.Error(err)
					}
					return
				}
				result := json.RawMessage(`{"phase":"disconnected","mode":"managed","selected_node":"node-1","catalog":{"label":"Access","nodes":[{"id":"node-1","name":"Node","ready":true}]}}`)
				if err := json.NewEncoder(connection).Encode(struct {
					ID     int64           `json:"id"`
					Result json.RawMessage `json:"result"`
				}{request.ID, result}); err != nil {
					t.Error(err)
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var output, errorOutput bytes.Buffer
			args := append([]string{"--socket", path}, test.args...)
			if code := run(ctx, args, strings.NewReader(test.input), &output, &errorOutput); code != test.exitCode {
				t.Fatalf("exit=%d stderr=%s", code, errorOutput.String())
			}
			<-done
			if !strings.Contains(output.String()+errorOutput.String(), test.expected) {
				t.Fatalf("output=%q", output.String())
			}
			for _, secret := range []string{"invitation-secret", "argument-secret", "profile-secret", "profile-input", "secret-backend-message", "secret-backend-code"} {
				if strings.Contains(output.String()+errorOutput.String(), secret) {
					t.Fatal("CLI exposed secret input")
				}
			}
		})
	}
}

func TestCLIHelpConfirmationAndErrors(t *testing.T) {
	for _, test := range []struct {
		args            []string
		input, expected string
		code            int
	}{
		{args: []string{"--help"}, expected: "keep invitation links out of shell history", code: 0},
		{args: []string{"activate", "--help"}, expected: "read stdin", code: 0},
		{args: []string{"version"}, expected: "wayveil dev", code: 0},
		{args: []string{"remove-access"}, input: "no\n", expected: "cancelled:", code: 1},
		{args: []string{"status", "secret-extra-argument"}, expected: "invalid_arguments:", code: 1},
		{args: []string{"--socket"}, expected: "invalid_arguments:", code: 1},
		{args: []string{"--socket", ""}, expected: "invalid_arguments:", code: 1},
		{args: []string{"import", "/missing-profile-file"}, expected: "input_error:", code: 1},
		{args: []string{"unknown-secret-command"}, expected: "unknown_command:", code: 1},
	} {
		var output, errorOutput bytes.Buffer
		code := run(context.Background(), test.args, strings.NewReader(test.input), &output, &errorOutput)
		combined := output.String() + errorOutput.String()
		if code != test.code || !strings.Contains(combined, test.expected) {
			t.Errorf("args=%v exit=%d output=%q", test.args, code, combined)
		}
		if strings.Contains(combined, "secret-extra-argument") || strings.Contains(combined, "unknown-secret-command") {
			t.Fatal("CLI echoed an invalid argument")
		}
	}
}

func TestGatewayArguments(t *testing.T) {
	valid := []string{"gateway", "--uplink", "uplink", "--dns", "192.0.2.53", "--status", "/tmp/status.json"}
	for _, extra := range [][]string{
		{"--dns", "::1"}, {"--dns", "192.0.2.53,"}, {"--mtu", "0"},
		{"--fakeip-dir", "leases"}, {"--policy-socks", "--fakeip-dir", "leases", "--udp-map", "bindings"},
		{"--udp-map", "bindings"}, {"--policy-socks", "--udp-map", "bindings", "--interface", "uplink"},
		{"--policy-socks", "--mtu", "1400"}, {"--policy-socks", "--interface", "tun0"},
		{"--policy-socks", "--address", "172.19.0.1/30"}, {"--policy-socks", "--max-sessions", "2048"},
		{"--max-sessions", "0"}, {"--udp-retry", "0s"}, {"--udp-retry", "invalid"},
		{"--interface", "uplink"}, {"--address", "::1/128"}, {"--endpoints", "A,"},
		{"--node", ""}, {"--node", "nl-01,us-01"}, {"--node", " nl-01"}, {"--node", strings.Repeat("n", 81)},
		{"--relay", "ru-01"}, {"--node", "nl-01", "--relay="}, {"--node", "nl-01", "--relay", "ru-01,us-01"},
		{"--node", "nl-01", "--relay", "ru-01", "--endpoints", "A"},
		{"--node", "nl-01", "--relay", "ru-01", "--relay", "us-01"},
		{"--fallback-relay", "ru-02=192.0.2.31"},
		{"--node", "gb-01", "--fallback-relay", "ru-02=127.0.0.1"},
		{"--node", "gb-01", "--fallback-relay", "ru-02=192.0.2.31:53"},
		{"--node", "gb-01", "--relay", "ru-01", "--fallback-relay", "ru-02=192.0.2.31"},
		{"--node", "nl-01", "--relay", "ru-01", "--node", "us-01"},
		{"--socket", "/tmp/client.sock"}, {"unexpected-secret"},
	} {
		var output, stderr bytes.Buffer
		args := append(append([]string{}, valid...), extra...)
		if code := run(context.Background(), args, strings.NewReader(""), &output, &stderr); code != 2 || strings.Count(stderr.String(), "\n") != 1 ||
			!strings.HasPrefix(stderr.String(), "invalid_arguments: ") {
			t.Fatalf("gateway invalid arguments: code=%d stderr=%q", code, stderr.String())
		}
		if strings.Contains(stderr.String(), "unexpected-secret") {
			t.Fatal("Gateway echoed an invalid argument")
		}
	}
	for _, missing := range [][]string{
		{"gateway"}, {"gateway", "--uplink", "uplink", "--dns", "192.0.2.53"},
		{"--socket", "/tmp/client.sock", "gateway", "--help"},
		{"gateway", "--dns", "192.0.2.53", "--status", "/tmp/status.json"},
		{"gateway", "--uplink", "uplink", "--status", "/tmp/status.json"},
	} {
		var output, stderr bytes.Buffer
		if code := run(context.Background(), missing, strings.NewReader(""), &output, &stderr); code != 2 || strings.Count(stderr.String(), "\n") != 1 {
			t.Fatalf("gateway missing arguments: code=%d stderr=%q", code, stderr.String())
		}
	}
	var parsed gatewayArguments
	startGateway = func(_ context.Context, values gatewayArguments, _ io.Writer) int { parsed = values; return 0 }
	defer func() { startGateway = runGateway }()
	if code := run(context.Background(), append(valid, "--policy-socks"), strings.NewReader(""), io.Discard, io.Discard); code != 0 || !parsed.policySocks {
		t.Fatal("gateway did not enable the SOCKS policy path")
	}
	for _, node := range []string{"", "nl-01", strings.Repeat("n", 80)} {
		args := append([]string{}, valid...)
		if node != "" {
			args = append(args, "--node", node)
		}
		var output, stderr bytes.Buffer
		if code := run(context.Background(), args, strings.NewReader(""), &output, &stderr); code != 0 || parsed.node != node {
			t.Fatalf("gateway --node %q: code=%d node=%q stderr=%q", node, code, parsed.node, stderr.String())
		}
	}
	var output, stderr bytes.Buffer
	if code := run(context.Background(), []string{"gateway", "--help"}, strings.NewReader(""), &output, &stderr); code != 0 || !strings.Contains(output.String(), "--max-sessions") ||
		!strings.Contains(output.String(), "--node ID keeps this run on node ID") || stderr.Len() != 0 {
		t.Fatalf("gateway help: code=%d stdout=%q stderr=%q", code, output.String(), stderr.String())
	}
}

// TestDaemonSignals covers signal handling and persisted state without a working transport.
// The privileged tunnel integration test covers SIGTERM while connected.
func TestDaemonSignals(t *testing.T) {
	if os.Getenv("WAYVEIL_DAEMON_TEST") == "stdin" {
		os.Args = []string{"wayveil", "remove-access"}
		main()
		return
	}
	if os.Getenv("WAYVEIL_DAEMON_TEST") == "1" {
		os.Args = []string{"wayveil", "daemon", "--state-dir", os.Getenv("WAYVEIL_TEST_STATE_DIR"), "--socket", os.Getenv("WAYVEIL_TEST_SOCKET")}
		main()
		return
	}
	if runtime.GOOS != "linux" || os.Getuid() != 0 {
		t.Skip("The signal integration test uses Linux root peer credentials.")
	}
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(signal.String(), func(t *testing.T) {
			t.Run("stdin", func(t *testing.T) {
				command := exec.Command(os.Args[0], "-test.run=^TestDaemonSignals$")
				command.Env = append(os.Environ(), "WAYVEIL_DAEMON_TEST=stdin")
				input, err := command.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				defer input.Close()
				output, err := command.StderrPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := command.Start(); err != nil {
					t.Fatal(err)
				}
				defer command.Process.Kill()
				const prompt = "Revoke and remove this device's access? [y/N] "
				ready := make(chan error, 1)
				go func() {
					data := make([]byte, len(prompt))
					_, err := io.ReadFull(output, data)
					if err == nil && string(data) != prompt {
						err = fmt.Errorf("Unexpected confirmation prompt: %q", data)
					}
					ready <- err
				}()
				select {
				case err := <-ready:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("CLI did not reach its stdin confirmation prompt.")
				}
				if err := command.Process.Signal(signal); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- command.Wait() }()
				select {
				case err := <-done:
					status, ok := command.ProcessState.Sys().(syscall.WaitStatus)
					if err == nil || !ok || !status.Signaled() || status.Signal() != signal {
						t.Fatalf("CLI exit: error=%v status=%v, want signal %s", err, command.ProcessState, signal)
					}
				case <-time.After(time.Second):
					t.Fatal("CLI ignored the signal while waiting for stdin.")
				}
			})
			directory := t.TempDir()
			stateDirectory := filepath.Join(directory, "state")
			socket := filepath.Join(directory, "run", "wayveil.sock")
			start := func() (*exec.Cmd, *bytes.Buffer) {
				t.Helper()
				command := exec.Command(os.Args[0], "-test.run=^TestDaemonSignals$")
				command.Env = append(os.Environ(), "WAYVEIL_DAEMON_TEST=1", "WAYVEIL_TEST_STATE_DIR="+stateDirectory, "WAYVEIL_TEST_SOCKET="+socket)
				var logs bytes.Buffer
				command.Stdout, command.Stderr = &logs, &logs
				if err := command.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = command.Process.Kill() })
				deadline := time.Now().Add(3 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := os.Stat(socket); err == nil {
						return command, &logs
					}
					time.Sleep(10 * time.Millisecond)
				}
				t.Fatal("Daemon did not create its socket.")
				return nil, nil
			}
			stop := func(command *exec.Cmd, logs *bytes.Buffer) {
				t.Helper()
				started := time.Now()
				if err := command.Process.Signal(signal); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- command.Wait() }()
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("Daemon exit: %v; logs: %s", err, logs.String())
					}
				case <-time.After(5 * time.Second):
					t.Fatal("Daemon did not stop within five seconds.")
				}
				if elapsed := time.Since(started); elapsed >= 5*time.Second {
					t.Fatalf("Shutdown took %s", elapsed)
				}
				if _, err := os.Stat(socket); !os.IsNotExist(err) {
					t.Fatalf("Socket remains after shutdown: %v", err)
				}
				if strings.Contains(logs.String(), "signal-test-secret") {
					t.Fatal("Daemon logs exposed the profile password.")
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			command, logs := start()
			if err := daemon.Call(ctx, socket, "import_profile", map[string]string{"text": `{"version":1,"name":"Signal test","server":"vpn.example","server_port":443,"password":"signal-test-secret"}`}, nil); err != nil {
				t.Fatal(err)
			}
			if err := daemon.Call(ctx, socket, "connect", struct{}{}, nil); err != nil && daemon.ErrorCode(err) != "permission_denied" {
				t.Fatal(err)
			}
			var current daemon.State
			if err := daemon.Call(ctx, socket, "status", struct{}{}, &current); err != nil {
				t.Fatalf("Daemon stopped after a connection attempt: %v", err)
			}
			stop(command, logs)
			if _, err := os.Stat(filepath.Join(stateDirectory, "profile.json")); err != nil {
				t.Fatalf("Persisted profile missing after shutdown: %v", err)
			}
			command, logs = start()
			var state daemon.State
			if err := daemon.Call(ctx, socket, "status", struct{}{}, &state); err != nil {
				t.Fatal(err)
			}
			if state.Phase != "disconnected" || state.Mode != "static" {
				t.Fatalf("Restart state: phase=%s mode=%s", state.Phase, state.Mode)
			}
			stop(command, logs)
		})
	}
}
