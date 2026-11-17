// Copyright (c) 2026, The OTNS Authors.
// All rights reserved.
//
// Redistribution and use in source and binary forms, with or without
// modification, are permitted provided that the following conditions are met:
// 1. Redistributions of source code must retain the above copyright
//    notice, this list of conditions and the following disclaimer.
// 2. Redistributions in binary form must reproduce the above copyright
//    notice, this list of conditions and the following disclaimer in the
//    documentation and/or other materials provided with the distribution.
// 3. Neither the name of the copyright holder nor the
//    names of its contributors may be used to endorse or promote products
//    derived from this software without specific prior written permission.
//
// THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS"
// AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
// IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE
// ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT HOLDER OR CONTRIBUTORS BE
// LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR
// CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF
// SUBSTITUTE GOODS OR SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS
// INTERRUPTION) HOWEVER CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN
// CONTRACT, STRICT LIABILITY, OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE)
// ARISING IN ANY WAY OUT OF THE USE OF THIS SOFTWARE, EVEN IF ADVISED OF THE
// POSSIBILITY OF SUCH DAMAGE.

package dispatcher

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testPingDstAddr1 = "fdde:ad00:beef:0:0:ff:fe00:1000"
	testPingDstAddr2 = "fdde:ad00:beef:0:0:ff:fe00:2000"
)

func TestCollectPingsFlushesTimedOutRequests(t *testing.T) {
	d := &Dispatcher{CurTime: 1_000_000}
	node := mockNode1()
	node.D = d

	node.onPingRequest(1_000_000, testPingDstAddr1, 16)
	node.onPingRequest(5_000_000, testPingDstAddr2, 32)
	require.Len(t, node.pendingPings, 2)

	// Just before the timeout boundary (timestamp + maxPingDelayUs - 1), request is not yet expired.
	d.CurTime = 1_000_000 + maxPingDelayUs - 1
	assert.Empty(t, node.CollectPings())
	require.Len(t, node.pendingPings, 2)

	// At exact timeout boundary (timestamp + maxPingDelayUs == CurTime), request is expired and flushed.
	d.CurTime = 1_000_000 + maxPingDelayUs
	results := node.CollectPings()
	require.Len(t, results, 1)
	assert.Equal(t, &PingResult{
		Dst:      testPingDstAddr1,
		DataSize: 16,
		Delay:    maxPingDelayUs,
	}, results[0])
	require.Len(t, node.pendingPings, 1)
	assert.Equal(t, testPingDstAddr2, node.pendingPings[0].Dst)

	// Subsequent CollectPings before the second request expires returns empty while keeping it pending.
	assert.Empty(t, node.CollectPings())
	require.Len(t, node.pendingPings, 1)

	// Reaching the second request's timeout boundary flushes it as well.
	d.CurTime = 5_000_000 + maxPingDelayUs
	results = node.CollectPings()
	require.Len(t, results, 1)
	assert.Equal(t, &PingResult{
		Dst:      testPingDstAddr2,
		DataSize: 32,
		Delay:    maxPingDelayUs,
	}, results[0])
	assert.Empty(t, node.pendingPings)
}

func TestOnPingReplyTimeoutAndLateReplyCapping(t *testing.T) {
	d := &Dispatcher{CurTime: 1_000_000}
	node := mockNode1()
	node.D = d

	// Reply at maxPingDelayUs - 1 succeeds with its actual delay.
	node.onPingRequest(1_000_000, testPingDstAddr1, 16)
	d.CurTime = 1_000_000 + maxPingDelayUs - 1
	node.onPingReply(1_000_000, testPingDstAddr1, 16, 64)
	assert.Empty(t, node.pendingPings)

	results := node.CollectPings()
	require.Len(t, results, 1)
	assert.Equal(t, &PingResult{
		Dst:      testPingDstAddr1,
		DataSize: 16,
		Delay:    maxPingDelayUs - 1,
	}, results[0])

	// Reply at exact timeout boundary (maxPingDelayUs) is treated as expired.
	node.onPingRequest(2_000_000, testPingDstAddr1, 16)
	d.CurTime = 2_000_000 + maxPingDelayUs
	node.onPingReply(2_000_000, testPingDstAddr1, 16, 64)
	assert.Empty(t, node.pendingPings)

	results = node.CollectPings()
	require.Len(t, results, 1)
	assert.Equal(t, &PingResult{
		Dst:      testPingDstAddr1,
		DataSize: 16,
		Delay:    maxPingDelayUs,
	}, results[0])

	// Late reply arriving after maxPingDelayUs is capped to maxPingDelayUs.
	node.onPingRequest(3_000_000, testPingDstAddr1, 16)
	d.CurTime = 3_000_000 + maxPingDelayUs + 2_000_000
	node.onPingReply(3_000_000, testPingDstAddr1, 16, 64)
	assert.Empty(t, node.pendingPings)

	results = node.CollectPings()
	require.Len(t, results, 1)
	assert.Equal(t, &PingResult{
		Dst:      testPingDstAddr1,
		DataSize: 16,
		Delay:    maxPingDelayUs,
	}, results[0])

	// Late reply arriving after CollectPings already flushed the request does not emit a duplicate result.
	node.onPingRequest(4_000_000, testPingDstAddr1, 16)
	d.CurTime = 4_000_000 + maxPingDelayUs + 1_000_000
	results = node.CollectPings()
	require.Len(t, results, 1)
	assert.Equal(t, maxPingDelayUs, results[0].Delay)

	d.CurTime = 4_000_000 + maxPingDelayUs + 2_000_000
	node.onPingReply(4_000_000, testPingDstAddr1, 16, 64)
	assert.Empty(t, node.CollectPings())

	// Unrelated pending ping at exact timeout boundary is flushed during onPingReply,
	// while another non-expired pending ping remains pending.
	node.onPingRequest(5_000_000, testPingDstAddr1, 16)
	node.onPingRequest(6_000_000, testPingDstAddr2, 32)
	node.onPingRequest(7_000_000, testPingDstAddr1, 24)
	d.CurTime = 5_000_000 + maxPingDelayUs
	node.onPingReply(6_000_000, testPingDstAddr2, 32, 64)
	require.Len(t, node.pendingPings, 1)
	assert.Equal(t, uint64(7_000_000), node.pendingPings[0].Timestamp)
	assert.Equal(t, testPingDstAddr1, node.pendingPings[0].Dst)

	results = node.CollectPings()
	require.Len(t, results, 2)
	assert.Equal(t, &PingResult{
		Dst:      testPingDstAddr1,
		DataSize: 16,
		Delay:    maxPingDelayUs,
	}, results[0])
	assert.Equal(t, &PingResult{
		Dst:      testPingDstAddr2,
		DataSize: 32,
		Delay:    maxPingDelayUs - 1_000_000,
	}, results[1])
}

func TestOnPingReplyClampsUnderflowDelay(t *testing.T) {
	d := &Dispatcher{CurTime: 9_999_000}
	node := mockNode1()
	node.D = d

	// Reply with CurTime < req.Timestamp clamps delay to 0 instead of underflowing.
	node.onPingRequest(10_000_000, testPingDstAddr1, 16)
	node.onPingReply(10_000_000, testPingDstAddr1, 16, 64)
	assert.Empty(t, node.pendingPings)

	results := node.CollectPings()
	require.Len(t, results, 1)
	assert.Equal(t, &PingResult{
		Dst:      testPingDstAddr1,
		DataSize: 16,
		Delay:    0,
	}, results[0])
}

func TestCollectPingsPreservesRepliedAndTimedOutResults(t *testing.T) {
	d := &Dispatcher{CurTime: 1_000_000}
	node := mockNode1()
	node.D = d

	node.onPingRequest(1_000_000, testPingDstAddr1, 16)
	d.CurTime = 1_025_000
	node.onPingReply(1_000_000, testPingDstAddr1, 16, 64)

	// Next ping gets no reply because destination becomes unreachable.
	node.onPingRequest(2_000_000, testPingDstAddr1, 16)
	d.CurTime = 2_000_000 + maxPingDelayUs + 100

	results := node.CollectPings()
	require.Len(t, results, 2)
	assert.Equal(t, &PingResult{
		Dst:      testPingDstAddr1,
		DataSize: 16,
		Delay:    25_000,
	}, results[0])
	assert.Equal(t, &PingResult{
		Dst:      testPingDstAddr1,
		DataSize: 16,
		Delay:    maxPingDelayUs,
	}, results[1])
	assert.Empty(t, node.pendingPings)
}

func TestPingNilDispatcherSafe(t *testing.T) {
	node := mockNode1()
	node.onPingRequest(1_000_000, testPingDstAddr1, 16)
	node.onPingReply(1_000_000, testPingDstAddr1, 16, 64)
	assert.Empty(t, node.CollectPings())
	assert.Len(t, node.pendingPings, 1)
}
