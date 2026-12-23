package wstransport

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"pocket-pet-remake/server/internal/module/session"
	"pocket-pet-remake/server/internal/platform/errcode"
	"pocket-pet-remake/server/internal/platform/idgen"
	"pocket-pet-remake/server/internal/protocol"
)

// hubConnection 是停服阶段只需要识别和关闭的最小连接边界，便于独立验证连接排空逻辑。
type hubConnection interface {
	ID() string
	Close() error
}

type Hub struct {
	logger         *log.Logger
	router         *Router
	sessionService *session.Service
	upgrader       websocket.Upgrader

	connectionMu sync.Mutex
	connections  map[string]hubConnection
	connectionWG sync.WaitGroup
	closing      bool
}

func NewHub(logger *log.Logger, router *Router, sessionService *session.Service) *Hub {
	return &Hub{
		logger:         logger,
		router:         router,
		sessionService: sessionService,
		connections:    make(map[string]hubConnection),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin: func(_ *http.Request) bool {
				return true
			},
		},
	}
}

func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	wsConn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.logger.Printf("upgrade websocket: %v", err)
		return
	}

	connID, err := idgen.RandomHex(12)
	if err != nil {
		h.logger.Printf("generate conn id: %v", err)
		_ = wsConn.Close()
		return
	}

	conn := NewConnection(connID, wsConn)
	wsConn.SetReadLimit(1 << 20)
	if !h.registerConnection(conn) {
		_ = conn.Close()
		<-conn.writerDone
		return
	}
	defer h.unregisterConnection(conn.ID())
	h.serveConn(conn)
}

// registerConnection 在进入读取循环前登记连接，使停服流程可以关闭并等待所有 WebSocket 请求处理结束。
// closing 一旦置位就不再接受新连接，避免停服排空期间产生新的移动写入。
func (h *Hub) registerConnection(conn hubConnection) bool {
	if h == nil || conn == nil {
		return false
	}
	h.connectionMu.Lock()
	defer h.connectionMu.Unlock()
	if h.closing {
		return false
	}
	h.connections[conn.ID()] = conn
	h.connectionWG.Add(1)
	return true
}

// unregisterConnection 在连接读取循环和断线生命周期回调全部结束后移除登记。
func (h *Hub) unregisterConnection(connID string) {
	if h == nil {
		return
	}
	h.connectionMu.Lock()
	delete(h.connections, connID)
	h.connectionMu.Unlock()
	h.connectionWG.Done()
}

// Shutdown 停止接收新 WebSocket，关闭所有现有连接，并等待正在处理的消息及断线回调结束。
// 应用只有在该方法返回后才停止移动持久化 worker，确保最后一个已接收移动包仍能标记 dirty 并完成断线写回。
func (h *Hub) Shutdown(ctx context.Context) error {
	if h == nil {
		return nil
	}
	h.connectionMu.Lock()
	h.closing = true
	connections := make([]hubConnection, 0, len(h.connections))
	for _, conn := range h.connections {
		connections = append(connections, conn)
	}
	h.connectionMu.Unlock()

	for _, conn := range connections {
		_ = conn.Close()
	}
	done := make(chan struct{})
	go func() {
		h.connectionWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// 每个连接只有一个读协程和一个串行处理者。读协程不访问会话和玩法状态。
type inboundMessage struct {
	packet      *protocol.Packet
	received    time.Time
	movement    *protocol.MoveIntentReq
	transferSeq uint32
}

// 只允许合并连续的行走坐标。停步、传送、旧协议和其他命令均保持原始顺序。
func decodeInbound(raw []byte) inboundMessage {
	msg := inboundMessage{received: time.Now()}
	packet, err := protocol.DecodePacket(raw)
	if err != nil {
		return msg
	}
	msg.packet = packet
	if packet.Cmd == protocol.CmdMoveIntentReq {
		var req protocol.MoveIntentReq
		if protocol.UnmarshalBody(packet.Body, &req) != nil {
			return msg
		}
		if req.MapTeleport || req.TargetSceneID != 0 {
			msg.transferSeq = req.MoveSeq
		} else if req.SceneID != 0 && req.MoveSeq != 0 && req.PortalID == 0 && req.TargetPos != nil && req.Moving != nil && *req.Moving {
			msg.movement = &req
		}
	}
	return msg
}

// 仅消费已经在等待的包，不增加定时等待。遇到不可合并消息时保留它作为下一次处理的起点。
func latestWalkingReport(current inboundMessage, pending <-chan inboundMessage) (inboundMessage, *inboundMessage) {
	for remaining := len(pending); current.movement != nil && remaining > 0; remaining-- {
		next := <-pending
		if next.movement == nil || next.movement.SceneID != current.movement.SceneID || next.movement.MoveSeq <= current.movement.MoveSeq {
			return current, &next
		}
		current = next
	}
	return current, nil
}

func (h *Hub) serveConn(conn *Connection) {
	// 有界缓冲限制慢连接占用。业务顺序不变，避免普通移动逐包等待 Redis 阻塞后续传送。
	pending := make(chan inboundMessage, 16)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(pending)
		for {
			kind, raw, err := conn.ws.ReadMessage()
			if err != nil {
				if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					h.logger.Printf("read websocket message failed: %T", err)
				}
				return
			}
			if kind != websocket.BinaryMessage {
				continue
			}
			select {
			case pending <- decodeInbound(raw):
			case <-stop:
				return
			}
		}
	}()
	defer func() {
		close(stop)
		_ = conn.Close()
		<-done
		// 等待读写协程全部退出，再注销该连接。
		<-conn.writerDone
		h.sessionService.Disconnect(conn.ID())
	}()

	var saved *inboundMessage
	for {
		var msg inboundMessage
		if saved != nil {
			msg = *saved
			saved = nil
		} else {
			var ok bool
			msg, ok = <-pending
			if !ok {
				return
			}
		}
		if msg.movement != nil && h.sessionService.IsAuthenticated(conn.ID()) {
			msg, saved = latestWalkingReport(msg, pending)
		}
		if msg.packet == nil {
			if sendError(conn, 0, errcode.WSCodeInvalidPacket, "invalid packet") != nil {
				return
			}
			continue
		}
		if msg.transferSeq != 0 {
			h.logger.Printf("[SceneTransition][Server] move_seq=%d queue_ms=%d", msg.transferSeq, time.Since(msg.received).Milliseconds())
		}
		if err := h.router.handlePacket(conn, msg.packet); err != nil {
			h.logger.Printf("handle websocket message cmd=%s seq=%d err=%v", wsCmdName(msg.packet.Cmd), msg.packet.Seq, err)
			return
		}
	}
}
