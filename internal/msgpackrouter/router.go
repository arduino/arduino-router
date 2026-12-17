// This file is part of arduino-router.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package msgpackrouter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"sync"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/arduino/arduino-router/msgpackrpc"
)

type RouterRequestHandler func(rpc *msgpackrpc.Connection, params []any, res RouterResponseHandler)

type RouterResponseHandler func(result any, err any)

type RouterConnectionCleanupHandler func(conn *msgpackrpc.Connection)

type Router struct {
	routesLock          sync.Mutex
	routes              map[string]*msgpackrpc.Connection
	routesInternal      map[string]RouterRequestHandler
	connCleanupHandlers []RouterConnectionCleanupHandler
}

func New() *Router {
	return &Router{
		routes:         make(map[string]*msgpackrpc.Connection),
		routesInternal: make(map[string]RouterRequestHandler),
	}
}

func (r *Router) Accept(conn io.ReadWriteCloser) <-chan struct{} {
	res := make(chan struct{})
	go func() {
		r.connectionLoop(conn)
		close(res)
	}()
	return res
}

func (r *Router) RegisterMethod(method string, handler RouterRequestHandler) error {
	r.routesLock.Lock()
	defer r.routesLock.Unlock()

	if _, ok := r.routesInternal[method]; ok {
		slog.Error("Route already exists", "method", method)
		return newRouteAlreadyExistsError(method)
	}

	// Register the method with the handler
	r.routesInternal[method] = handler
	slog.Info("Registered internal method", "method", method)
	return nil
}

func (r *Router) RegisterConnectionCleanupHandler(handler RouterConnectionCleanupHandler) {
	r.routesLock.Lock()
	defer r.routesLock.Unlock()
	r.connCleanupHandlers = append(r.connCleanupHandlers, handler)
}

// rawParams is a wrapper around the raw parameters received from the msgpackrpc connection.
// It allows for lazy decoding of the parameters only when needed.
type rawParams struct {
	raw     []any
	decoded []any
}

// Get returns the decoded parameters. If the parameters have already been decoded, it returns the cached version.
func (r *rawParams) Get() []any {
	if len(r.raw) == 0 {
		return r.raw
	}
	if r.decoded != nil {
		return r.decoded
	}

	r.decoded = make([]any, len(r.raw))
	for i, p := range r.raw {
		if raw, ok := p.(msgpack.RawMessage); ok {
			_ = msgpack.Unmarshal(raw, &r.decoded[i])
		} else {
			r.decoded[i] = p
		}
	}
	return r.decoded
}

func (r *Router) connectionLoop(conn io.ReadWriteCloser) {
	defer conn.Close()

	var msgpackconn *msgpackrpc.Connection
	msgpackconn = msgpackrpc.NewConnection(conn, conn,
		func(_ msgpackrpc.FunctionLogger, method string, raw []any, res msgpackrpc.ResponseSender) {
			params := &rawParams{raw: raw}

			// Log the received request and its parameters if debug logging is enabled
			// This allows to use params.Get() to decode the parameters only when needed
			if slog.Default().Enabled(context.Background(), slog.LevelDebug) {
				slog.Debug("Received request", "method", method, "params", params.Get())
			}

			fwdRes := func(reqResult any, reqErr any) {
				// This handler is used to send the response back to the original caller.
				slog.Debug("Received response", "method", method, "result", reqResult, "error", reqErr)

				err := res(reqResult, reqErr)
				if errors.Is(err, &msgpackrpc.ErrBufferLimitExceeded{}) {
					slog.Error("Response exceeded buffer limit", "method", method)
					err = res(nil, routerError(ErrCodeBufferLimitExceeded, "message size exceeds the limit"))
				}
				if err != nil {
					slog.Error("Error sending response", "err", err)
				}
			}

			switch method {
			case "$/register":
				// Check if the client is trying to register a new method
				if len(params.Get()) != 1 {
					fwdRes(nil, routerError(ErrCodeInvalidParams, fmt.Sprintf("invalid params: only one param is expected, got %d", len(params.Get()))))
				} else if methodToRegister, ok := params.Get()[0].(string); !ok {
					fwdRes(nil, routerError(ErrCodeInvalidParams, fmt.Sprintf("invalid params: expected string, got %T", params.Get()[0])))
				} else if err := r.registerMethod(methodToRegister, msgpackconn); err != nil {
					if rae, ok := err.(*RouteError); ok {
						fwdRes(nil, rae.ToEncodedError())
					} else {
						fwdRes(nil, routerError(ErrCodeGenericError, err.Error()))
					}
				} else {
					fwdRes(true, nil)
				}
				return
			case "$/unregister":
				// Check if the client is trying to unregister one of its methods
				if len(params.Get()) != 1 {
					fwdRes(nil, routerError(ErrCodeInvalidParams, fmt.Sprintf("invalid params: only one param is expected, got %d", len(params.Get()))))
				} else if methodToUnregister, ok := params.Get()[0].(string); !ok {
					fwdRes(nil, routerError(ErrCodeInvalidParams, fmt.Sprintf("invalid params: expected string, got %T", params.Get()[0])))
				} else if !r.removeSingleMethodFromConnection(methodToUnregister, msgpackconn) {
					fwdRes(nil, routerError(ErrCodeGenericError, fmt.Sprintf("route not registered by this client: %s", methodToUnregister)))
				} else {
					fwdRes(true, nil)
				}
				return
			case "$/reset":
				// Check if the client is trying to remove its registered methods
				if len(params.Get()) != 0 {
					fwdRes(nil, routerError(ErrCodeInvalidParams, "invalid params: no params are expected"))
				} else {
					r.removeMethodsFromConnection(msgpackconn)
					fwdRes(true, nil)
				}
				return
			case "$/setMaxMsgSize":
				// Fix the buffer size for the connection, if a bigger message is received, it will be rejected
				if len(params.Get()) != 1 {
					fwdRes(nil, routerError(ErrCodeInvalidParams, fmt.Sprintf("invalid params: only one param is expected, got %d", len(params.Get()))))
				} else if maxBuffSize, ok := msgpackrpc.ToInt(params.Get()[0]); !ok {
					fwdRes(nil, routerError(ErrCodeInvalidParams, fmt.Sprintf("invalid params: expected int, got %T", params.Get()[0])))
				} else if maxBuffSize <= 127 {
					fwdRes(nil, routerError(ErrCodeInvalidParams, "invalid params: max buffer size must be greater than 127"))
				} else {
					msgpackconn.SetMaxOutgoingMessageSize(maxBuffSize)
					fwdRes(true, nil)
				}
				return
			}

			// Check if the method is an internal method
			if handler, ok := r.routesInternal[method]; ok {
				// Call the internal method handler
				handler(msgpackconn, params.Get(), fwdRes)
				return
			}

			// Check if the method is registered
			client, ok := r.getConnectionForMethod(method)
			if !ok {
				fwdRes(nil, routerError(ErrCodeMethodNotAvailable, fmt.Sprintf("method %s not available", method)))
				return
			}

			// Forward the call to the registered client
			err := client.SendRequestWithAsyncResult(
				func(result any, reqError any, err error) {
					// Send the response back to the original caller
					if err != nil {
						// No response from the client handling the method (e.g. it has gone away before answering)
						slog.Error("Failed to receive response", "method", method, "err", err)
						fwdRes(nil, routerError(ErrCodeGenericError, fmt.Sprintf("failed to receive response: %s", err)))
						return
					}
					fwdRes(result, reqError)
				},
				method, raw...)
			if errors.Is(err, &msgpackrpc.ErrBufferLimitExceeded{}) {
				slog.Error("Request exceeded buffer limit", "method", method)
				fwdRes(nil, routerError(ErrCodeBufferLimitExceeded, "message size exceeds the limit"))
				return
			}
			if err != nil {
				slog.Error("Failed to send request", "method", method, "err", err)
				fwdRes(nil, routerError(ErrCodeFailedToSendRequests, fmt.Sprintf("failed to send request: %s", err)))
				return
			}
		},
		func(_ msgpackrpc.FunctionLogger, method string, raw []any) {
			params := &rawParams{raw: raw}

			// Log the received notification and its parameters if debug logging is enabled
			// This allows to use params.Get() to decode the parameters only when needed
			if slog.Default().Enabled(context.Background(), slog.LevelDebug) {
				slog.Debug("Received notification", "method", method, "params", params.Get())
			}

			if method == "$/setMaxMsgSize" {
				// Fix the buffer size for the connection, if a bigger message is received, it will be rejected
				if len(params.Get()) != 1 {
					slog.Error(fmt.Sprintf("invalid params: only one param is expected, got %d", len(params.Get())))
				} else if maxBuffSize, ok := msgpackrpc.ToInt(params.Get()[0]); !ok {
					slog.Error(fmt.Sprintf("invalid params: expected int, got %T", params.Get()[0]))
				} else if maxBuffSize <= 127 {
					slog.Error("invalid params: max buffer size must be greater than 127")
				} else {
					msgpackconn.SetMaxOutgoingMessageSize(maxBuffSize)
				}
				return
			}

			// Check if the method is an internal method
			if handler, ok := r.routesInternal[method]; ok {
				// call the internal method handler (since it's a notification, discard the result)
				handler(msgpackconn, params.Get(), func(_, _ any) {})
				return
			}

			// Check if the method is registered
			client, ok := r.getConnectionForMethod(method)
			if !ok {
				// if the method is not registered, the notifitication is lost
				return
			}

			// Forward the notification to the registered client
			if err := client.SendNotification(method, raw...); err != nil {
				slog.Error("Failed to send notification", "method", method, "err", err)
				return
			}
		},
		func(err error) {
			if errors.Is(err, io.EOF) {
				slog.Info("Connection closed by peer")
				return
			}
			slog.Error("Error in connection", "err", err)
		},
	)

	msgpackconn.SetKeepParamsAndResponsesAsRaw(true)
	_ = msgpackconn.Run() // the error has already been reported to the error handler

	// When the connection is terminated:
	// - Unregister the methods
	r.removeMethodsFromConnection(msgpackconn)
	// - Call all close handlers
	for _, closeHandler := range r.connCleanupHandlers {
		closeHandler(msgpackconn)
	}
	// - Gracefully close the connection
	msgpackconn.Close()
}

func (r *Router) registerMethod(method string, conn *msgpackrpc.Connection) error {
	r.routesLock.Lock()
	defer r.routesLock.Unlock()

	if owner, ok := r.routes[method]; ok {
		if owner == conn {
			return nil // Already registered by this client: nothing to do
		}
		return newRouteAlreadyExistsError(method)
	}
	r.routes[method] = conn
	return nil
}

// removeSingleMethodFromConnection drops the route if it belongs to conn, reporting whether it did.
func (r *Router) removeSingleMethodFromConnection(method string, conn *msgpackrpc.Connection) bool {
	r.routesLock.Lock()
	defer r.routesLock.Unlock()

	if owner, ok := r.routes[method]; !ok || owner != conn {
		return false
	}
	delete(r.routes, method)
	return true
}

func (r *Router) removeMethodsFromConnection(conn *msgpackrpc.Connection) {
	r.routesLock.Lock()
	defer r.routesLock.Unlock()

	maps.DeleteFunc(r.routes, func(k string, v *msgpackrpc.Connection) bool {
		return v == conn
	})
}

func (r *Router) getConnectionForMethod(method string) (*msgpackrpc.Connection, bool) {
	r.routesLock.Lock()
	defer r.routesLock.Unlock()
	conn, ok := r.routes[method]
	return conn, ok
}
