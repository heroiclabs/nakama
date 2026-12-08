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
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestLocalGatewayClearsOutgoingMetadata(t *testing.T) {
	var handlerCtx context.Context
	desc := grpc.ServiceDesc{ServiceName: "t.S", Methods: []grpc.MethodDesc{{MethodName: "M", Handler: func(_ any, ctx context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
		handlerCtx = ctx
		return &emptypb.Empty{}, dec(&emptypb.Empty{})
	}}}}
	conn := newLocalGatewayClientConn(desc, nil, nil, nil, math.MaxInt32)

	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("grpcgateway-authorization", "Bearer token"))
	require.NoError(t, conn.Invoke(ctx, "/t.S/M", &emptypb.Empty{}, &emptypb.Empty{}))

	in, _ := metadata.FromIncomingContext(handlerCtx)
	assert.Equal(t, []string{"Bearer token"}, in.Get("grpcgateway-authorization"))
	out, _ := metadata.FromOutgoingContext(handlerCtx)
	assert.Empty(t, out.Get("grpcgateway-authorization"))
}
