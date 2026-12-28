package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

type ServerOptions struct {
	Peer      func(*net.UnixConn) (Peer, error)
	Authorize func(context.Context, Peer) (bool, string)
	Logger    *log.Logger
	Ready     func()
}

// LockState holds daemon ownership before startup recovers routes and DNS.
func LockState(directory, socket string) (*os.File, error) {
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(directory, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(lock); err != nil {
		lock.Close()
		return nil, err
	}
	if conn, err := net.DialTimeout("unix", socket, time.Second); err == nil {
		conn.Close()
		lock.Close()
		return nil, rpcError("unavailable")
	} else if !socketAbsent(err) {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

// Serve stops the tunnel and closes all clients within five seconds of cancellation.
func Serve(ctx context.Context, service *Service, path string, options ServerOptions) error {
	if options.Peer == nil {
		options.Peer = PeerCredentials
	}
	if options.Authorize == nil {
		options.Authorize = (Authorizer{}).Authorize
	}
	if options.Logger == nil {
		options.Logger = log.Default()
	}
	if err := prepareSocketDirectory(filepath.Dir(path)); err != nil {
		return rpcError("unavailable")
	}
	if info, err := os.Lstat(path); err == nil {
		if !isSocket(path, info) {
			return rpcError("unavailable")
		}
		old, dialErr := net.DialTimeout("unix", path, time.Second)
		if dialErr == nil {
			old.Close()
			return rpcError("unavailable")
		}
		if !socketAbsent(dialErr) {
			return rpcError("unavailable")
		}
		if os.Remove(path) != nil {
			return rpcError("unavailable")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return rpcError("unavailable")
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return rpcError("unavailable")
	}
	defer listener.Close()
	if setSocketPermissions(path) != nil {
		return rpcError("unavailable")
	}
	if options.Ready != nil {
		options.Ready()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var clients sync.Map
	var workers sync.WaitGroup
	workers.Go(func() { service.Run(ctx) })
	go func() {
		<-ctx.Done()
		listener.Close()
		clients.Range(func(key, value any) bool { key.(*net.UnixConn).Close(); return true })
	}()
	slots := make(chan struct{}, MaxClients)
	for {
		conn, acceptErr := listener.AcceptUnix()
		if acceptErr != nil {
			canceled := ctx.Err() != nil
			cancel()
			clients.Range(func(key, value any) bool { key.(*net.UnixConn).Close(); return true })
			stopped := make(chan struct{})
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			var stopErr error
			go func() { stopErr = service.Close(stopCtx); workers.Wait(); close(stopped) }()
			select {
			case <-stopped:
				if stopErr != nil {
					return safeError(stopErr)
				}
			case <-time.After(5 * time.Second):
				return rpcError("unavailable")
			}
			if canceled {
				return nil
			}
			return rpcError("unavailable")
		}
		select {
		case slots <- struct{}{}:
			clients.Store(conn, struct{}{})
			workers.Go(func() {
				defer func() { conn.Close(); clients.Delete(conn); <-slots }()
				if authorized(ctx, conn, options) {
					serveClient(ctx, conn, service)
				}
			})
		default:
			if authorized(ctx, conn, options) {
				_ = writeMessage(conn, response{Error: rpcError("too_many_clients")})
			}
			conn.Close()
		}
	}
}

func authorized(ctx context.Context, conn *net.UnixConn, options ServerOptions) bool {
	peer, err := options.Peer(conn)
	allowed, reason := false, "forbidden"
	if err == nil {
		allowed, reason = options.Authorize(ctx, peer)
	}
	// Only known decisions and kernel credentials may enter the log.
	if reason != "root" && reason != "group" && reason != "session" {
		reason = "forbidden"
	}
	if runtime.GOOS == "windows" {
		options.Logger.Printf("client authorization sid=%s session=%d pid=%d allowed=%t reason=%s", peer.SID, peer.SessionID, peer.PID, allowed, reason)
	} else {
		options.Logger.Printf("client authorization uid=%d pid=%d allowed=%t reason=%s", peer.UID, peer.PID, allowed, reason)
	}
	if !allowed {
		_ = writeMessage(conn, response{Error: rpcError("forbidden")})
	}
	return allowed
}

func writeMessage(conn net.Conn, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(data) > MaxLineBytes {
		failure := response{Error: rpcError("invalid_request")}
		if reply, ok := value.(response); ok {
			failure.ID = reply.ID
		}
		data, _ = json.Marshal(failure)
	}
	if err := conn.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	data = append(data, '\n')
	for len(data) > 0 {
		n, err := conn.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func serveClient(ctx context.Context, conn *net.UnixConn, service *Service) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	output := make(chan any, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer conn.Close()
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case value := <-output:
				if final, ok := value.(finalMessage); ok {
					_ = writeMessage(conn, final.value)
					close(final.ack)
					return
				}
				if writeMessage(conn, value) != nil {
					return
				}
			}
		}
	}()
	send := func(value any) bool {
		select {
		case output <- value:
			return true
		case <-ctx.Done():
			return false
		}
	}
	var unsubscribe func()
	defer func() {
		if unsubscribe != nil {
			unsubscribe()
		}
	}()
	reader := bufio.NewReaderSize(conn, MaxLineBytes+2)
	for {
		line, err := reader.ReadSlice('\n')
		if err != nil || len(line)-1 > MaxLineBytes {
			if err != io.EOF || len(line) > 0 {
				// The writer owns the connection; wait until the final error was sent.
				ack := make(chan struct{})
				select {
				case output <- finalMessage{response{Error: rpcError("invalid_request")}, ack}:
					select {
					case <-ack:
					case <-ctx.Done():
					}
				case <-ctx.Done():
				}
			}
			return
		}
		var req request
		if DecodeParams(bytes.TrimSuffix(line, []byte{'\n'}), &req) != nil || req.ID == nil || req.Method == "" || DecodeParams(req.Params, &map[string]json.RawMessage{}) != nil {
			if !send(response{ID: req.ID, Error: rpcError("invalid_request")}) {
				return
			}
			continue
		}
		if req.Method == "subscribe" {
			if DecodeParams(req.Params, &struct{}{}) != nil {
				if !send(response{ID: req.ID, Error: rpcError("invalid_request")}) {
					return
				}
				continue
			}
			if !send(response{ID: req.ID, Result: struct{}{}}) {
				return
			}
			if unsubscribe == nil {
				states, stop := service.Subscribe()
				unsubscribe = stop
				go func() {
					for {
						select {
						case <-ctx.Done():
							return
						case state, ok := <-states:
							if !ok {
								cancel()
								conn.Close()
								return
							}
							if !send(stateEvent{Event: "state", State: state}) {
								return
							}
						}
					}
				}()
			} else if !send(stateEvent{Event: "state", State: service.Snapshot()}) {
				return
			}
			continue
		}
		result, callErr := service.Handle(ctx, req.Method, req.Params)
		if callErr != nil {
			if !send(response{ID: req.ID, Error: safeError(callErr)}) {
				return
			}
		} else if !send(response{ID: req.ID, Result: result}) {
			return
		}
		select {
		case <-done:
			return
		default:
		}
	}
}

type finalMessage struct {
	value response
	ack   chan struct{}
}
