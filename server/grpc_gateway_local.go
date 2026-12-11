// Copyright 2026 The Nakama Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"context"
	"time"

	grpcgw "github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type localGatewayMetricsFunc func(name string, elapsed time.Duration, recvBytes, sentBytes int64, rpcCode codes.Code)

var _ grpc.ClientConnInterface = (*localGatewayClientConn)(nil)

type localGatewayClientConn struct {
	logger                *zap.Logger
	server                any
	interceptor           grpc.UnaryServerInterceptor
	methods               map[string]grpc.MethodDesc
	metricsFn             localGatewayMetricsFunc
	maxRequestMessageSize int
}

func newLocalGatewayClientConn(logger *zap.Logger, serviceDesc grpc.ServiceDesc, server any, interceptor grpc.UnaryServerInterceptor, metricsFn localGatewayMetricsFunc, maxRequestMessageSize int) *localGatewayClientConn {
	methods := make(map[string]grpc.MethodDesc, len(serviceDesc.Methods))
	for _, method := range serviceDesc.Methods {
		methods["/"+serviceDesc.ServiceName+"/"+method.MethodName] = method
	}

	return &localGatewayClientConn{
		logger:                logger,
		server:                server,
		interceptor:           interceptor,
		methods:               methods,
		metricsFn:             metricsFn,
		maxRequestMessageSize: maxRequestMessageSize,
	}
}

func (c *localGatewayClientConn) Invoke(ctx context.Context, method string, args any, reply any, opts ...grpc.CallOption) (err error) {
	req := args.(proto.Message)
	recvBytes := int64(proto.Size(req))
	var sentBytes int64

	if c.metricsFn != nil {
		start := time.Now()
		defer func() {
			var code codes.Code
			if s := status.Convert(err); s != nil {
				code = s.Code()
			}
			c.metricsFn(method, time.Since(start), recvBytes, sentBytes, code)
		}()
	}
	// Deferred after the metrics callback so it runs first, and a panic is recorded as an internal error.
	defer func() {
		if r := recover(); r != nil {
			c.logger.Error("Panic in gateway request handler", zap.String("method", method), zap.Any("panic", r), zap.Stack("stack"))
			err = status.Error(codes.Internal, "Internal Server Error")
		}
	}()

	if recvBytes > int64(c.maxRequestMessageSize) {
		err = status.Errorf(codes.ResourceExhausted, "grpc: received message larger than max (%d vs. %d)", recvBytes, c.maxRequestMessageSize)
		return err
	}

	methodDesc, ok := c.methods[method]
	if !ok {
		err = status.Errorf(codes.Unimplemented, "unknown method %s", method)
		return err
	}

	// We take incoming HTTP context and make it look like a context
	// built by gRPC server from a local TCP connection
	var stream grpcgw.ServerTransportStream
	ctx = incomingContextFromOutgoing(ctx)
	ctx = grpc.NewContextWithServerTransportStream(ctx, &stream)

	// Generated handlers decode into a newly allocated message, so merging is a copy.
	resp, err := methodDesc.Handler(c.server, ctx, func(v any) error {
		proto.Merge(v.(proto.Message), req)
		return nil
	}, c.interceptor)

	// GRPC handlers (in general) can call `grpc.SetHeader(ctx, md)`
	// which will affect response even if error is returned.
	// Here we fill pointers passed to us by `grpc-gateway` so that
	// it knows if gRPC side want to set headers in the response.
	populateGatewayCallOptions(opts, &stream)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// Report the deadline or cancellation itself, as a gRPC server would, not the error it caused.
			err = status.FromContextError(ctxErr).Err()
		} else if _, ok := status.FromError(err); !ok {
			err = status.FromContextError(err).Err()
		}
		return err
	}

	if resp == nil || reply == nil {
		return nil
	}

	respMsg := resp.(proto.Message)
	if c.metricsFn != nil {
		// Only walk the proto message to compute its size if it will be used.
		sentBytes = int64(proto.Size(respMsg))
	}

	// Generated clients pass a newly allocated reply, so merging is a copy.
	proto.Merge(reply.(proto.Message), respMsg)

	return nil
}

func (c *localGatewayClientConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, status.Error(codes.Unimplemented, "streaming RPCs are not supported by local grpc-gateway invocation")
}

func incomingContextFromOutgoing(ctx context.Context) context.Context {
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		md = metadata.MD{}
	}

	// Present the gateway's request metadata as incoming, as a gRPC server would, and clear it as outgoing so handlers,
	// hooks and runtime modules never forward client headers such as authorization on their own outgoing gRPC calls.
	return metadata.NewOutgoingContext(metadata.NewIncomingContext(ctx, md), nil)
}

func populateGatewayCallOptions(opts []grpc.CallOption, stream *grpcgw.ServerTransportStream) {
	for _, opt := range opts {
		switch opt := opt.(type) {
		case grpc.HeaderCallOption:
			if opt.HeaderAddr != nil {
				*opt.HeaderAddr = stream.Header()
			}
		case grpc.TrailerCallOption:
			if opt.TrailerAddr != nil {
				*opt.TrailerAddr = stream.Trailer()
			}
		}
	}
}

func chainUnaryInterceptors(interceptors ...grpc.UnaryServerInterceptor) grpc.UnaryServerInterceptor {
	if len(interceptors) == 0 {
		return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			return handler(ctx, req)
		}
	}
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		return interceptors[0](ctx, req, info, getChainUnaryHandler(interceptors, 0, info, handler))
	}
}

func getChainUnaryHandler(interceptors []grpc.UnaryServerInterceptor, curr int, info *grpc.UnaryServerInfo, finalHandler grpc.UnaryHandler) grpc.UnaryHandler {
	if curr == len(interceptors)-1 {
		return finalHandler
	}
	return func(ctx context.Context, req any) (any, error) {
		return interceptors[curr+1](ctx, req, info, getChainUnaryHandler(interceptors, curr+1, info, finalHandler))
	}
}
