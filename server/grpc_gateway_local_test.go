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
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

const testLocalGatewayMethod = "/test.Service/Method"

// testLocalGatewayServiceDesc mirrors the handlers protoc-gen-go-grpc generates for a unary method.
func testLocalGatewayServiceDesc(fn func(ctx context.Context, in *api.Rpc) (*api.Rpc, error)) grpc.ServiceDesc {
	return grpc.ServiceDesc{
		ServiceName: "test.Service",
		Methods: []grpc.MethodDesc{{
			MethodName: "Method",
			Handler: func(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
				in := new(api.Rpc)
				if err := dec(in); err != nil {
					return nil, err
				}
				if interceptor == nil {
					return fn(ctx, in)
				}
				info := &grpc.UnaryServerInfo{Server: srv, FullMethod: testLocalGatewayMethod}
				handler := func(ctx context.Context, req any) (any, error) {
					return fn(ctx, req.(*api.Rpc))
				}
				return interceptor(ctx, in, info, handler)
			},
		}},
	}
}

type testLocalGatewayMetric struct {
	name      string
	recvBytes int64
	sentBytes int64
	code      codes.Code
}

func newTestLocalGatewayConn(logger *zap.Logger, fn func(ctx context.Context, in *api.Rpc) (*api.Rpc, error), interceptor grpc.UnaryServerInterceptor, maxRequestMessageSize int) (*localGatewayClientConn, *[]testLocalGatewayMetric) {
	var recorded []testLocalGatewayMetric
	metricsFn := func(name string, elapsed time.Duration, recvBytes, sentBytes int64, rpcCode codes.Code) {
		recorded = append(recorded, testLocalGatewayMetric{name: name, recvBytes: recvBytes, sentBytes: sentBytes, code: rpcCode})
	}
	return newLocalGatewayClientConn(logger, testLocalGatewayServiceDesc(fn), nil, interceptor, metricsFn, maxRequestMessageSize), &recorded
}

func TestLocalGatewayClearsOutgoingMetadata(t *testing.T) {
	var handlerCtx context.Context
	desc := grpc.ServiceDesc{ServiceName: "t.S", Methods: []grpc.MethodDesc{{MethodName: "M", Handler: func(_ any, ctx context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
		handlerCtx = ctx
		return &emptypb.Empty{}, dec(&emptypb.Empty{})
	}}}}
	conn := newLocalGatewayClientConn(zap.NewNop(), desc, nil, nil, nil, math.MaxInt32)

	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("grpcgateway-authorization", "Bearer token"))
	require.NoError(t, conn.Invoke(ctx, "/t.S/M", &emptypb.Empty{}, &emptypb.Empty{}))

	in, _ := metadata.FromIncomingContext(handlerCtx)
	assert.Equal(t, []string{"Bearer token"}, in.Get("grpcgateway-authorization"))
	out, _ := metadata.FromOutgoingContext(handlerCtx)
	assert.Empty(t, out.Get("grpcgateway-authorization"))
}

func TestLocalGatewayIncomingMetadataAlwaysPresent(t *testing.T) {
	var incoming, outgoing metadata.MD
	var incomingOk bool
	conn, _ := newTestLocalGatewayConn(zap.NewNop(), func(ctx context.Context, in *api.Rpc) (*api.Rpc, error) {
		incoming, incomingOk = metadata.FromIncomingContext(ctx)
		outgoing, _ = metadata.FromOutgoingContext(ctx)
		return &api.Rpc{}, nil
	}, nil, math.MaxInt32)

	require.NoError(t, conn.Invoke(context.Background(), testLocalGatewayMethod, &api.Rpc{}, &api.Rpc{}))
	assert.True(t, incomingOk)
	assert.Empty(t, incoming)
	assert.Empty(t, outgoing)
}

func TestLocalGatewayInterceptor(t *testing.T) {
	var interceptedMethod string
	var handlerCalled bool
	interceptor := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		interceptedMethod = info.FullMethod
		if req.(*api.Rpc).Id == "reject" {
			return nil, status.Error(codes.PermissionDenied, "rejected")
		}
		return handler(ctx, req)
	}
	conn, recorded := newTestLocalGatewayConn(zap.NewNop(), func(ctx context.Context, in *api.Rpc) (*api.Rpc, error) {
		handlerCalled = true
		return &api.Rpc{Id: in.Id}, nil
	}, interceptor, math.MaxInt32)

	reply := &api.Rpc{}
	require.NoError(t, conn.Invoke(context.Background(), testLocalGatewayMethod, &api.Rpc{Id: "allow"}, reply))
	assert.Equal(t, testLocalGatewayMethod, interceptedMethod)
	assert.True(t, handlerCalled)
	assert.Equal(t, "allow", reply.Id)

	handlerCalled = false
	err := conn.Invoke(context.Background(), testLocalGatewayMethod, &api.Rpc{Id: "reject"}, &api.Rpc{})
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	assert.Equal(t, "rejected", status.Convert(err).Message())
	assert.False(t, handlerCalled)
	require.Len(t, *recorded, 2)
	assert.Equal(t, codes.OK, (*recorded)[0].code)
	assert.Equal(t, codes.PermissionDenied, (*recorded)[1].code)
}

func TestLocalGatewayRequestTooLarge(t *testing.T) {
	var handlerCalled bool
	conn, recorded := newTestLocalGatewayConn(zap.NewNop(), func(ctx context.Context, in *api.Rpc) (*api.Rpc, error) {
		handlerCalled = true
		return &api.Rpc{}, nil
	}, nil, 16)

	err := conn.Invoke(context.Background(), testLocalGatewayMethod, &api.Rpc{Payload: strings.Repeat("a", 32)}, &api.Rpc{})
	assert.Equal(t, codes.ResourceExhausted, status.Code(err))
	assert.False(t, handlerCalled)
	require.Len(t, *recorded, 1)
	assert.Equal(t, codes.ResourceExhausted, (*recorded)[0].code)
}

func TestLocalGatewayUnknownMethod(t *testing.T) {
	conn, recorded := newTestLocalGatewayConn(zap.NewNop(), func(ctx context.Context, in *api.Rpc) (*api.Rpc, error) {
		return &api.Rpc{}, nil
	}, nil, math.MaxInt32)

	err := conn.Invoke(context.Background(), "/test.Service/Missing", &api.Rpc{}, &api.Rpc{})
	assert.Equal(t, codes.Unimplemented, status.Code(err))
	require.Len(t, *recorded, 1)
	assert.Equal(t, codes.Unimplemented, (*recorded)[0].code)
}

func TestLocalGatewayErrorCodes(t *testing.T) {
	conn, recorded := newTestLocalGatewayConn(zap.NewNop(), func(ctx context.Context, in *api.Rpc) (*api.Rpc, error) {
		if in.Id == "plain" {
			return nil, errors.New("plain error")
		}
		return nil, status.Error(codes.NotFound, "not found")
	}, nil, math.MaxInt32)

	err := conn.Invoke(context.Background(), testLocalGatewayMethod, &api.Rpc{Id: "plain"}, &api.Rpc{})
	assert.Equal(t, codes.Unknown, status.Code(err))
	assert.Equal(t, "plain error", status.Convert(err).Message())

	err = conn.Invoke(context.Background(), testLocalGatewayMethod, &api.Rpc{Id: "status"}, &api.Rpc{})
	assert.Equal(t, codes.NotFound, status.Code(err))
	assert.Equal(t, "not found", status.Convert(err).Message())

	require.Len(t, *recorded, 2)
	assert.Equal(t, codes.Unknown, (*recorded)[0].code)
	assert.Equal(t, codes.NotFound, (*recorded)[1].code)
}

func TestLocalGatewayContextDone(t *testing.T) {
	for _, handlerFails := range []bool{true, false} {
		name := "handler succeeds"
		if handlerFails {
			name = "handler fails"
		}
		t.Run(name, func(t *testing.T) {
			var cancel context.CancelFunc
			conn, recorded := newTestLocalGatewayConn(zap.NewNop(), func(ctx context.Context, in *api.Rpc) (*api.Rpc, error) {
				if in.Id == "cancel" {
					cancel()
				}
				<-ctx.Done()
				if handlerFails {
					// Handlers commonly surface a context error as some other error, such as a failed database query.
					return nil, status.Error(codes.Internal, "query failed")
				}
				// A handler that ignores the context still has its result discarded.
				return &api.Rpc{Id: "late"}, nil
			}, nil, math.MaxInt32)

			var ctx context.Context
			ctx, cancel = context.WithTimeout(context.Background(), 10*time.Millisecond)
			defer cancel()
			reply := &api.Rpc{}
			err := conn.Invoke(ctx, testLocalGatewayMethod, &api.Rpc{}, reply)
			assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
			assert.Empty(t, reply.Id)

			ctx, cancel = context.WithCancel(context.Background())
			defer cancel()
			err = conn.Invoke(ctx, testLocalGatewayMethod, &api.Rpc{Id: "cancel"}, reply)
			assert.Equal(t, codes.Canceled, status.Code(err))
			assert.Empty(t, reply.Id)

			require.Len(t, *recorded, 2)
			assert.Equal(t, codes.DeadlineExceeded, (*recorded)[0].code)
			assert.Equal(t, codes.Canceled, (*recorded)[1].code)
			assert.Zero(t, (*recorded)[0].sentBytes)
			assert.Zero(t, (*recorded)[1].sentBytes)
		})
	}
}

func TestLocalGatewayContextAlreadyDone(t *testing.T) {
	var calls int
	interceptor := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		calls++
		return handler(ctx, req)
	}
	conn, recorded := newTestLocalGatewayConn(zap.NewNop(), func(ctx context.Context, in *api.Rpc) (*api.Rpc, error) {
		calls++
		return &api.Rpc{Id: "handled"}, nil
	}, interceptor, math.MaxInt32)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()

	reply := &api.Rpc{}
	err := conn.Invoke(cancelled, testLocalGatewayMethod, &api.Rpc{}, reply)
	assert.Equal(t, codes.Canceled, status.Code(err))
	err = conn.Invoke(expired, testLocalGatewayMethod, &api.Rpc{}, reply)
	assert.Equal(t, codes.DeadlineExceeded, status.Code(err))

	assert.Zero(t, calls, "neither the interceptor nor the handler may run once the context has ended")
	assert.Empty(t, reply.Id)
	require.Len(t, *recorded, 2)
	assert.Equal(t, codes.Canceled, (*recorded)[0].code)
	assert.Equal(t, codes.DeadlineExceeded, (*recorded)[1].code)
}

func TestLocalGatewayRequestInvalidUTF8(t *testing.T) {
	var handled []string
	conn, recorded := newTestLocalGatewayConn(zap.NewNop(), func(ctx context.Context, in *api.Rpc) (*api.Rpc, error) {
		handled = append(handled, in.Id)
		return &api.Rpc{}, nil
	}, nil, math.MaxInt32)

	// The gateway does not validate strings taken from URL path and query parameters, such as "%FF".
	err := conn.Invoke(context.Background(), testLocalGatewayMethod, &api.Rpc{Id: "\xff"}, &api.Rpc{})
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Equal(t, "grpc: error while marshaling: string field contains invalid UTF-8", status.Convert(err).Message())

	require.NoError(t, conn.Invoke(context.Background(), testLocalGatewayMethod, &api.Rpc{Id: "café"}, &api.Rpc{}))

	assert.Equal(t, []string{"café"}, handled, "only the valid request may reach the handler")
	require.Len(t, *recorded, 2)
	assert.Equal(t, codes.Internal, (*recorded)[0].code)
	assert.Zero(t, (*recorded)[0].recvBytes)
	assert.Equal(t, codes.OK, (*recorded)[1].code)
}

func TestLocalGatewayHandlerPanic(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	conn, recorded := newTestLocalGatewayConn(zap.New(core), func(ctx context.Context, in *api.Rpc) (*api.Rpc, error) {
		panic("handler panic")
	}, nil, math.MaxInt32)

	var err error
	require.NotPanics(t, func() {
		err = conn.Invoke(context.Background(), testLocalGatewayMethod, &api.Rpc{}, &api.Rpc{})
	})
	assert.Equal(t, codes.Internal, status.Code(err))
	require.Len(t, *recorded, 1)
	assert.Equal(t, codes.Internal, (*recorded)[0].code)

	entries := logs.All()
	require.Len(t, entries, 1)
	assert.Equal(t, zapcore.ErrorLevel, entries[0].Level)
	fields := entries[0].ContextMap()
	assert.Equal(t, testLocalGatewayMethod, fields["method"])
	assert.Equal(t, "handler panic", fields["panic"])
	assert.Contains(t, fields["stack"], "TestLocalGatewayHandlerPanic")
}

func TestLocalGatewayInterceptorPanic(t *testing.T) {
	interceptor := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		panic("interceptor panic")
	}
	conn, recorded := newTestLocalGatewayConn(zap.NewNop(), func(ctx context.Context, in *api.Rpc) (*api.Rpc, error) {
		return &api.Rpc{}, nil
	}, interceptor, math.MaxInt32)

	err := conn.Invoke(context.Background(), testLocalGatewayMethod, &api.Rpc{}, &api.Rpc{})
	assert.Equal(t, codes.Internal, status.Code(err))
	require.Len(t, *recorded, 1)
	assert.Equal(t, codes.Internal, (*recorded)[0].code)
}

func TestLocalGatewayHeadersAndTrailers(t *testing.T) {
	conn, _ := newTestLocalGatewayConn(zap.NewNop(), func(ctx context.Context, in *api.Rpc) (*api.Rpc, error) {
		if err := grpc.SetHeader(ctx, metadata.Pairs("x-header", "header-value")); err != nil {
			return nil, err
		}
		if err := grpc.SetTrailer(ctx, metadata.Pairs("x-trailer", "trailer-value")); err != nil {
			return nil, err
		}
		if in.Id == "fail" {
			return nil, status.Error(codes.Unauthenticated, "failed")
		}
		return &api.Rpc{}, nil
	}, nil, math.MaxInt32)

	for _, id := range []string{"ok", "fail"} {
		t.Run(id, func(t *testing.T) {
			var header, trailer metadata.MD
			err := conn.Invoke(context.Background(), testLocalGatewayMethod, &api.Rpc{Id: id}, &api.Rpc{}, grpc.Header(&header), grpc.Trailer(&trailer))
			if id == "fail" {
				assert.Equal(t, codes.Unauthenticated, status.Code(err))
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, []string{"header-value"}, header.Get("x-header"))
			assert.Equal(t, []string{"trailer-value"}, trailer.Get("x-trailer"))
		})
	}
}

func TestLocalGatewayMessageIsolation(t *testing.T) {
	var handlerResp *api.Rpc
	conn, _ := newTestLocalGatewayConn(zap.NewNop(), func(ctx context.Context, in *api.Rpc) (*api.Rpc, error) {
		in.Id = "mutated"
		in.Payload = "mutated"
		handlerResp = &api.Rpc{Id: "response", Payload: "response"}
		return handlerResp, nil
	}, nil, math.MaxInt32)

	req := &api.Rpc{Id: "request", Payload: "request"}
	reply := &api.Rpc{}
	require.NoError(t, conn.Invoke(context.Background(), testLocalGatewayMethod, req, reply))
	assert.Equal(t, "request", req.Id)
	assert.Equal(t, "request", req.Payload)

	handlerResp.Id = "mutated"
	handlerResp.Payload = "mutated"
	assert.Equal(t, "response", reply.Id)
	assert.Equal(t, "response", reply.Payload)
}

func TestLocalGatewayMetrics(t *testing.T) {
	resp := &api.Rpc{Id: "response", Payload: strings.Repeat("r", 100)}
	conn, recorded := newTestLocalGatewayConn(zap.NewNop(), func(ctx context.Context, in *api.Rpc) (*api.Rpc, error) {
		return resp, nil
	}, nil, math.MaxInt32)

	req := &api.Rpc{Id: "request", Payload: strings.Repeat("q", 10)}
	require.NoError(t, conn.Invoke(context.Background(), testLocalGatewayMethod, req, &api.Rpc{}))

	require.Len(t, *recorded, 1)
	assert.Equal(t, testLocalGatewayMetric{
		name:      testLocalGatewayMethod,
		recvBytes: int64(proto.Size(req)),
		sentBytes: int64(proto.Size(resp)),
		code:      codes.OK,
	}, (*recorded)[0])
	assert.NotEqual(t, (*recorded)[0].recvBytes, (*recorded)[0].sentBytes)
}

func TestContextWithTraceId(t *testing.T) {
	ctx := context.WithValue(context.Background(), ctxTraceId{}, "existing")
	assert.Equal(t, "existing", contextWithTraceId(ctx).Value(ctxTraceId{}))

	for _, ctx := range []context.Context{context.Background(), context.WithValue(context.Background(), ctxTraceId{}, "")} {
		traceId, _ := contextWithTraceId(ctx).Value(ctxTraceId{}).(string)
		assert.NotEmpty(t, traceId)
	}
}
