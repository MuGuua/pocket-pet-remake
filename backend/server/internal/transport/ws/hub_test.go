package wstransport

import (
	"context"
	"io"
	"log"
	"sync"
	"testing"
	"time"

	"pocket-pet-remake/server/internal/module/session"
	"pocket-pet-remake/server/internal/protocol"
)

// hubConnectionStub 模拟一个会在关闭后结束读取循环的 WebSocket 连接。
type hubConnectionStub struct {
	id        string
	closeOnce sync.Once
	closed    chan struct{}
}

// ID 返回测试连接编号。
func (c *hubConnectionStub) ID() string {
	return c.id
}

// Close 通知模拟读取循环退出。
func (c *hubConnectionStub) Close() error {
	c.closeOnce.Do(func() {
		close(c.closed)
	})
	return nil
}

// TestHubShutdownClosesAndWaitsForActiveConnections 验证停服会关闭活动连接，
// 并等待读取循环完成注销后再允许后续移动 worker 排空。
func TestHubShutdownClosesAndWaitsForActiveConnections(t *testing.T) {
	logger := log.New(io.Discard, "", 0)
	sessionService := session.NewService(logger, 10*time.Second, 30*time.Second)
	hub := NewHub(logger, nil, sessionService)
	conn := &hubConnectionStub{id: "shutdown-conn", closed: make(chan struct{})}
	if !hub.registerConnection(conn) {
		t.Fatal("registerConnection() = false, want true")
	}
	go func() {
		<-conn.closed
		hub.unregisterConnection(conn.ID())
	}()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := hub.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	hub.connectionMu.Lock()
	connectionCount := len(hub.connections)
	closing := hub.closing
	hub.connectionMu.Unlock()
	if !closing || connectionCount != 0 {
		t.Fatalf("hub closing=%t connections=%d, want true/0", closing, connectionCount)
	}
	select {
	case <-conn.closed:
	default:
		t.Fatal("active connection was not closed")
	}
	if hub.registerConnection(&hubConnectionStub{id: "late-conn", closed: make(chan struct{})}) {
		t.Fatal("registerConnection() = true after shutdown, want false")
	}
}

// 复现学校门口积压的移动上报，验证传送、停步、切换地图和倒序包不会被后续移动覆盖。
func TestWalkingBacklogPreservesPortalAndBarriers(t *testing.T) {
	walking, stopped := true, false
	encode := func(req protocol.MoveIntentReq) inboundMessage {
		t.Helper()
		packet, err := protocol.NewJSONPacket(protocol.CmdMoveIntentReq, req.MoveSeq, 0, req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := protocol.EncodePacket(packet)
		if err != nil {
			t.Fatal(err)
		}
		return decodeInbound(raw)
	}
	report := func(seq uint32) protocol.MoveIntentReq {
		return protocol.MoveIntentReq{SceneID: 5, MoveSeq: seq, Moving: &walking, TargetPos: &protocol.Vec2i{X: 6, Y: 12}}
	}
	stop := report(71)
	stop.Moving = &stopped
	other := report(71)
	other.SceneID = 6
	for _, barrier := range []protocol.MoveIntentReq{
		{SceneID: 5, MoveSeq: 71, PortalID: 5002, TargetSceneID: 6}, stop, other, report(69),
	} {
		pending := make(chan inboundMessage, 22)
		for seq := uint32(52); seq <= 70; seq++ {
			pending <- encode(report(seq))
		}
		pending <- encode(barrier)
		pending <- encode(report(72))
		latest, saved := latestWalkingReport(encode(report(51)), pending)
		if latest.packet.Seq != 70 || saved == nil || saved.packet.Seq != barrier.MoveSeq || len(pending) != 1 {
			t.Fatal("合并移动时改变了传送或停步的顺序")
		}
	}
}
