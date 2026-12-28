package main

import (
	"context"
	"os"
	"os/signal"
	"sync/atomic"

	"golang.org/x/sys/windows/svc"
)

func runDaemon(ctx context.Context, run func(context.Context, func()) int) (int, error) {
	isService, err := svc.IsWindowsService()
	if err != nil {
		return 1, err
	}
	if !isService {
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
		defer stop()
		return run(ctx, nil), nil
	}
	handler := &windowsService{ctx: ctx, run: run}
	handler.result.Store(1)
	if err := svc.Run("Wayveil", handler); err != nil {
		return 1, err
	}
	return int(handler.result.Load()), nil
}

type windowsService struct {
	ctx    context.Context
	run    func(context.Context, func()) int
	result atomic.Int32
}

func (s *windowsService) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	status := svc.Status{State: svc.StartPending, WaitHint: 10000}
	changes <- status
	done := make(chan int, 1)
	ready := make(chan struct{})
	go func() { done <- s.run(ctx, func() { close(ready) }) }()
	finish := func(code int) (bool, uint32) {
		s.result.Store(int32(code))
		return code != 0, uint32(code)
	}
	stop := func() (bool, uint32) {
		changes <- svc.Status{State: svc.StopPending, WaitHint: 10000}
		cancel()
		return finish(<-done)
	}
	for {
		select {
		case <-ready:
			ready = nil
			status = svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
			changes <- status
		case code := <-done:
			return finish(code)
		case <-ctx.Done():
			return stop()
		case request, ok := <-requests:
			if !ok {
				return stop()
			}
			switch request.Cmd {
			case svc.Interrogate:
				changes <- status
			case svc.Stop, svc.Shutdown:
				return stop()
			}
		}
	}
}
