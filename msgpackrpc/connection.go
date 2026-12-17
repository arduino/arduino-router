// This file is part of arduino-router.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package msgpackrpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
)

type MessageID uint

const (
	messageTypeRequest      = 0
	messageTypeResponse     = 1
	messageTypeNotification = 2
)

// Connection is a MessagePack-RPC connection
type Connection struct {
	in                      io.ReadCloser
	out                     io.WriteCloser
	msgpEncoder             *msgpack.Encoder
	msgpBuffer              *LimitedBuffer
	outMutex                sync.Mutex
	errorHandler            ErrorHandler
	requestHandler          RequestHandler
	notificationHandler     NotificationHandler
	logger                  Logger
	paramsAndResponsesAsRaw bool

	activeOutRequests      map[MessageID]*outRequest
	activeOutRequestsMutex sync.Mutex
	lastOutRequestsIndex   atomic.Uint32
	closedErr              error // set (under activeOutRequestsMutex) when Run terminates
}

// ErrConnectionClosed is reported for outgoing requests that cannot get a
// response because the connection has been closed: either the request was
// still waiting for its response when the connection terminated, or it was
// sent after the connection terminated. The returned errors wrap both
// ErrConnectionClosed and the error that terminated the connection (for
// example io.EOF when the peer closed it).
var ErrConnectionClosed = errors.New("connection closed")

type outRequest struct {
	res    ResponseHandler
	method string
}

// RequestHandler handles requests from a MessagePack-RPC Connection.
type RequestHandler func(logger FunctionLogger, method string, params []any, res ResponseSender)

// ResponseHandler is a callback function used to process the result of a request.
// It must be thread-safe (request handlers may decide to handle the request
// asynchronously, calling the response handler from another goroutine when the result is ready).
// When the peer answers, result and reqError are the result and the error of the
// response, and err is nil. If no response can be received, err is not nil and
// result and reqError are nil: for example if the connection terminates before the
// response arrives, err wraps ErrConnectionClosed.
type ResponseHandler func(result any, reqError any, err error)

// ResponseSender is a callback function used to send the result of a request back
// to the caller. It must be thread-safe (request handlers may decide to handle the request
// asynchronously, calling the response handler from another goroutine when the result is ready).
// If the response could not be delivered, an error should be returned.
type ResponseSender func(result any, err any) error

// NotificationHandler handles notifications from a MessagePack-RPC Connection.
type NotificationHandler func(logger FunctionLogger, method string, params []any)

// ErrorHandler handles errors from a MessagePack-RPC Connection.
// It is called when an error occurs while reading from the connection or when
// sending a request or notification.
type ErrorHandler func(error)

// NewConnection creates a new MessagePack-RPC Connection handler.
func NewConnection(in io.ReadCloser, out io.WriteCloser, requestHandler RequestHandler, notificationHandler NotificationHandler, errorHandler ErrorHandler) *Connection {
	msgpEncoder := msgpack.NewEncoder(nil)
	msgpEncoder.UseCompactInts(true)
	if requestHandler == nil {
		requestHandler = func(logger FunctionLogger, method string, params []any, res ResponseSender) {
			_ = res(nil, fmt.Errorf("method not implemented: %s", method))
		}
	}
	if notificationHandler == nil {
		notificationHandler = func(logger FunctionLogger, method string, params []any) {
			// ignore notifications
		}
	}
	if errorHandler == nil {
		errorHandler = func(err error) {
			// ignore errors
		}
	}
	return &Connection{
		in:                  in,
		out:                 out,
		msgpEncoder:         msgpEncoder,
		msgpBuffer:          nil, // no max buffer size by default, can be set with SetMaxBufferSize
		requestHandler:      requestHandler,
		notificationHandler: notificationHandler,
		errorHandler:        errorHandler,
		activeOutRequests:   map[MessageID]*outRequest{},
		logger:              NullLogger{},
	}
}

// SetLogger sets the logger for the connection.
// It is NOT safe to call this method while the connection is running,
// it should be called before starting the connection with Run method.
func (c *Connection) SetLogger(l Logger) {
	c.logger = l
}

// SetMaxOutgoingMessageSize sets the maximum buffer size for outgoing messages (default is no limit).
// A value <= 0 means no limit.
func (c *Connection) SetMaxOutgoingMessageSize(size int) {
	c.outMutex.Lock()
	defer c.outMutex.Unlock()

	if size <= 0 {
		// No limits
		c.msgpBuffer = nil
	}

	// Set the buffer and error to be used when a message exceeds the limit
	c.msgpBuffer = NewLimitedBuffer(size)
}

// SetKeepParamsAndResponsesAsRaw sets whether to keep the parameters and responses as raw bytes when decoding them.
// When set to true, the parameters and responses will be kept as msgpack.RawMessage, allowing for lazy decoding.
func (c *Connection) SetKeepParamsAndResponsesAsRaw(keepAsRaw bool) {
	c.paramsAndResponsesAsRaw = keepAsRaw
}

type rpcPacket struct {
	msgType   int
	msgID     MessageID
	method    string
	params    []any
	reqError  any
	reqResult any
}

type invalidRPCMessageError struct {
	msg   string
	cause error
}

func (e *invalidRPCMessageError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %v", e.msg, e.cause)
	}
	return e.msg
}

func (e *invalidRPCMessageError) Unwrap() error {
	return e.cause
}

// decodeRpcPacket decodes a MessagePack-RPC packet from the given decoder.
// It returns an rpcPacket struct containing the decoded data, or an error
// if the packet is invalid, in such case the invalid packet is skipped.
func (c *Connection) decodeRpcPacket(in *msgpack.Decoder) (rpcPacket, error) {
	// This function is used to skip the invalid packet and return an error.
	// n elements will be skipped from the decoder, and the error will be returned.
	// If also skipping fails, the skipping error will be returned, with the original error incorporated.
	skipAndError := func(n int, err error) (rpcPacket, error) {
		for range n {
			if skipErr := in.Skip(); skipErr != nil {
				return rpcPacket{}, fmt.Errorf("failed to skip invalid packet: %w; invalid packet: %v", skipErr, err)
			}
		}
		return rpcPacket{}, err
	}

	if t, err := in.PeekCode(); err != nil {
		return rpcPacket{}, fmt.Errorf("can't read message: %w", err)
	} else if !msgpcode.IsFixedArray(t) && t != msgpcode.Array16 && t != msgpcode.Array32 {
		return skipAndError(1, &invalidRPCMessageError{msg: "invalid packet, expected array"})
	}
	l, _ := in.DecodeArrayLen()
	if l < 3 || l > 4 {
		return skipAndError(l, &invalidRPCMessageError{msg: "invalid packet, expected array with 3 or 4 elements"})
	}

	maybeMsgType, err := in.DecodeInterface()
	if err != nil {
		return rpcPacket{}, fmt.Errorf("can't read message type: %w", err)
	}
	l--

	var packet rpcPacket
	if msgType, ok := ToInt(maybeMsgType); !ok {
		return skipAndError(l, &invalidRPCMessageError{msg: "invalid packet, expected int for message type", cause: err})
	} else {
		packet.msgType = msgType
		switch msgType {
		case messageTypeRequest, messageTypeResponse:
			if l != 3 {
				return skipAndError(l, &invalidRPCMessageError{msg: "invalid packet, expected array with 4 elements for request or response"})
			}
		case messageTypeNotification:
			if l != 2 {
				return skipAndError(l, &invalidRPCMessageError{msg: "invalid packet, expected array with 3 elements for notification"})
			}
		default:
			return skipAndError(l, &invalidRPCMessageError{msg: "invalid packet, expected request, response or notification"})
		}
	}

	// Decode the message ID for requests and responses
	switch packet.msgType {
	case messageTypeRequest, messageTypeResponse:
		maybeId, err := in.DecodeInterface()
		if err != nil {
			return rpcPacket{}, fmt.Errorf("can't read message ID: %w", err)
		}
		l--
		if id, ok := ToUint(maybeId); !ok {
			return skipAndError(l, &invalidRPCMessageError{msg: "invalid packet, expected uint for message ID", cause: err})
		} else {
			packet.msgID = MessageID(id)
		}
	}

	switch packet.msgType {
	case messageTypeRequest, messageTypeNotification:
		maybeMethod, err := in.DecodeInterface()
		if err != nil {
			return rpcPacket{}, fmt.Errorf("can't read method name: %w", err)
		}
		l--
		if method, ok := maybeMethod.(string); !ok {
			return skipAndError(l, &invalidRPCMessageError{msg: "invalid packet, expected string for method name", cause: err})
		} else {
			packet.method = method
		}

		if t, err := in.PeekCode(); err != nil {
			return rpcPacket{}, fmt.Errorf("can't read message: %w", err)
		} else if !msgpcode.IsFixedArray(t) && t != msgpcode.Array16 && t != msgpcode.Array32 {
			return skipAndError(1, &invalidRPCMessageError{msg: "invalid packet, expected array for parameters"})
		}
		paramLen, _ := in.DecodeArrayLen()

		// Now remains only the params to decode, which is an array of length paramLen

		packet.params = make([]any, paramLen)
		toSkip := paramLen
		for i := range paramLen {
			var p any
			if c.paramsAndResponsesAsRaw {
				p, err = in.DecodeRaw()
			} else {
				p, err = in.DecodeInterface()
			}
			if err != nil {
				return rpcPacket{}, fmt.Errorf("error decoding param %d: %w", i, err)
			}
			packet.params[i] = p
			toSkip--
		}

	case messageTypeResponse:
		if c.paramsAndResponsesAsRaw {
			if e, err := in.DecodeRaw(); err != nil {
				return rpcPacket{}, fmt.Errorf("error decoding error: %w", err)
			} else {
				packet.reqError = e
			}
			if r, err := in.DecodeRaw(); err != nil {
				return rpcPacket{}, fmt.Errorf("error decoding result: %w", err)
			} else {
				packet.reqResult = r
			}
		} else {
			if e, err := in.DecodeInterface(); err != nil {
				return rpcPacket{}, fmt.Errorf("error decoding error: %w", err)
			} else {
				packet.reqError = e
			}
			if r, err := in.DecodeInterface(); err != nil {
				return rpcPacket{}, fmt.Errorf("error decoding result: %w", err)
			} else {
				packet.reqResult = r
			}
		}
	}

	return packet, nil
}

// Run processes the incoming messages until the connection is terminated, and
// returns the error that terminated it (wrapping io.EOF if the peer closed the
// connection). The same error is also passed to the ErrorHandler.
// When Run returns, all the outgoing requests still waiting for a response are
// completed with an error wrapping ErrConnectionClosed, and any further request
// fails with the same error.
func (c *Connection) Run() error {
	in := msgpack.NewDecoder(c.in)
	for {
		start := time.Now()
		packet, err := c.decodeRpcPacket(in)
		if err != nil {
			decodeErr := fmt.Errorf("decoding packet: %w", err)
			c.errorHandler(decodeErr)
			var invalidRpcMessage *invalidRPCMessageError
			if errors.As(err, &invalidRpcMessage) {
				// Skip the invalid packet and continue processing the next one
				continue
			}
			// Stop processing on other errors
			c.failPendingRequests(err)
			return decodeErr
		}
		elapsed := time.Since(start)
		c.logger.LogIncomingDataDelay(elapsed)

		switch packet.msgType {
		case messageTypeRequest:
			c.handleIncomingRequest(packet.msgID, packet.method, packet.params)
		case messageTypeResponse:
			c.handleIncomingResponse(packet.msgID, packet.reqError, packet.reqResult)
		case messageTypeNotification:
			c.handleIncomingNotification(packet.method, packet.params)
		}
	}
}

func (c *Connection) handleIncomingRequest(id MessageID, method string, params []any) {
	logger := c.logger.LogIncomingRequest(id, method, params)

	// This callback may be called by another goroutine, because the request handler
	// may want to process the request asynchronously.
	cb := func(reqResult, reqError any) error {
		c.logger.LogOutgoingResponse(id, method, reqResult, reqError)
		return c.send(messageTypeResponse, id, reqError, reqResult)
	}

	c.requestHandler(logger, method, params, cb)
}

func (c *Connection) handleIncomingNotification(method string, params []any) {
	logger := c.logger.LogIncomingNotification(method, params)
	c.notificationHandler(logger, method, params)
}

func (c *Connection) handleIncomingResponse(id MessageID, reqError any, reqResult any) {
	c.activeOutRequestsMutex.Lock()
	req, ok := c.activeOutRequests[id]
	if ok {
		delete(c.activeOutRequests, id)
	}
	c.activeOutRequestsMutex.Unlock()

	if !ok {
		c.errorHandler(fmt.Errorf("invalid ID in request response '%v': double answer or request not sent", id))
		return
	}

	c.logger.LogIncomingResponse(id, req.method, reqResult, reqError)

	req.res(reqResult, reqError, nil)
}

// failPendingRequests marks the connection as terminated by cause, and
// completes every outgoing request still waiting for a response with an error.
func (c *Connection) failPendingRequests(cause error) {
	err := fmt.Errorf("%w: %w", ErrConnectionClosed, cause)

	c.activeOutRequestsMutex.Lock()
	c.closedErr = err
	pending := c.activeOutRequests
	c.activeOutRequests = map[MessageID]*outRequest{}
	c.activeOutRequestsMutex.Unlock()

	// Call the handlers outside the lock: they may send other requests.
	for id, req := range pending {
		c.logger.LogIncomingResponse(id, req.method, nil, err)
		req.res(nil, nil, err)
	}
}

func (c *Connection) Close() {
	_ = c.in.Close()
	_ = c.out.Close()
}

func (c *Connection) sendRequest(method string, params []any, res ResponseHandler) (MessageID, error) {
	if params == nil {
		params = []any{}
	}
	id := MessageID(c.lastOutRequestsIndex.Add(1))

	c.activeOutRequestsMutex.Lock()
	if err := c.closedErr; err != nil {
		// The connection is terminated: a response will never arrive.
		c.activeOutRequestsMutex.Unlock()
		return 0, fmt.Errorf("sending request: %w", err)
	}
	c.activeOutRequests[id] = &outRequest{
		method: method,
		res:    res,
	}
	c.activeOutRequestsMutex.Unlock()

	c.logger.LogOutgoingRequest(id, method, params)

	if err := c.send(messageTypeRequest, id, method, params); err != nil {
		c.activeOutRequestsMutex.Lock()
		delete(c.activeOutRequests, id)
		c.activeOutRequestsMutex.Unlock()
		return 0, fmt.Errorf("sending request: %w", err)
	}

	return id, nil
}

func (c *Connection) SendRequestWithAsyncResult(res ResponseHandler, method string, params ...any) error {
	_, err := c.sendRequest(method, params, res)
	return err
}

func (c *Connection) SendRequest(ctx context.Context, method string, params ...any) (any, any, error) {
	var reqResult, reqError any
	var connErr error
	done := make(chan struct{})
	id, err := c.sendRequest(method, params, func(result any, resError any, err error) {
		reqResult = result
		reqError = resError
		connErr = err
		close(done)
	})
	if err != nil {
		return nil, nil, err
	}

	select {
	case <-done:
		// OK
	case <-ctx.Done():
		c.logger.LogOutgoingCancelRequest(id)
		return nil, nil, ctx.Err()
	}

	if connErr != nil {
		return nil, nil, connErr
	}
	return reqResult, reqError, nil
}

func (c *Connection) SendNotification(method string, params ...any) error {
	if params == nil {
		params = []any{}
	}

	c.logger.LogOutgoingNotification(method, params)

	if err := c.send(messageTypeNotification, method, params); err != nil {
		return fmt.Errorf("sending notification: %w", err)
	}
	return nil
}

func (c *Connection) send(data ...any) error {
	doSend := func() error {
		c.outMutex.Lock()
		defer c.outMutex.Unlock()

		if c.msgpBuffer == nil {
			// Unlimited buffer size, write directly to the out stream without buffering
			c.msgpEncoder.Reset(c.out)
			c.msgpEncoder.UseCompactInts(true)
			return c.msgpEncoder.Encode(data)
		}

		// Limited buffer size, write to the buffer first and then flush it to the out stream
		c.msgpBuffer.Reset()
		c.msgpEncoder.Reset(c.msgpBuffer)
		c.msgpEncoder.UseCompactInts(true)
		if err := c.msgpEncoder.Encode(data); err != nil {
			return err
		}
		_, err := c.out.Write(c.msgpBuffer.Bytes())
		return err
	}

	start := time.Now()
	if err := doSend(); err != nil {
		return err
	}
	elapsed := time.Since(start)

	c.logger.LogOutgoingDataDelay(elapsed)
	return nil
}
