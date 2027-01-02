package realtime

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Munna-Git/syncstream/internal/metrics"
	"github.com/Munna-Git/syncstream/internal/protocol"
)

// Client is one WebSocket connection. Its user, room and role come from the
// token it connected with; its session comes from its hello message.
type Client struct {
	user    string
	roomID  string
	role    string // owner, editor or viewer, from the token
	session string // set once in readPump before the client joins a room, never changed after

	q    *sendQueue
	conn *websocket.Conn // nil in unit tests that drive rooms directly
	cfg  Config
	log  *slog.Logger
}

// socketSendBuffer caps the kernel's send buffer for each connection.
// Left alone, Linux grows it up to several megabytes per socket, which hides
// a slow client for a long time and costs a lot of memory across thousands of
// connections. With a small kernel buffer, slowness shows up quickly in our
// own bounded queue, where the room can see it and act.
const socketSendBuffer = 64 << 10

// NewClient wraps an upgraded WebSocket connection.
func NewClient(conn *websocket.Conn, user, roomID, role string, cfg Config, log *slog.Logger) *Client {
	cfg = cfg.withDefaults()
	if conn != nil {
		if tcp, ok := conn.NetConn().(*net.TCPConn); ok {
			tcp.SetWriteBuffer(socketSendBuffer)
		}
	}
	return &Client{
		user:   user,
		roomID: roomID,
		role:   role,
		q:      newSendQueue(cfg.SendBuffer),
		conn:   conn,
		cfg:    cfg,
		log:    log.With("room", roomID, "user", user),
	}
}

func (c *Client) member() protocol.Member {
	return protocol.Member{Session: c.session, User: c.user, Role: c.role}
}

// Serve runs the connection until it ends. It blocks, so the HTTP handler
// that upgraded the connection simply calls it last.
func (c *Client) Serve(ctx context.Context, hub *Hub) {
	metrics.ConnectionsActive.Inc()
	defer metrics.ConnectionsActive.Dec()

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		c.writePump()
	}()

	c.readPump(ctx, hub)
	// Reading has stopped, so the connection is finished. Make sure the
	// writer stops too (a no-op if the room already closed the queue).
	c.q.close(protocol.CloseNormal, "", false)
	<-writerDone
}

// readPump reads messages from the socket and hands them to the room.
// It is the only goroutine that reads from conn.
func (c *Client) readPump(ctx context.Context, hub *Hub) {
	c.conn.SetReadLimit(protocol.MaxMessageBytes)
	// Every pong (the browser answers our pings automatically) and every
	// message pushes the deadline forward. A client that goes silent hits
	// the deadline, ReadMessage fails, and the connection is cleaned up.
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(c.cfg.PongTimeout))
	})

	// 1. The first message must be hello, within HelloTimeout.
	c.conn.SetReadDeadline(time.Now().Add(c.cfg.HelloTimeout))
	_, data, err := c.conn.ReadMessage()
	if err != nil {
		return
	}
	hello, err := protocol.DecodeInbound(data)
	if err != nil || hello.Type != protocol.TypeHello {
		c.q.close(protocol.CloseBadMessage, "first message must be hello", false)
		return
	}
	c.session = hello.Session

	// 2. Join the room. The room sends welcome or replay into our queue.
	room, err := hub.Join(ctx, c.roomID, c, hello.LastSeq)
	if err != nil {
		code, reason := joinErrorClose(err)
		c.log.Info("join refused", "err", err)
		c.q.close(code, reason, false)
		return
	}
	defer room.leave(c)

	// 3. Read until the connection ends.
	c.conn.SetReadDeadline(time.Now().Add(c.cfg.PongTimeout))
	limiter := newTokenBucket(c.cfg.RateLimit, c.cfg.RateBurst, time.Now())
	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return // closed by the client, timed out, or closed by writePump
		}
		c.conn.SetReadDeadline(time.Now().Add(c.cfg.PongTimeout))
		metrics.MessagesReceived.Inc()

		if !limiter.allow(time.Now()) {
			metrics.RateLimitKicks.Inc()
			c.q.close(protocol.CloseRateLimited, "too many messages", false)
			return
		}
		// Decoding and validation happen here, in parallel across all
		// connections, so the room goroutine only does the cheap part.
		in, err := protocol.DecodeInbound(data)
		if err != nil || in.Type == protocol.TypeHello {
			c.q.close(protocol.CloseBadMessage, "invalid message", false)
			return
		}
		if !room.submit(c, in) {
			return // the room has closed
		}
	}
}

// writePump writes queued messages and pings to the socket.
// It is the only goroutine that writes to conn.
func (c *Client) writePump() {
	ticker := time.NewTicker(c.cfg.PingInterval)
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()

	for {
		select {
		case msg := <-c.q.reliable:
			if err := c.write(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-c.q.wake:
			if msg := c.q.takeEphemeral(); msg != nil {
				if err := c.write(websocket.TextMessage, msg); err != nil {
					return
				}
			}
		case <-ticker.C:
			if err := c.write(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-c.q.done:
			if c.q.drain {
				c.drainReliable()
			}
			// Tell the browser why we are closing. It sees this as the close
			// event's code, and decides whether and when to reconnect.
			msg := websocket.FormatCloseMessage(c.q.closeCode, c.q.closeReason)
			c.conn.WriteControl(websocket.CloseMessage, msg, time.Now().Add(time.Second))
			return
		}
	}
}

// drainReliable writes whatever is already queued, without waiting for more.
func (c *Client) drainReliable() {
	for {
		select {
		case msg := <-c.q.reliable:
			if c.write(websocket.TextMessage, msg) != nil {
				return
			}
		default:
			return
		}
	}
}

// write sends one frame. The deadline stops a stuck network connection from
// blocking this goroutine forever.
func (c *Client) write(kind int, data []byte) error {
	c.conn.SetWriteDeadline(time.Now().Add(c.cfg.WriteTimeout))
	return c.conn.WriteMessage(kind, data)
}

// joinErrorClose maps a join error to the close code the browser receives.
func joinErrorClose(err error) (int, string) {
	switch {
	case errors.Is(err, ErrRoomFull):
		return protocol.CloseRoomFull, "room is full"
	case errors.Is(err, ErrShuttingDown):
		return protocol.CloseServerRestart, "server is restarting"
	case errors.Is(err, ErrSessionTaken):
		return protocol.CloseBadMessage, "session ID already in use"
	case errors.Is(err, ErrRoomElsewhere):
		return protocol.CloseTryAgainLater, "room is moving between servers, try again"
	default:
		return protocol.CloseTryAgainLater, "room unavailable, try again"
	}
}
