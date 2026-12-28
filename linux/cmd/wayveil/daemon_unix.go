//go:build !windows

package main

import (
	"context"
	"os/signal"
	"syscall"
)

func runDaemon(ctx context.Context, run func(context.Context, func()) int) (int, error) {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return run(ctx, nil), nil
}
