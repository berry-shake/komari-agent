package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/komari-monitor/komari-agent/ws"
)

// answerPings replies to pings while answer reports true and keeps reading
// until the connection ends, like a panel whose replies stop arriving.
func answerPings(c *websocket.Conn, answer func() bool) {
	defer c.Close()
	c.SetPingHandler(func(data string) error {
		if !answer() {
			return nil
		}
		return c.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
	})
	for {
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
	}
}

// watchedConnection connects to a panel that answers pings while answer
// reports true, runs the Agent's read loop and pings like its heartbeat.
func watchedConnection(t *testing.T, answer func() bool) (*ws.SafeConn, <-chan struct{}) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err == nil {
			answerPings(c, answer)
		}
	}))
	t.Cleanup(srv.Close)
	conn, err := connectWebSocket("ws" + strings.TrimPrefix(srv.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go handleWebSocketMessages(conn, 1, done)
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(50 * time.Millisecond):
				conn.WriteMessage(websocket.PingMessage, nil)
			}
		}
	}()
	return conn, done
}

func setKeepalive(t *testing.T, heartbeat, timeout time.Duration) func() {
	t.Helper()
	oldHeartbeat, oldTimeout := heartbeatInterval, keepaliveTimeout
	heartbeatInterval, keepaliveTimeout = heartbeat, timeout
	return func() { heartbeatInterval, keepaliveTimeout = oldHeartbeat, oldTimeout }
}

func TestKeepaliveDropsConnectionWhenPongsStop(t *testing.T) {
	restore := setKeepalive(t, heartbeatInterval, 500*time.Millisecond)
	var answering atomic.Bool
	answering.Store(true)
	conn, done := watchedConnection(t, answering.Load)
	defer func() { <-done; restore() }()

	select {
	case <-done:
		t.Fatal("connection dropped while the panel answered pings")
	case <-time.After(time.Second):
	}
	answering.Store(false)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		conn.Close()
		t.Fatal("connection kept after the panel stopped answering")
	}
	// A report write must fail rather than wait for TCP to give up.
	if err := conn.WriteMessage(websocket.TextMessage, []byte("report")); err == nil {
		t.Fatal("dropped connection still accepted writes")
	}
}

func TestKeepaliveIgnoresPanelsThatNeverAnswer(t *testing.T) {
	restore := setKeepalive(t, heartbeatInterval, 500*time.Millisecond)
	conn, done := watchedConnection(t, func() bool { return false })
	defer func() { conn.Close(); <-done; restore() }()

	select {
	case <-done:
		t.Fatal("connection dropped although the panel never answered pings")
	case <-time.After(time.Second):
	}
}

// When the panel stops answering, the Agent reconnects and reports its
// addresses right away, which is what the panel's DDNS waits for.
func TestReconnectsAndReportsWhenPanelStopsAnswering(t *testing.T) {
	// Report collection takes about a second per loop, so pings leave less
	// often than the interval. The timeout outlasts the 1.5s runReconnect
	// watches the second connection, so only the first one can time out.
	restore := setKeepalive(t, 100*time.Millisecond, 2*time.Second)
	defer restore()
	got := runReconnect(t, false, func(c *websocket.Conn) {
		pings := 0 // Only the connection's reading goroutine counts.
		answerPings(c, func() bool { pings++; return pings == 1 })
	})
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("refresh requested on connections %v, want [2]", got)
	}
}
