package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"time"
)

// Call makes one request to the same API used by subscribers and desktop clients.
func Call(ctx context.Context, path, method string, params, result any) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return rpcError("unavailable")
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline := time.Now().Add(2 * time.Minute)
	if value, ok := ctx.Deadline(); ok {
		deadline = value
	}
	if conn.SetDeadline(deadline) != nil {
		return rpcError("unavailable")
	}
	if params == nil {
		params = struct{}{}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return rpcError("invalid_request")
	}
	id := int64(1)
	data, err := json.Marshal(request{ID: &id, Method: method, Params: raw})
	if err != nil || len(data) > MaxLineBytes {
		return rpcError("invalid_request")
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		return rpcError("unavailable")
	}
	line, err := bufio.NewReaderSize(conn, MaxLineBytes+2).ReadSlice('\n')
	if err != nil || len(line)-1 > MaxLineBytes {
		return rpcError("unavailable")
	}
	var reply struct {
		ID     *int64          `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *RPCError       `json:"error"`
	}
	if DecodeParams(line, &reply) != nil {
		return rpcError("unavailable")
	}
	if reply.Error != nil {
		return safeError(reply.Error)
	}
	if reply.ID == nil || *reply.ID != id || len(reply.Result) == 0 {
		return rpcError("unavailable")
	}
	if result != nil && json.Unmarshal(reply.Result, result) != nil {
		return rpcError("unavailable")
	}
	return nil
}
