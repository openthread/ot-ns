// Copyright (c) 2020-2026, The OTNS Authors.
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
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"

	. "github.com/openthread/ot-ns/event"
	"github.com/openthread/ot-ns/logger"
	"github.com/openthread/ot-ns/radiomodel"
	. "github.com/openthread/ot-ns/types"
)

const (
	maxPingResultCount        = 1000
	maxPingDelayUs     uint64 = 10 * 1000000
	maxJoinResultCount        = 1000
)

type pingRequest struct {
	Timestamp uint64
	Dst       string
	DataSize  int
}

type PingResult struct {
	Dst      string
	DataSize int
	Delay    uint64
}

type joinerSession struct {
	StartTime  uint64
	JoinedTime uint64
	StopTime   uint64
}

type JoinResult struct {
	JoinDuration    uint64
	SessionDuration uint64
}

type Node struct {
	D           *Dispatcher
	Id          NodeId
	X, Y, Z     int
	PartitionId uint32
	ExtAddr     uint64
	Rloc16      uint16
	CreateTime  uint64
	CurTime     uint64
	Mode        NodeMode
	Role        OtDeviceRole
	Type        string
	RadioNode   *radiomodel.RadioNode

	conn            net.Conn
	hasDisconnected bool // keeps track of whether the node process disconnected
	msgId           uint64
	err             error
	failureCtrl     *FailureCtrl // keeps track of radio failures scheduled by OTNS
	isFailed        bool         // current state related to scheduled radio failures
	pendingPings    []*pingRequest
	pingResults     []*PingResult
	joinerState     OtJoinerState
	joinerSession   *joinerSession
	joinResults     []*JoinResult
	logger          *logger.NodeLogger
}

func newNode(d *Dispatcher, nodeid NodeId, cfg *NodeConfig) *Node {
	logger.AssertTrue(cfg.RadioRange >= 0)

	radioCfg := &radiomodel.RadioNodeConfig{
		X:          cfg.X,
		Y:          cfg.Y,
		Z:          cfg.Z,
		RadioRange: cfg.RadioRange,
	}

	nc := &Node{
		D:               d,
		Id:              nodeid,
		CurTime:         d.CurTime,
		CreateTime:      d.CurTime,
		X:               cfg.X,
		Y:               cfg.Y,
		Z:               cfg.Z,
		ExtAddr:         InvalidExtAddr,
		Rloc16:          InvalidRloc16,
		Mode:            DefaultNodeMode(),
		Role:            OtDeviceRoleDisabled,
		Type:            cfg.Type,
		conn:            nil, // connection will be set when first event is received from node.
		hasDisconnected: false,
		err:             nil, // keep track of connection errors.
		RadioNode:       radiomodel.NewRadioNode(nodeid, radioCfg),
		joinerState:     OtJoinerStateIdle,
		logger:          logger.GetNodeLogger(d.cfg.OutputDir, d.cfg.SimulationId, cfg),
	}

	nc.failureCtrl = newFailureCtrl(nc, NonFailTime)
	return nc
}

func (node *Node) exit() {
	node.DisconnectSocket()
	node.hasDisconnected = true
	node.logger.Close()
}

// DisconnectSocket closes the socket connection (if any) with the node process.
func (node *Node) DisconnectSocket() {
	if node.conn != nil {
		err := node.conn.Close()
		if err == nil {
			logger.Tracef("Closed dispatcher node %d socket connection.", node.Id)
		}
	}
}

func (node *Node) String() string {
	return GetNodeName(node.Id)
}

// SendToUART sends any data to virtual time UART of the node.
func (node *Node) SendToUART(data []byte) error {
	var err error
	evt := &Event{
		Timestamp: node.D.CurTime,
		Type:      EventTypeUartWrite,
		Data:      data,
		NodeId:    node.Id,
	}

	node.logger.Tracef("UART-write: %s", data)
	node.sendEvent(evt)
	if node.err != nil {
		err = node.err
	}
	return err
}

func (node *Node) SendRfSimEvent(writeValue bool, param RfSimParam, value RfSimParamValue) error {
	var eventType EventType
	if writeValue {
		eventType = EventTypeRadioRfSimParamSet
	} else {
		eventType = EventTypeRadioRfSimParamGet
	}

	evt := &Event{
		Timestamp: node.D.CurTime,
		Type:      eventType,
		NodeId:    node.Id,
		RfSimParamData: RfSimParamEventData{
			Param: param,
			Value: int32(value),
		},
	}
	node.sendEvent(evt)
	return node.err
}

// SendEvent sends Event evt serialized to the node, over socket. It uses evt.Timestamp
// to calculate the evt.Delay value based on the target node's CurTime; and
// it sets evt.nodeId to the Id of the current node.
// Any send-errors are stored in node.err.
func (node *Node) sendEvent(evt *Event) {
	node.msgId += 1
	evt.NodeId = node.Id
	evt.MsgId = node.msgId
	oldTime := node.CurTime
	logger.AssertTrue(evt.Timestamp == node.D.CurTime)
	evt.Delay = evt.Timestamp - oldTime

	// time keeping - move node's time to the current send-event's time.
	node.D.alarmMgr.SetNotified(node.Id)
	node.CurTime += evt.Delay
	logger.AssertTrue(node.CurTime == node.D.CurTime)

	// re-evaluate the FailureCtrl when node time advances.
	if evt.Timestamp > oldTime {
		reEvaluateTime, isUpdated := node.failureCtrl.OnTimeAdvanced(oldTime)
		if isUpdated {
			wakeEvt := &Event{
				Type:      EventTypeAlarmFired,
				NodeId:    node.Id,
				Timestamp: reEvaluateTime,
			}
			node.D.eventQueue.Add(wakeEvt)
		}
	}

	if err, wasSocketClosed := node.sendRawData(evt.Serialize()); err != nil {
		if wasSocketClosed {
			node.DisconnectSocket() // just in case peer closed it, also close locally.
		}
		node.logger.Error(err)
		node.err = err
	} else {
		node.D.setAlive(node.Id)
	}
}

// sendRawData is INTERNAL to send bytes to socket of node. It returns the error result and
// a flag indicating whether the socket was closed by either side.
func (node *Node) sendRawData(msg []byte) (error, bool) {
	logger.AssertNotNil(node.conn)
	if _, err := node.conn.Write(msg); err != nil {
		if errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) || errors.Is(err, syscall.EPIPE) {
			return err, true
		}
		return err, false
	}
	return nil, false
}

func (node *Node) IsFailed() bool {
	return node.isFailed
}

func (node *Node) IsConnected() bool {
	return node.conn != nil && !node.hasDisconnected
}

func (node *Node) Fail() {
	if !node.isFailed {
		node.isFailed = true
		node.D.vis.OnNodeFail(node.Id)
		node.logger.Debugf("radio set to scheduled failure")
	}
}

func (node *Node) Recover() {
	if node.isFailed {
		node.isFailed = false
		node.D.vis.OnNodeRecover(node.Id)
		node.logger.Debugf("radio recovered from scheduled failure")
	}
}

func (node *Node) DumpStat() string {
	return fmt.Sprintf("CurTime=%v, Failed=%-5v, RecoverTS=%v", node.CurTime, node.isFailed, node.failureCtrl.recoverTs)
}

func (node *Node) SetFailTime(failTime FailTime) {
	node.failureCtrl.SetFailTime(failTime)
}

func (node *Node) onPingRequest(timestamp uint64, dstaddr string, datasize int) {
	if datasize < 4 {
		// if datasize < 4, timestamp is 0, these ping requests are ignored
		node.logger.Warnf("onPingRequest(): ignoring ping request with datasize=%d < 4", datasize)
		return
	}

	node.pendingPings = append(node.pendingPings, &pingRequest{
		Timestamp: timestamp,
		Dst:       dstaddr,
		DataSize:  datasize,
	})
}

func (node *Node) onPingReply(timestamp uint64, dstaddr string, datasize int, hoplimit int) {
	if datasize < 4 {
		// if datasize < 4, timestamp is 0, these ping replies are ignored
		node.logger.Warnf("onPingReply(): ignoring ping reply with datasize=%d < 4", datasize)
		return
	}

	n := 0
	for _, req := range node.pendingPings {
		if req.Timestamp+maxPingDelayUs <= node.D.CurTime {
			// ping timeout (also caps late replies at or after maxPingDelayUs)
			node.addPingResult(req.Dst, req.DataSize, maxPingDelayUs)
		} else if req.Timestamp == timestamp && req.Dst == dstaddr {
			// ping replied
			node.addPingResult(req.Dst, req.DataSize, node.D.CurTime-req.Timestamp)
		} else {
			node.pendingPings[n] = req
			n++
		}
	}

	clear(node.pendingPings[n:])
	node.pendingPings = node.pendingPings[:n]
}

func (node *Node) flushTimedOutPings() {
	if node.D == nil || len(node.pendingPings) == 0 {
		return
	}

	n := 0
	for _, req := range node.pendingPings {
		if req.Timestamp+maxPingDelayUs <= node.D.CurTime {
			node.addPingResult(req.Dst, req.DataSize, maxPingDelayUs)
		} else {
			node.pendingPings[n] = req
			n++
		}
	}

	clear(node.pendingPings[n:])
	node.pendingPings = node.pendingPings[:n]
}

func (node *Node) addPingResult(dst string, datasize int, delay uint64) {
	node.pingResults = append(node.pingResults, &PingResult{
		Dst:      dst,
		DataSize: datasize,
		Delay:    delay,
	})

	if len(node.pingResults) > maxPingResultCount {
		node.pingResults = node.pingResults[1:]
	}
}

func (node *Node) CollectPings() []*PingResult {
	node.flushTimedOutPings()
	ret := node.pingResults
	node.pingResults = nil
	return ret
}

func (node *Node) CollectJoins() []*JoinResult {
	ret := node.joinResults
	node.joinResults = nil
	return ret
}

func (node *Node) onStatusPushExtAddr(extaddr uint64) {
	logger.AssertTrue(extaddr != InvalidExtAddr)
	oldExtAddr := node.ExtAddr
	if oldExtAddr == extaddr {
		return
	}

	node.ExtAddr = extaddr
	node.D.onStatusPushExtAddr(node, oldExtAddr)
}

func (node *Node) onJoinerState(state OtJoinerState) {
	// A success join states: Idle -> Discover -> Connecting -> Connected -> Entrust -> Joined -> Idle
	// A failed join states: Idle -> Discover -> Connecting -> Idle
	if node.joinerState == state {
		return
	}

	node.joinerState = state
	switch state {
	case OtJoinerStateDiscover, OtJoinerStateConnect:
		// new joiner session started
		node.startNewJoinerSession()
	case OtJoinerStateJoined:
		if node.joinerSession != nil {
			node.joinerSession.JoinedTime = node.CurTime
		}
	case OtJoinerStateIdle:
		node.closeJoinerSession()
	}
}

func (node *Node) startNewJoinerSession() {
	if node.joinerSession != nil {
		return
	}

	node.joinerSession = &joinerSession{
		StartTime:  node.CurTime,
		JoinedTime: 0,
		StopTime:   0,
	}
}

func (node *Node) closeJoinerSession() {
	js := node.joinerSession
	if js == nil {
		return
	}

	js.StopTime = node.CurTime
	// collection join result
	node.addJoinResult(js)
	node.joinerSession = nil
}

func (node *Node) addJoinResult(js *joinerSession) {
	var joinDuration uint64
	if js.JoinedTime != 0 {
		joinDuration = js.JoinedTime - js.StartTime
	}

	sessionDuration := js.StopTime - js.StartTime

	node.joinResults = append(node.joinResults, &JoinResult{
		JoinDuration:    joinDuration,
		SessionDuration: sessionDuration,
	})

	if len(node.joinResults) > maxJoinResultCount {
		node.joinResults = node.joinResults[1:]
	}
}
