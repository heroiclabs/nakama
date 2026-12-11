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
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

func newClientAddressTestConfig(proxyCount int) Config {
	c := NewConfig(zap.NewNop())
	c.GetSocket().ProxyCount = proxyCount
	return c
}

func TestExtractClientAddressFromRequest(t *testing.T) {
	tests := []struct {
		name       string
		proxyCount int
		xff        []string
		remoteAddr string
		wantIP     string
		wantPort   string
	}{
		{name: "proxy 0 no xff", proxyCount: 0, remoteAddr: "203.0.113.1:1234", wantIP: "203.0.113.1", wantPort: "1234"},
		{name: "proxy 0 ignores xff", proxyCount: 0, xff: []string{"198.51.100.1"}, remoteAddr: "203.0.113.1:1234", wantIP: "203.0.113.1", wantPort: "1234"},
		{name: "proxy 1 no xff falls back to peer", proxyCount: 1, remoteAddr: "203.0.113.1:1234", wantIP: "203.0.113.1", wantPort: "1234"},
		{name: "proxy 1 single xff", proxyCount: 1, xff: []string{"198.51.100.1"}, remoteAddr: "203.0.113.1:1234", wantIP: "198.51.100.1"},
		{name: "proxy 1 comma list uses last entry", proxyCount: 1, xff: []string{"192.0.2.1, 198.51.100.1"}, remoteAddr: "203.0.113.1:1234", wantIP: "198.51.100.1"},
		{name: "proxy 1 multiple headers", proxyCount: 1, xff: []string{"192.0.2.1", "198.51.100.1"}, remoteAddr: "203.0.113.1:1234", wantIP: "198.51.100.1"},
		{name: "proxy 1 spaces", proxyCount: 1, xff: []string{"  192.0.2.1 ,   198.51.100.1  "}, remoteAddr: "203.0.113.1:1234", wantIP: "198.51.100.1"},
		{name: "proxy 1 trailing empty entry", proxyCount: 1, xff: []string{"198.51.100.1, "}, remoteAddr: "203.0.113.1:1234", wantIP: "198.51.100.1"},
		{name: "proxy 1 empty entries only", proxyCount: 1, xff: []string{" , ,"}, remoteAddr: "203.0.113.1:1234", wantIP: "203.0.113.1", wantPort: "1234"},
		{name: "proxy 1 xff with port", proxyCount: 1, xff: []string{"198.51.100.1:5555"}, remoteAddr: "203.0.113.1:1234", wantIP: "198.51.100.1", wantPort: "5555"},
		{name: "proxy 1 invalid entry skipped", proxyCount: 1, xff: []string{"unknown"}, remoteAddr: "203.0.113.1:1234", wantIP: "203.0.113.1", wantPort: "1234"},
		{name: "proxy 1 loopback last hop not counted", proxyCount: 1, xff: []string{"198.51.100.1"}, remoteAddr: "127.0.0.1:1234", wantIP: "198.51.100.1"},
		{name: "proxy 1 loopback last hop with chain", proxyCount: 1, xff: []string{"192.0.2.1, 198.51.100.1"}, remoteAddr: "127.0.0.1:1234", wantIP: "192.0.2.1"},
		{name: "proxy 1 ipv6 loopback last hop", proxyCount: 1, xff: []string{"198.51.100.1"}, remoteAddr: "[::1]:1234", wantIP: "198.51.100.1"},
		{name: "proxy 1 loopback in chain skipped", proxyCount: 1, xff: []string{"192.0.2.1, 127.0.0.1"}, remoteAddr: "203.0.113.1:1234", wantIP: "192.0.2.1"},
		{name: "proxy 1 loopback only", proxyCount: 1, remoteAddr: "127.0.0.1:1234", wantIP: "127.0.0.1", wantPort: "1234"},
		{name: "proxy 1 loopback xff and peer", proxyCount: 1, xff: []string{"127.0.0.1"}, remoteAddr: "127.0.0.1:1234", wantIP: "127.0.0.1"},
		{name: "proxy 2 chain", proxyCount: 2, xff: []string{"192.0.2.1, 198.51.100.1"}, remoteAddr: "203.0.113.1:1234", wantIP: "192.0.2.1"},
		{name: "proxy 2 multiple headers", proxyCount: 2, xff: []string{"192.0.2.1", "198.51.100.1"}, remoteAddr: "203.0.113.1:1234", wantIP: "192.0.2.1"},
		{name: "proxy 2 short chain uses first entry", proxyCount: 2, xff: []string{"198.51.100.1"}, remoteAddr: "203.0.113.1:1234", wantIP: "198.51.100.1"},
		{name: "proxy 2 client supplied entries ignored", proxyCount: 2, xff: []string{"6.6.6.6, 192.0.2.1, 198.51.100.1"}, remoteAddr: "203.0.113.1:1234", wantIP: "192.0.2.1"},
		{name: "proxy 2 loopback in chain", proxyCount: 2, xff: []string{"192.0.2.1, 127.0.0.1, 198.51.100.1"}, remoteAddr: "203.0.113.1:1234", wantIP: "192.0.2.1"},
		// Empty and loopback entries met after the first valid address still count as a proxy hop.
		{name: "proxy 2 empty entry in chain counts as hop", proxyCount: 2, xff: []string{"192.0.2.9, 192.0.2.1, "}, remoteAddr: "203.0.113.1:1234", wantIP: "192.0.2.1"},
		{name: "proxy 2 loopback entry in chain counts as hop", proxyCount: 2, xff: []string{"192.0.2.9, 192.0.2.1, 127.0.0.1"}, remoteAddr: "203.0.113.1:1234", wantIP: "192.0.2.1"},
		{name: "proxy 0 ipv6 peer", proxyCount: 0, remoteAddr: "[2001:db8::1]:443", wantIP: "2001:db8::1", wantPort: "443"},
		{name: "proxy 1 ipv6 xff without port", proxyCount: 1, xff: []string{"2001:db8::2"}, remoteAddr: "[2001:db8::1]:443", wantIP: "2001:db8::2"},
		{name: "proxy 1 ipv6 xff with port", proxyCount: 1, xff: []string{"[2001:db8::2]:8080"}, remoteAddr: "[2001:db8::1]:443", wantIP: "2001:db8::2", wantPort: "8080"},
		// A bracketed IPv6 address without a port is not recognised, so the peer is used.
		{name: "proxy 1 ipv6 xff bracketed without port", proxyCount: 1, xff: []string{"[2001:db8::2]"}, remoteAddr: "[2001:db8::1]:443", wantIP: "2001:db8::1", wantPort: "443"},
		{name: "proxy 1 ipv6 chain", proxyCount: 1, xff: []string{"2001:db8::3, 2001:db8::2"}, remoteAddr: "[2001:db8::1]:443", wantIP: "2001:db8::2"},
		{name: "no address", proxyCount: 1, remoteAddr: "", wantIP: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tt.remoteAddr
			for _, xff := range tt.xff {
				r.Header.Add("X-Forwarded-For", xff)
			}

			ip, port := extractClientAddressFromRequest(zap.NewNop(), newClientAddressTestConfig(tt.proxyCount), r)
			assert.Equal(t, tt.wantIP, ip)
			assert.Equal(t, tt.wantPort, port)
		})
	}
}

func TestExtractClientAddressFromContext(t *testing.T) {
	tests := []struct {
		name       string
		proxyCount int
		xff        []string
		peerAddr   net.Addr
		wantIP     string
		wantPort   string
	}{
		// Direct gRPC connections.
		{name: "proxy 0 peer only", proxyCount: 0, peerAddr: &net.TCPAddr{IP: net.ParseIP("203.0.113.1"), Port: 1234}, wantIP: "203.0.113.1", wantPort: "1234"},
		{name: "proxy 0 ignores xff", proxyCount: 0, xff: []string{"198.51.100.1"}, peerAddr: &net.TCPAddr{IP: net.ParseIP("203.0.113.1"), Port: 1234}, wantIP: "203.0.113.1", wantPort: "1234"},
		{name: "proxy 1 peer only", proxyCount: 1, peerAddr: &net.TCPAddr{IP: net.ParseIP("203.0.113.1"), Port: 1234}, wantIP: "203.0.113.1", wantPort: "1234"},
		{name: "proxy 1 xff and peer", proxyCount: 1, xff: []string{"198.51.100.1"}, peerAddr: &net.TCPAddr{IP: net.ParseIP("203.0.113.1"), Port: 1234}, wantIP: "198.51.100.1"},
		{name: "proxy 1 loopback peer", proxyCount: 1, xff: []string{"198.51.100.1"}, peerAddr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234}, wantIP: "198.51.100.1"},
		{name: "proxy 0 ipv6 peer", proxyCount: 0, peerAddr: &net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Port: 443}, wantIP: "2001:db8::1", wantPort: "443"},
		// In-process gateway calls, where the gateway appends the HTTP remote address without its port and there is no peer.
		{name: "gateway proxy 0", proxyCount: 0, xff: []string{"192.0.2.1, 203.0.113.1"}, wantIP: "203.0.113.1"},
		{name: "gateway proxy 1", proxyCount: 1, xff: []string{"192.0.2.1, 203.0.113.1"}, wantIP: "192.0.2.1"},
		{name: "gateway proxy 1 no forwarded entries", proxyCount: 1, xff: []string{"203.0.113.1"}, wantIP: "203.0.113.1"},
		{name: "gateway proxy 1 multiple values", proxyCount: 1, xff: []string{"192.0.2.1", "198.51.100.1, 203.0.113.1"}, wantIP: "198.51.100.1"},
		{name: "gateway proxy 1 empty entry", proxyCount: 1, xff: []string{"192.0.2.1, , 203.0.113.1"}, wantIP: "192.0.2.1"},
		{name: "gateway proxy 1 loopback remote", proxyCount: 1, xff: []string{"192.0.2.1, 198.51.100.1, 127.0.0.1"}, wantIP: "192.0.2.1"},
		{name: "gateway proxy 1 loopback only", proxyCount: 1, xff: []string{"127.0.0.1"}, wantIP: "127.0.0.1"},
		{name: "gateway proxy 2", proxyCount: 2, xff: []string{"192.0.2.1, 198.51.100.1, 203.0.113.1"}, wantIP: "192.0.2.1"},
		{name: "gateway proxy 1 ipv6", proxyCount: 1, xff: []string{"2001:db8::2, 2001:db8::1"}, wantIP: "2001:db8::2"},
		{name: "no address", proxyCount: 1, wantIP: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if len(tt.xff) > 0 {
				md := metadata.MD{}
				md.Append("x-forwarded-for", tt.xff...)
				ctx = metadata.NewIncomingContext(ctx, md)
			}
			if tt.peerAddr != nil {
				ctx = peer.NewContext(ctx, &peer.Peer{Addr: tt.peerAddr})
			}

			ip, port := extractClientAddressFromContext(zap.NewNop(), newClientAddressTestConfig(tt.proxyCount), ctx)
			assert.Equal(t, tt.wantIP, ip)
			assert.Equal(t, tt.wantPort, port)
		})
	}
}
