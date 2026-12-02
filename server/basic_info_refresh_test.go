package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func drainBasicInfoRefresh() {
	for {
		select {
		case <-basicInfoRefresh:
		default:
			return
		}
	}
}

func TestBasicInfoRefreshRequestsMerge(t *testing.T) {
	drainBasicInfoRefresh()
	t.Cleanup(drainBasicInfoRefresh)
	requestBasicInfoRefresh()
	requestBasicInfoRefresh()
	if len(basicInfoRefresh) != 1 {
		t.Fatalf("pending refresh requests = %d, want 1", len(basicInfoRefresh))
	}

	tick := make(chan time.Time)
	refresh := make(chan struct{}, 1)
	uploads := make(chan struct{}, 4)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		uploadBasicInfoWhen(tick, refresh, func() error {
			uploads <- struct{}{}
			return errors.New("offline")
		})
	}()
	wait := func(what string) {
		t.Helper()
		select {
		case <-uploads:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not upload basic info", what)
		}
	}
	refresh <- struct{}{}
	wait("refresh request")
	tick <- time.Now()
	wait("interval tick")
	// A failed upload must not stop later requests.
	refresh <- struct{}{}
	wait("refresh after a failed upload")
	close(refresh)
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("uploader did not stop")
	}
}

func TestUpdateBasicInfoRecordsWhetherItReachedThePanel(t *testing.T) {
	preserveProtocolFallbackState(t)
	old := *flags
	oldFailed := preConnectUploadFailed.Load()
	t.Cleanup(func() {
		*flags = old
		preConnectUploadFailed.Store(oldFailed)
	})
	var status atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
	}))
	defer srv.Close()
	flags.Endpoint = srv.URL
	flags.ProtocolVersion = 1
	resetConnectionProtocolVersion()
	// Fixed addresses keep the test away from public IP lookup services.
	flags.CustomIpv4 = "192.0.2.10"
	flags.CustomIpv6 = "2001:db8::10"

	status.Store(http.StatusServiceUnavailable)
	UpdateBasicInfo()
	if !preConnectUploadFailed.Load() {
		t.Fatal("failed upload not recorded")
	}
	status.Store(http.StatusOK)
	UpdateBasicInfo()
	if preConnectUploadFailed.Load() {
		t.Fatal("successful upload still recorded as failed")
	}
}

// The panel sees the Agent's new public IP only through basic info, so a
// reconnect, which is when a dynamic IP usually changes, must report it.
func TestReconnectRequestsBasicInfoRefresh(t *testing.T) {
	for _, tc := range []struct {
		name       string
		uploadFail bool
		want       []int64
	}{
		{"after startup upload", false, []int64{2}},
		{"after failed startup upload", true, []int64{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runReconnect(t, tc.uploadFail, func(c *websocket.Conn) { c.Close() })
			if len(got) != len(tc.want) {
				t.Fatalf("refresh requested on connections %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("refresh requested on connections %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// runReconnect lets the Agent connect, hands the first connection to first,
// which must end it, and returns the connection count seen at each basic info
// refresh request. Later connections stay open until the test ends.
func runReconnect(t *testing.T, uploadFailed bool, first func(*websocket.Conn)) []int64 {
	t.Helper()
	preserveProtocolFallbackState(t)
	old := *flags
	oldFailed := preConnectUploadFailed.Load()
	drainBasicInfoRefresh()

	var conns atomic.Int64
	var mu sync.Mutex
	var open []*websocket.Conn
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := conns.Add(1)
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		if n == 1 {
			first(c)
			return
		}
		mu.Lock()
		open = append(open, c)
		mu.Unlock()
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	flags.Endpoint = srv.URL
	flags.Token = "reconnect-test"
	flags.ProtocolVersion = 1
	resetConnectionProtocolVersion()
	flags.Interval = 1
	flags.MaxRetries = 0
	flags.ReconnectInterval = 0
	preConnectUploadFailed.Store(uploadFailed)

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		EstablishWebSocketConnection()
	}()
	// Restore shared state only after the connection loop has returned.
	defer func() {
		*flags = old
		preConnectUploadFailed.Store(oldFailed)
		drainBasicInfoRefresh()
	}()

	var requests []int64
	settled := time.Time{}
	deadline := time.After(30 * time.Second)
	for settled.IsZero() || time.Now().Before(settled) {
		select {
		case <-basicInfoRefresh:
			requests = append(requests, conns.Load())
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			t.Fatalf("Agent did not reconnect; connections=%d, refresh requests=%v", conns.Load(), requests)
		}
		if settled.IsZero() && conns.Load() >= 2 {
			// The second connection stays open; allow its request to arrive.
			settled = time.Now().Add(1500 * time.Millisecond)
		}
	}

	mu.Lock()
	for _, c := range open {
		c.Close()
	}
	mu.Unlock()
	srv.Close()
	select {
	case <-finished:
	case <-time.After(15 * time.Second):
		t.Fatal("connection loop did not stop after the server closed")
	}
	return requests
}
