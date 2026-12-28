//go:build linux && cgo

package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"wayveil/linux/internal/gateway"
)

func TestGatewayPassesNodeToTheRun(t *testing.T) {
	var got gateway.Options
	runGatewayService = func(_ context.Context, options gateway.Options) error { got = options; return nil }
	defer func() { runGatewayService = gateway.Run }()
	dir := t.TempDir()
	args := []string{"gateway", "--uplink", "uplink", "--dns", "192.0.2.53", "--status", filepath.Join(dir, "status.json"),
		"--state-dir", filepath.Join(dir, "state"), "--node", "nl-01"}
	var output, stderr bytes.Buffer
	if code := run(context.Background(), append(args, "--fallback-relay", "ru-02=192.0.2.31:24002"), strings.NewReader(""), &output, &stderr); code != 0 || got.Node != "nl-01" || got.Fallback.ID != "ru-02" || got.Fallback.Server != "192.0.2.31" || got.Fallback.Port != 24002 || got.Relay != "" {
		t.Fatalf("fallback relay: code=%d fallback=%+v stderr=%q", code, got.Fallback, stderr.String())
	}
	if code := run(context.Background(), append(args, "--endpoints", "A"), strings.NewReader(""), &output, &stderr); code != 0 || got.Node != "nl-01" || len(got.Endpoints) != 1 {
		t.Fatalf("gateway run: code=%d node=%q endpoints=%v stderr=%q", code, got.Node, got.Endpoints, stderr.String())
	}
	if code := run(context.Background(), append(args, "--relay", "ru-01"), strings.NewReader(""), &output, &stderr); code != 0 || got.Node != "nl-01" || got.Relay != "ru-01" || len(got.Endpoints) != 0 {
		t.Fatalf("gateway run: code=%d node=%q relay=%q endpoints=%v stderr=%q", code, got.Node, got.Relay, got.Endpoints, stderr.String())
	}
}
