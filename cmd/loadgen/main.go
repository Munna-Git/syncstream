// Command loadgen simulates many browsers to measure SyncStream under load.
//
// Each simulated client joins a room, creates one note, then keeps editing it
// and moving its cursor. Every edit carries the time it was sent, so each
// receiver can compute how long the op took to reach it through the server
// ("fan-out latency"). Optional slow clients read very slowly, to show they
// get disconnected without delaying anyone else.
//
// Example:
//
//	go run ./cmd/loadgen -rooms 20 -clients 25 -duration 30s
//	go run ./cmd/loadgen -rooms 1 -clients 200 -slow 10 -duration 30s
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Munna-Git/syncstream/internal/board"
	"github.com/Munna-Git/syncstream/internal/protocol"
)

type options struct {
	url        string
	apiKey     string
	rooms      int
	clients    int // per room
	slow       int // slow clients per room
	slowDelay  time.Duration
	duration   time.Duration
	ramp       time.Duration
	opRate     float64
	cursorRate float64
}

// stats is shared by every simulated client.
type stats struct {
	connected, failed    atomic.Int64
	opsSent, cursorsSent atomic.Int64
	messagesIn           atomic.Int64
	droppedEarly         atomic.Int64 // disconnected by the server before the run ended
	slowEarly            atomic.Int64 // ...of which were slow clients
	mu                   sync.Mutex
	latencies            []time.Duration // fan-out latency samples from normal clients
	closeCodes           map[int]int
}

func (s *stats) addLatency(d time.Duration) {
	s.mu.Lock()
	s.latencies = append(s.latencies, d)
	s.mu.Unlock()
}

func (s *stats) addClose(code int) {
	s.mu.Lock()
	s.closeCodes[code]++
	s.mu.Unlock()
}

func main() {
	var o options
	flag.StringVar(&o.url, "url", "http://localhost:8080", "server base URL")
	flag.StringVar(&o.apiKey, "api-key", "", "value for X-API-Key if the server requires one")
	flag.IntVar(&o.rooms, "rooms", 10, "number of rooms")
	flag.IntVar(&o.clients, "clients", 20, "clients per room (including slow ones)")
	flag.IntVar(&o.slow, "slow", 0, "slow clients per room")
	flag.DurationVar(&o.slowDelay, "slow-delay", 200*time.Millisecond, "how long a slow client waits before reading each message")
	flag.DurationVar(&o.duration, "duration", 30*time.Second, "how long to send after everyone has connected")
	flag.DurationVar(&o.ramp, "ramp", 5*time.Second, "spread connection attempts over this long")
	flag.Float64Var(&o.opRate, "op-rate", 1, "edits per second per client")
	flag.Float64Var(&o.cursorRate, "cursor-rate", 10, "cursor moves per second per client")
	flag.Parse()

	st := &stats{closeCodes: make(map[int]int)}
	total := o.rooms * o.clients
	fmt.Printf("loadgen: %d rooms x %d clients = %d connections (%d slow per room), %v\n",
		o.rooms, o.clients, total, o.slow, o.duration)

	stopAt := time.Now().Add(o.ramp + o.duration)
	var wg sync.WaitGroup
	for r := range o.rooms {
		for c := range o.clients {
			i := r*o.clients + c
			delay := time.Duration(float64(o.ramp) * float64(i) / float64(total))
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(delay)
				runClient(o, st, r, c, c < o.slow, stopAt)
			}()
		}
	}

	// Sample the server while everyone is connected.
	time.Sleep(o.ramp + min(5*time.Second, o.duration/2))
	serverConns, heap, stack, goroutines := scrapeMetrics(o.url)

	wg.Wait()
	report(st, serverConns, heap, stack, goroutines)
}

func runClient(o options, st *stats, room, idx int, slow bool, stopAt time.Time) {
	roomID := fmt.Sprintf("load-%d", room)
	user := fmt.Sprintf("u%d", idx)
	session := fmt.Sprintf("lg-%d-%d-%d", room, idx, time.Now().UnixNano()%1e6)
	if slow {
		user = fmt.Sprintf("slow%d", idx)
	}

	token, err := getToken(o, user, roomID)
	if err != nil {
		st.failed.Add(1)
		return
	}
	wsURL := "ws" + strings.TrimPrefix(o.url, "http") + "/ws?room=" + roomID + "&token=" + token
	dialer := *websocket.DefaultDialer
	if slow {
		// A real slow client (a phone on a bad network) has a small receive
		// window. Shrinking our socket buffer reproduces that; otherwise the
		// operating system would quietly buffer megabytes and hide the slowness.
		dialer.NetDial = func(network, addr string) (net.Conn, error) {
			c, err := net.Dial(network, addr)
			if tc, ok := c.(*net.TCPConn); ok {
				tc.SetReadBuffer(4096)
			}
			return c, err
		}
	}
	conn, _, err := dialer.Dial(wsURL, nil)
	if err != nil {
		st.failed.Add(1)
		return
	}
	defer conn.Close()
	st.connected.Add(1)

	var writeMu sync.Mutex // gorilla allows one writer at a time
	write := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return conn.WriteJSON(v)
	}
	if write(protocol.Inbound{Type: protocol.TypeHello, Session: session}) != nil {
		return
	}

	// Reader: measure latency of other clients' edits.
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			conn.SetReadDeadline(time.Now().Add(time.Until(stopAt) + 10*time.Second))
			_, data, err := conn.ReadMessage()
			if err != nil && time.Now().Before(stopAt) {
				st.droppedEarly.Add(1)
				if slow {
					st.slowEarly.Add(1)
				}
			}
			if err != nil {
				var ce *websocket.CloseError
				if errors.As(err, &ce) && ce.Code != websocket.CloseNormalClosure {
					st.addClose(ce.Code)
				}
				return
			}
			st.messagesIn.Add(1)
			if slow {
				time.Sleep(o.slowDelay)
				continue
			}
			var m protocol.ServerMessage
			// Only healthy-to-healthy latency counts. A slow client's own
			// sends are delayed by its congested connection, not by the server.
			if json.Unmarshal(data, &m) != nil || m.Type != protocol.TypeOp || m.From == session ||
				strings.Contains(m.User, "slow") {
				continue
			}
			if sent, ok := strings.CutPrefix(m.Op.Text, "t:"); ok {
				if ns, err := strconv.ParseInt(sent, 10, 64); err == nil {
					st.addLatency(time.Since(time.Unix(0, ns)))
				}
			}
		}
	}()

	// Writer: one note, then edits and cursor moves at the configured rates.
	noteID := fmt.Sprintf("lg-%d-%d", room, idx)
	clientSeq := uint64(1)
	write(protocol.Inbound{Type: protocol.TypeOp, ClientSeq: clientSeq,
		Op: &board.Op{Kind: board.KindCreate, ID: noteID, X: float64(idx * 10), Y: 100, Color: "blue"}})

	opTick := time.NewTicker(time.Duration(float64(time.Second) / o.opRate))
	curTick := time.NewTicker(time.Duration(float64(time.Second) / o.cursorRate))
	defer opTick.Stop()
	defer curTick.Stop()
	stop := time.NewTimer(time.Until(stopAt))
	defer stop.Stop()

	for {
		select {
		case <-opTick.C:
			clientSeq++
			text := "t:" + strconv.FormatInt(time.Now().UnixNano(), 10)
			if write(protocol.Inbound{Type: protocol.TypeOp, ClientSeq: clientSeq,
				Op: &board.Op{Kind: board.KindEdit, ID: noteID, Text: text}}) != nil {
				return
			}
			st.opsSent.Add(1)
		case <-curTick.C:
			if write(protocol.Inbound{Type: protocol.TypeCursor, X: float64(idx), Y: float64(clientSeq % 500)}) != nil {
				return
			}
			st.cursorsSent.Add(1)
		case <-stop.C:
			writeMu.Lock()
			conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
			writeMu.Unlock()
			select {
			case <-readerDone:
			case <-time.After(2 * time.Second):
			}
			return
		case <-readerDone:
			return // disconnected by the server (for example a slow client)
		}
	}
}

func getToken(o options, user, room string) (string, error) {
	// With an API key the load generator names its users; otherwise they join
	// as guests (guest-u1, guest-slow0, ...).
	body, _ := json.Marshal(map[string]string{"user": user, "name": user, "room": room})
	req, _ := http.NewRequest("POST", o.url+"/api/token", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if o.apiKey != "" {
		req.Header.Set("X-API-Key", o.apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token: HTTP %d", resp.StatusCode)
	}
	var out struct{ Token string }
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out.Token, err
}

// scrapeMetrics reads four numbers from the server's /metrics page.
func scrapeMetrics(base string) (conns, heap, stack, goroutines int64) {
	resp, err := http.Get(base + "/metrics")
	if err != nil {
		return
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	for _, line := range strings.Split(string(data), "\n") {
		name, val, ok := strings.Cut(line, " ")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		n, _ := strconv.ParseInt(val, 10, 64)
		switch name {
		case "syncstream_connections_active":
			conns = n
		case "go_memstats_heap_inuse_bytes":
			heap = n
		case "go_memstats_stack_inuse_bytes":
			stack = n
		case "go_goroutines":
			goroutines = n
		}
	}
	return
}

func report(st *stats, serverConns, heap, stack, goroutines int64) {
	fmt.Println()
	fmt.Printf("connections:  %d ok, %d failed\n", st.connected.Load(), st.failed.Load())
	fmt.Printf("sent:         %d edits, %d cursor moves\n", st.opsSent.Load(), st.cursorsSent.Load())
	fmt.Printf("received:     %d messages\n", st.messagesIn.Load())

	st.mu.Lock()
	defer st.mu.Unlock()
	if n := len(st.latencies); n > 0 {
		sort.Slice(st.latencies, func(i, j int) bool { return st.latencies[i] < st.latencies[j] })
		pct := func(p float64) time.Duration { return st.latencies[min(n-1, int(float64(n)*p))] }
		fmt.Printf("fan-out latency (%d samples): p50 %v  p95 %v  p99 %v  max %v\n",
			n, pct(0.50).Round(time.Microsecond), pct(0.95).Round(time.Microsecond),
			pct(0.99).Round(time.Microsecond), st.latencies[n-1].Round(time.Microsecond))
	}
	fmt.Printf("disconnected early: %d (of them slow clients: %d)\n", st.droppedEarly.Load(), st.slowEarly.Load())
	if len(st.closeCodes) > 0 {
		fmt.Printf("closed by server: %v (4008 = too slow)\n", st.closeCodes)
	}
	if serverConns > 0 {
		fmt.Printf("server while connected: %d connections, %d goroutines, %.1f MB heap + %.1f MB stacks (~%.1f KB heap and %.1f KB stack per connection)\n",
			serverConns, goroutines, float64(heap)/1e6, float64(stack)/1e6,
			float64(heap)/1e3/float64(serverConns), float64(stack)/1e3/float64(serverConns))
	}
	if st.failed.Load() > 0 {
		fmt.Fprintln(os.Stderr, "note: failed connections are often the OS open-file limit; try `ulimit -n 65536`")
	}
}
