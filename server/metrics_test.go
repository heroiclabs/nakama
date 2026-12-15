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
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uber-go/tally/v4"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
)

func TestMetricsCounterAddNegativeDoesNotPanic(t *testing.T) {
	logger := zap.NewNop()
	cfg := NewConfig(logger)
	cfg.Metrics.ReportingFreqSec = 1
	reportingInterval := time.Duration(cfg.Metrics.ReportingFreqSec) * time.Second
	flushWait := reportingInterval + 200*time.Millisecond

	metrics := NewLocalMetrics(logger, logger, nil, cfg)
	defer metrics.Stop(logger)

	module := &RuntimeGoNakamaModule{metrics: metrics}
	module.MetricsCounterAdd("panic_counter", nil, 1)

	time.Sleep(flushWait)
	module.MetricsCounterAdd("panic_counter", nil, -1)

	time.Sleep(flushWait)
}

func TestLocalMetricsRequestAndMessageSeries(t *testing.T) {
	logger := zap.NewNop()
	cfg := NewConfig(logger)
	cfg.Metrics.Prefix = ""
	// A report resets counter snapshots, so keep it out of the test window.
	cfg.Metrics.ReportingFreqSec = 3600

	metrics := NewLocalMetrics(logger, logger, nil, cfg)
	defer metrics.Stop(logger)

	// Series only appear once something is recorded to them.
	counters, timers := metricsSeriesSnapshot(t, metrics)
	require.Empty(t, counters)
	require.Empty(t, timers)

	getAccount := API_PREFIX + "GetAccount"
	metrics.Message(10, false)
	metrics.Message(5, true)
	metrics.MessageBytesSent(7)
	metrics.Api(getAccount, time.Millisecond, 3, 4, codes.OK)
	metrics.Api(getAccount, time.Millisecond, 1, 2, codes.NotFound)
	// Never fails, so it must not get an errors series.
	metrics.Api(API_PREFIX+"ListFriends", time.Millisecond, 1, 1, codes.OK)
	metrics.ApiRpc("my_rpc", time.Millisecond, 8, 9, codes.OK)
	// Runtime code can return codes outside the gRPC range.
	metrics.WsRpc("my_rpc", time.Millisecond, 2, 3, codes.Code(99))
	metrics.WsRpc("my_rpc", time.Millisecond, 2, 3, codes.Code(99))
	metrics.ApiBefore(getAccount, time.Millisecond, false)
	metrics.ApiAfter(getAccount, time.Millisecond, true)
	metrics.PresenceEvent(time.Millisecond, time.Millisecond)
	metrics.PresenceEvent(time.Millisecond, time.Millisecond)

	counters, timers = metricsSeriesSnapshot(t, metrics)
	require.Equal(t, map[string]int64{
		"overall_count":              8,
		"overall_recv_bytes":         32,
		"overall_sent_bytes":         29,
		"overall_errors":             4,
		"overall_request_count":      6,
		"overall_request_recv_bytes": 17,
		"overall_request_sent_bytes": 22,
		"overall_request_errors":     3,
		"overall_message_count":      2,
		"overall_message_recv_bytes": 15,
		"overall_message_sent_bytes": 7,
		"overall_message_errors":     1,

		"GetAccount_count":      2,
		"GetAccount_recv_bytes": 4,
		"GetAccount_sent_bytes": 6,
		"GetAccount_errors":     1,

		"ListFriends_count":      1,
		"ListFriends_recv_bytes": 1,
		"ListFriends_sent_bytes": 1,

		"Rpc_count{rpc_id=my_rpc}":      3,
		"Rpc_recv_bytes{rpc_id=my_rpc}": 12,
		"Rpc_sent_bytes{rpc_id=my_rpc}": 15,
		"Rpc_errors{rpc_id=my_rpc}":     2,

		"count{rpc_code=OK,rpc_id=GetAccount,transport=api}":            1,
		"recv_bytes{rpc_code=OK,rpc_id=GetAccount,transport=api}":       3,
		"sent_bytes{rpc_code=OK,rpc_id=GetAccount,transport=api}":       4,
		"count{rpc_code=NotFound,rpc_id=GetAccount,transport=api}":      1,
		"recv_bytes{rpc_code=NotFound,rpc_id=GetAccount,transport=api}": 1,
		"sent_bytes{rpc_code=NotFound,rpc_id=GetAccount,transport=api}": 2,
		"count{rpc_code=OK,rpc_id=ListFriends,transport=api}":           1,
		"recv_bytes{rpc_code=OK,rpc_id=ListFriends,transport=api}":      1,
		"sent_bytes{rpc_code=OK,rpc_id=ListFriends,transport=api}":      1,
		"count{rpc_code=OK,rpc_id=my_rpc,transport=api_rpc}":            1,
		"recv_bytes{rpc_code=OK,rpc_id=my_rpc,transport=api_rpc}":       8,
		"sent_bytes{rpc_code=OK,rpc_id=my_rpc,transport=api_rpc}":       9,
		"count{rpc_code=Code_99_,rpc_id=my_rpc,transport=ws_rpc}":       2,
		"recv_bytes{rpc_code=Code_99_,rpc_id=my_rpc,transport=ws_rpc}":  4,
		"sent_bytes{rpc_code=Code_99_,rpc_id=my_rpc,transport=ws_rpc}":  6,

		"overall_before_count":    1,
		"before_GetAccount_count": 1,
		"overall_after_count":     1,
		"overall_after_errors":    1,
		"after_GetAccount_count":  1,
		"after_GetAccount_errors": 1,

		"presence_event_count": 2,
	}, counters)
	require.Equal(t, []string{
		"GetAccount_latency_ms",
		"ListFriends_latency_ms",
		"Rpc_latency_ms{rpc_id=my_rpc}",
		"after_GetAccount_latency",
		"after_GetAccount_latency_ms",
		"before_GetAccount_latency",
		"before_GetAccount_latency_ms",
		"latency{rpc_code=Code_99_,rpc_id=my_rpc,transport=ws_rpc}",
		"latency{rpc_code=NotFound,rpc_id=GetAccount,transport=api}",
		"latency{rpc_code=OK,rpc_id=GetAccount,transport=api}",
		"latency{rpc_code=OK,rpc_id=ListFriends,transport=api}",
		"latency{rpc_code=OK,rpc_id=my_rpc,transport=api_rpc}",
		"overall_after_latency",
		"overall_after_latency_ms",
		"overall_before_latency",
		"overall_before_latency_ms",
		"overall_latency_ms",
		"presence_event_dequeue_latency_ms",
		"presence_event_process_latency_ms",
	}, timers)
}

// metricsSeriesSnapshot returns counter values and the sorted timer series, keyed as name{tag=value,...}
// without the node_name tag. Timer values go straight to the Prometheus reporter, so only their series are returned.
func metricsSeriesSnapshot(t *testing.T, metrics *LocalMetrics) (map[string]int64, []string) {
	t.Helper()
	scope, ok := metrics.PrometheusScope.(tally.TestScope)
	require.True(t, ok)
	snapshot := scope.Snapshot()

	counters := make(map[string]int64, len(snapshot.Counters()))
	for _, c := range snapshot.Counters() {
		counters[metricsSeriesKey(c.Name(), c.Tags())] = c.Value()
	}
	timers := make([]string, 0, len(snapshot.Timers()))
	for _, timer := range snapshot.Timers() {
		timers = append(timers, metricsSeriesKey(timer.Name(), timer.Tags()))
	}
	sort.Strings(timers)
	return counters, timers
}

func metricsSeriesKey(name string, tags map[string]string) string {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		if k != "node_name" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return name
	}
	sort.Strings(keys)
	var sb strings.Builder
	sb.WriteString(name)
	sb.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(k + "=" + tags[k])
	}
	sb.WriteByte('}')
	return sb.String()
}
