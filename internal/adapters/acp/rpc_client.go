package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

type pendingCall struct {
	ch chan rpcMessage
}

type rpcClient struct {
	ctx        context.Context
	stream     Stream
	state      *streamState
	permPol    permissionPolicy
	onProgress func(string)

	nextID atomic.Int64

	mu      sync.Mutex
	pending map[int64]*pendingCall
	readErr error
	doneCh  chan struct{}
}

func newRPCClient(ctx context.Context, stream Stream, state *streamState, permPol permissionPolicy, onProgress func(string)) *rpcClient {
	return &rpcClient{
		ctx:        ctx,
		stream:     stream,
		state:      state,
		permPol:    permPol,
		onProgress: onProgress,
		pending:    make(map[int64]*pendingCall),
		doneCh:     make(chan struct{}),
	}
}

func (c *rpcClient) startReader() {
	go c.readLoop()
}

func (c *rpcClient) waitReader() {
	<-c.doneCh
}

func (c *rpcClient) readLoop() {
	defer close(c.doneCh)
	br := bufio.NewReaderSize(c.stream.Reader(), 64*1024)
	var permWG sync.WaitGroup
	defer permWG.Wait()

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(bytes.TrimRight(line, "\r\n"))
			if len(trimmed) > 0 && trimmed[0] == '{' {
				var msg rpcMessage
				if jErr := json.Unmarshal(trimmed, &msg); jErr == nil {
					c.state.recordParsed()
					c.dispatchInbound(msg, &permWG)
				} else {
					c.state.recordMalformed()
				}
			} else if len(trimmed) > 0 {
				c.state.recordMalformed()
			}
		}
		if err != nil {
			var finalErr error
			if !errors.Is(err, io.EOF) {
				finalErr = err
			} else {
				finalErr = io.EOF
			}
			c.failAllPending(finalErr)
			return
		}
	}
}

func (c *rpcClient) dispatchInbound(msg rpcMessage, permWG *sync.WaitGroup) {
	hasMethod := strings.TrimSpace(msg.Method) != ""
	hasID := len(bytes.TrimSpace(msg.ID)) > 0 && !bytes.Equal(bytes.TrimSpace(msg.ID), []byte("null"))

	switch {
	case !hasMethod && hasID:
		idVal, ok := parseNumericID(msg.ID)
		if !ok {
			return
		}
		c.mu.Lock()
		waiter, exists := c.pending[idVal]
		if exists {
			delete(c.pending, idVal)
		}
		c.mu.Unlock()
		if exists {
			waiter.ch <- msg
		}

	case hasMethod && !hasID:
		if msg.Method == methodSessionUpdate {
			var env sessionUpdateEnvelope
			if err := json.Unmarshal(msg.Params, &env); err == nil {
				c.state.applyUpdate(env, c.onProgress)
			}
		}

	case hasMethod && hasID:
		if msg.Method == methodRequestPermission {
			var params permissionRequestParams
			if err := json.Unmarshal(msg.Params, &params); err != nil {
				_ = c.sendErrorResponse(msg.ID, -32602, "invalid permission request params")
				return
			}
			dec := c.permPol.evaluate(c.ctx, params)
			if !dec.Allow {
				c.state.recordPermissionDenial(PermissionDenial{
					ToolCallID: params.ToolCall.resolvedID(),
					ToolName:   dec.ToolName,
					ToolKind:   dec.ToolKind,
					Reason:     dec.Reason,
				})
				if c.onProgress != nil {
					c.onProgress(fmt.Sprintf("Permission denied: %s", dec.ToolName))
				}
			}
			resp := rpcOutboundResponse{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Result:  dec.toRPCResult(),
			}
			if raw, mErr := json.Marshal(resp); mErr == nil {
				permWG.Add(1)
				go func() {
					defer permWG.Done()
					_ = c.stream.Send(raw)
				}()
			}
			return
		}
		_ = c.sendErrorResponse(msg.ID, jsonRPCMethodNotFound, fmt.Sprintf("unsupported client method %q", msg.Method))
	}
}

func (c *rpcClient) sendErrorResponse(id json.RawMessage, code int, message string) error {
	resp := rpcOutboundResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &rpcError{
			Code:    code,
			Message: message,
		},
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	return c.stream.Send(raw)
}

func (c *rpcClient) failAllPending(err error) {
	c.mu.Lock()
	c.readErr = err
	pending := c.pending
	c.pending = make(map[int64]*pendingCall)
	c.mu.Unlock()
	for _, p := range pending {
		close(p.ch)
	}
}

func (c *rpcClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.callInternal(ctx, method, params, "")
}

func (c *rpcClient) callPrompt(ctx context.Context, sessionID string, params sessionPromptParams) (json.RawMessage, error) {
	return c.callInternal(ctx, methodSessionPrompt, params, sessionID)
}

func (c *rpcClient) callInternal(ctx context.Context, method string, params any, cancelSessionID string) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	waiter := &pendingCall{ch: make(chan rpcMessage, 1)}

	c.mu.Lock()
	if c.readErr != nil {
		readErr := c.readErr
		c.mu.Unlock()
		return nil, fmt.Errorf("ACP stream closed before %s: %w", method, readErr)
	}
	c.pending[id] = waiter
	c.mu.Unlock()

	reqBytes, err := json.Marshal(rpcOutboundRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		c.removePending(id)
		return nil, err
	}
	if err := c.stream.Send(reqBytes); err != nil {
		c.removePending(id)
		return nil, fmt.Errorf("failed sending ACP %s: %w", method, err)
	}

	select {
	case msg, ok := <-waiter.ch:
		if !ok {
			c.mu.Lock()
			rErr := c.readErr
			c.mu.Unlock()
			if errors.Is(rErr, io.EOF) {
				return nil, fmt.Errorf("ACP stream ended unexpectedly during %s", method)
			}
			return nil, fmt.Errorf("ACP stream error during %s: %w", method, rErr)
		}
		if msg.Error != nil {
			return nil, msg.Error
		}
		return msg.Result, nil

	case <-ctx.Done():
		c.removePending(id)
		if cancelSessionID != "" {
			_ = c.notify(methodSessionCancel, sessionCancelParams{SessionID: cancelSessionID})
		}
		return nil, ctx.Err()
	}
}

func (c *rpcClient) notify(method string, params any) error {
	raw, err := json.Marshal(rpcOutboundNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}
	return c.stream.Send(raw)
}

func (c *rpcClient) removePending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func parseNumericID(raw json.RawMessage) (int64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, false
	}
	var num int64
	if err := json.Unmarshal(trimmed, &num); err == nil {
		return num, true
	}
	var str string
	if err := json.Unmarshal(trimmed, &str); err == nil {
		if parsed, pErr := strconv.ParseInt(strings.TrimSpace(str), 10, 64); pErr == nil {
			return parsed, true
		}
	}
	return 0, false
}
