package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/komari-monitor/komari-agent/dnsresolver"
	"github.com/komari-monitor/komari-agent/monitoring"
	v2 "github.com/komari-monitor/komari-agent/protocol/v2"
	"github.com/komari-monitor/komari-agent/terminal"
	"github.com/komari-monitor/komari-agent/utils"
	"github.com/komari-monitor/komari-agent/ws"
)

var (
	v2AckMu       sync.Mutex
	v2AckEventIDs []string
	v2SeenEvents  = make(map[string]struct{})
)

func EstablishWebSocketConnection() {
	var conn *ws.SafeConn
	defer func() {
		if conn != nil {
			conn.Close()
		}
		resetConnectionProtocolVersion()
	}()
	var err error
	interval := math.Max(1, flags.Interval-1)

	dataTicker := time.NewTicker(time.Duration(interval * float64(time.Second)))
	defer dataTicker.Stop()

	heartbeatTicker := time.NewTicker(heartbeatInterval)
	defer heartbeatTicker.Stop()

	nextProtocol := requestedProtocolVersion()
	activeProtocol := 0
	var readDone <-chan struct{}

	// The caller uploaded basic info just before this. Every later connection
	// replaces a lost one, so report the addresses again right away.
	refreshOnConnect := preConnectUploadFailed.Load()
	connected := func() {
		if refreshOnConnect {
			requestBasicInfoRefresh()
		}
		refreshOnConnect = true
	}

	for {
		select {
		case <-dataTicker.C:
			if conn == nil {
				log.Println("Attempting to connect to WebSocket...")
				retry := 0
				connectProtocol := nextProtocol
				for retry <= flags.MaxRetries {
					if retry > 0 {
						log.Println("Retrying websocket connection, attempt:", retry)
					}
					websocketEndpoint := buildWebSocketEndpoint(connectProtocol)
					conn, err = connectWebSocket(websocketEndpoint)
					if err == nil {
						activeProtocol = connectProtocol
						nextProtocol = connectProtocol
						setConnectionProtocolVersion(activeProtocol)
						log.Printf("WebSocket connected using v%d protocol", activeProtocol)
						done := make(chan struct{})
						readDone = done
						go handleWebSocketMessages(conn, activeProtocol, done)
						connected()
						break
					} else if shouldFallbackToV1(connectProtocol, err) {
						log.Printf("v2 WebSocket endpoint failed (%v), falling back to v1 until this connection is lost", err)
						connectProtocol = 1
						retry = 0
						continue
					} else {
						log.Println("Failed to connect to WebSocket:", err)
					}
					retry++
					time.Sleep(time.Duration(flags.ReconnectInterval) * time.Second)
				}

				if retry > flags.MaxRetries {
					log.Println("Max retries reached.")
					if connectProtocol < 2 {
						return
					}
					conn, err = runPostFallback(buildWebSocketEndpoint(connectProtocol), interval)
					if err != nil {
						if connectProtocol >= 2 && isV2ProtocolFailure(err) {
							log.Printf("v2 POST fallback failed (%v), falling back to v1 until this connection is lost", err)
							nextProtocol = 1
							setConnectionProtocolVersion(1)
							continue
						}
						log.Println("POST fallback stopped:", err)
						return
					}
					log.Println("WebSocket recovered from POST fallback")
					activeProtocol = connectProtocol
					nextProtocol = connectProtocol
					setConnectionProtocolVersion(activeProtocol)
					done := make(chan struct{})
					readDone = done
					go handleWebSocketMessages(conn, activeProtocol, done)
					connected()
				}
			}

			data := monitoring.GenerateReport()
			if activeProtocol >= 2 {
				data = v2.BuildReportPayload(data)
			}
			err = conn.WriteMessage(websocket.TextMessage, data)
			if err != nil {
				log.Println("Failed to send WebSocket message:", err)
				conn.Close()
				conn = nil // Mark connection as dead
				readDone = nil
				resetConnectionProtocolVersion()
				if requestedProtocolVersion() >= 2 {
					nextProtocol = 2
				}
				continue
			}
		case <-heartbeatTicker.C:
			if conn != nil {
				err := conn.WriteMessage(websocket.PingMessage, nil)
				if err != nil {
					log.Println("Failed to send heartbeat:", err)
					conn.Close()
					conn = nil // Mark connection as dead
					readDone = nil
					resetConnectionProtocolVersion()
					if requestedProtocolVersion() >= 2 {
						nextProtocol = 2
					}
				}
			}
		case <-readDone:
			log.Println("WebSocket disconnected")
			if conn != nil {
				conn.Close()
				conn = nil
			}
			readDone = nil
			activeProtocol = 0
			resetConnectionProtocolVersion()
			if requestedProtocolVersion() >= 2 {
				nextProtocol = 2
			}
		}
	}
}

func buildWebSocketEndpoint(protocolVersion int) string {
	path := "/api/clients/report"
	if protocolVersion >= 2 {
		path = "/api/clients/v2/rpc"
	}
	websocketEndpoint := strings.TrimSuffix(flags.Endpoint, "/") + path
	websocketEndpoint = "ws" + strings.TrimPrefix(websocketEndpoint, "http")
	if convertedEndpoint, err := utils.ConvertIDNToASCII(websocketEndpoint); err == nil {
		return convertedEndpoint
	} else {
		log.Printf("Warning: Failed to convert WebSocket IDN to ASCII: %v", err)
	}
	return websocketEndpoint
}

func runPostFallback(websocketEndpoint string, interval float64) (*ws.SafeConn, error) {
	log.Println("Entering v2 POST fallback mode")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pullErr := make(chan error, 1)
	go runV2PullLoop(ctx, pullErr)

	reportTicker := time.NewTicker(time.Duration(interval * float64(time.Second)))
	defer reportTicker.Stop()
	reconnectTicker := time.NewTicker(time.Duration(flags.ReconnectInterval) * time.Second)
	defer reconnectTicker.Stop()

	for {
		select {
		case <-reportTicker.C:
			reportID := fmt.Sprintf("report-%d", time.Now().UnixNano())
			ackIDs := snapshotV2AckEventIDs()
			resp, err := postV2Request(v2.BuildReportRequest(reportID, monitoring.GenerateReport(), ackIDs))
			if err != nil {
				if shouldFallbackToV1(2, err) {
					return nil, err
				}
				log.Println("Failed to POST v2 report:", err)
				continue
			}
			clearV2AckEventIDs(ackIDs)
			processV2ResponseEvents(resp)
		case <-reconnectTicker.C:
			conn, err := connectWebSocket(websocketEndpoint)
			if err == nil {
				return conn, nil
			}
			if shouldFallbackToV1(2, err) {
				return nil, err
			}
			log.Println("POST fallback WebSocket recovery failed:", err)
		case err := <-pullErr:
			return nil, err
		}
	}
}

func runV2PullLoop(ctx context.Context, errCh chan<- error) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		pullID := fmt.Sprintf("pull-%d", time.Now().UnixNano())
		ackIDs := snapshotV2AckEventIDs()
		payload := v2.NewRequest(pullID, v2.MethodAgentPull, map[string]interface{}{
			"capabilities":  []string{"exec", "ping", "message", "event", "terminal"},
			"ack_event_ids": ackIDs,
		})
		resp, err := postV2RequestContext(ctx, payload)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if shouldFallbackToV1(2, err) {
				select {
				case errCh <- err:
				default:
				}
				return
			}
			log.Println("Failed to POST v2 pull:", err)
			time.Sleep(time.Duration(flags.ReconnectInterval) * time.Second)
			continue
		}
		clearV2AckEventIDs(ackIDs)
		processV2ResponseEvents(resp)
	}
}

func postV2Request(payload []byte) (*v2.Response, error) {
	return postV2RequestContext(context.Background(), payload)
}

func postV2RequestContext(ctx context.Context, payload []byte) (*v2.Response, error) {
	endpoint := strings.TrimSuffix(flags.Endpoint, "/") + "/api/clients/v2/rpc"
	body := payload
	compressed := false
	if !flags.DisableCompression {
		if gz, err := gzipBytes(payload); err == nil {
			body = gz
			compressed = true
		}
	}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Client-Token", flags.Token)
	if compressed {
		req.Header.Set("Content-Encoding", "gzip")
	}
	if flags.CFAccessClientID != "" && flags.CFAccessClientSecret != "" {
		req.Header.Set("CF-Access-Client-Id", flags.CFAccessClientID)
		req.Header.Set("CF-Access-Client-Secret", flags.CFAccessClientSecret)
	}
	client := dnsresolver.GetHTTPClient(35 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	bytesBody, err := utils.ReadBounded(resp.Body, utils.MaxMessageBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{StatusCode: resp.StatusCode, Status: resp.Status, Body: string(bytesBody)}
	}
	rpcResp, err := parseV2Response(bytesBody)
	if err != nil {
		return nil, err
	}
	resetV2ProtocolFailures(2)
	return rpcResp, nil
}

func processV2ResponseEvents(resp *v2.Response) {
	if resp == nil || resp.Result == nil {
		return
	}
	var result v2.EventResult
	if err := v2.BindResult(resp.Result, &result); err != nil {
		log.Println("Failed to bind v2 event result:", err)
		return
	}
	for _, event := range result.Events {
		if processV2Event(nil, event.Method, event.Params, event.ID) {
			addV2AckEventID(event.ID)
		}
	}
}

func snapshotV2AckEventIDs() []string {
	v2AckMu.Lock()
	defer v2AckMu.Unlock()
	return append([]string{}, v2AckEventIDs...)
}

func clearV2AckEventIDs(sent []string) {
	if len(sent) == 0 {
		return
	}
	sentSet := make(map[string]struct{}, len(sent))
	for _, id := range sent {
		sentSet[id] = struct{}{}
	}
	v2AckMu.Lock()
	defer v2AckMu.Unlock()
	remaining := v2AckEventIDs[:0]
	for _, id := range v2AckEventIDs {
		if _, ok := sentSet[id]; !ok {
			remaining = append(remaining, id)
		}
	}
	v2AckEventIDs = remaining
}

func addV2AckEventID(id string) {
	if id == "" {
		return
	}
	v2AckMu.Lock()
	defer v2AckMu.Unlock()
	v2AckEventIDs = append(v2AckEventIDs, id)
}

func markV2EventSeen(id string) bool {
	if id == "" {
		return true
	}
	v2AckMu.Lock()
	defer v2AckMu.Unlock()
	if _, ok := v2SeenEvents[id]; ok {
		return false
	}
	v2SeenEvents[id] = struct{}{}
	return true
}

func connectWebSocket(websocketEndpoint string) (*ws.SafeConn, error) {
	dialer := newWSDialer()

	headers := newWSHeaders()

	conn, resp, err := dialer.Dial(websocketEndpoint, headers)
	if err != nil {
		if resp != nil && resp.StatusCode != 101 {
			return nil, &httpStatusError{StatusCode: resp.StatusCode, Status: resp.Status}
		}
		return nil, err
	}

	conn.SetReadLimit(utils.MaxMessageBytes)
	return ws.NewSafeConn(conn), nil
}

var (
	// heartbeatInterval is how often the Agent pings the panel.
	heartbeatInterval = 30 * time.Second
	// keepaliveTimeout bounds how long a connection may stay silent once the
	// panel has answered a ping. Without it, a connection whose packets are
	// silently dropped (for example after a router loses its NAT mapping) is
	// only noticed when TCP gives up, about 15 minutes on Linux, and the
	// panel treats the node as offline, including for DDNS, meanwhile.
	keepaliveTimeout = 90 * time.Second
)

// watchKeepalive starts a read deadline at the first pong and extends it at
// every later one. A panel or proxy that never answers pings keeps the
// previous behaviour. The pong handler runs on the reading goroutine.
func watchKeepalive(conn *websocket.Conn) {
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(keepaliveTimeout))
	})
}

func handleWebSocketMessages(conn *ws.SafeConn, protocolVersion int, done chan<- struct{}) {
	defer close(done)
	raw := conn.GetConn()
	// Closing here also fails a report write stuck on a dead connection, so the
	// connection loop can reconnect. Close may run alongside a writer.
	defer raw.Close()
	watchKeepalive(raw)
	for {
		_, message_raw, err := conn.ReadMessage()
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				log.Printf("No reply from the panel for %s, reconnecting", keepaliveTimeout)
			} else {
				log.Println("WebSocket read error:", err)
			}
			return
		}
		var message struct {
			JSONRPC string      `json:"jsonrpc,omitempty"`
			Method  string      `json:"method,omitempty"`
			Params  interface{} `json:"params,omitempty"`
			Message string      `json:"message"`
			// Terminal
			TerminalId string `json:"request_id,omitempty"`
			// Remote Exec
			ExecCommand string `json:"command,omitempty"`
			ExecTaskID  string `json:"task_id,omitempty"`
			// Ping
			PingTaskID uint   `json:"ping_task_id,omitempty"`
			PingType   string `json:"ping_type,omitempty"`
			PingTarget string `json:"ping_target,omitempty"`
		}
		err = json.Unmarshal(message_raw, &message)
		if err != nil {
			log.Println("Bad ws message:", err)
			continue
		}
		if message.JSONRPC == v2.Version && protocolVersion >= 2 {
			processV2Event(conn, message.Method, message.Params, "")
			continue
		}

		if message.Message == "terminal" || message.TerminalId != "" {
			launchBounded(terminalSlots, func() { establishTerminalConnection(flags.Token, message.TerminalId, flags.Endpoint) })
			continue
		}
		if message.Message == "exec" {
			launchBounded(commandSlots, func() { NewTask(message.ExecTaskID, message.ExecCommand) })
			continue
		}
		if message.Message == "ping" || message.PingTaskID != 0 || message.PingType != "" || message.PingTarget != "" {
			launchBounded(pingSlots, func() { NewPingTask(conn, protocolVersion, message.PingTaskID, message.PingType, message.PingTarget) })
			continue
		}
	}
}

func processV2Event(conn *ws.SafeConn, method string, params interface{}, eventID string) bool {
	if !markV2EventSeen(eventID) {
		return true
	}
	switch method {
	case v2.MethodAgentExec:
		var p struct {
			TaskID  string `json:"task_id"`
			Command string `json:"command"`
		}
		if err := v2.BindParams(params, &p); err == nil {
			launchBounded(commandSlots, func() { NewTask(p.TaskID, p.Command) })
			return true
		} else {
			log.Printf("bad v2 exec params: %v", err)
		}
	case v2.MethodAgentPing:
		var p struct {
			TaskID uint   `json:"ping_task_id"`
			Type   string `json:"ping_type"`
			Target string `json:"ping_target"`
		}
		if err := v2.BindParams(params, &p); err == nil {
			launchBounded(pingSlots, func() { NewPingTask(conn, 2, p.TaskID, p.Type, p.Target) })
			return true
		} else {
			log.Printf("bad v2 ping params: %v", err)
		}
	case v2.MethodAgentTerminal:
		var p struct {
			RequestID string `json:"request_id"`
		}
		if err := v2.BindParams(params, &p); err == nil {
			launchBounded(terminalSlots, func() { establishTerminalConnection(flags.Token, p.RequestID, flags.Endpoint) })
			return true
		} else {
			log.Printf("bad v2 terminal params: %v", err)
		}
	case v2.MethodAgentMessage, v2.MethodAgentEvent:
		log.Printf("received v2 %s: %+v", method, params)
		return true
	default:
		log.Printf("unknown v2 event method %s", method)
	}
	return false
}

// connectWebSocket attempts to establish a WebSocket connection and upload basic info

// establishTerminalConnection 建立终端连接并使用terminal包处理终端操作
func establishTerminalConnection(token, id, endpoint string) {
	endpoint = strings.TrimSuffix(endpoint, "/") + "/api/clients/terminal?id=" + url.QueryEscape(id)
	endpoint = "ws" + strings.TrimPrefix(endpoint, "http")

	// 转换中文域名为 ASCII 兼容编码
	if convertedEndpoint, err := utils.ConvertIDNToASCII(endpoint); err == nil {
		endpoint = convertedEndpoint
	} else {
		log.Printf("Warning: Failed to convert Terminal WebSocket IDN to ASCII: %v", err)
	}

	// 使用与主 WS 相同的拨号策略
	dialer := newWSDialer()

	headers := newWSHeaders()
	headers.Set("X-Client-Token", token)

	conn, _, err := dialer.Dial(endpoint, headers)
	if err != nil {
		log.Println("Failed to establish terminal connection:", err)
		return
	}

	// 启动终端
	conn.SetReadLimit(utils.MaxMessageBytes)
	terminal.StartTerminal(conn)
	if conn != nil {
		conn.Close()
	}
}

// newWSDialer 构造统一的 WebSocket 拨号器（自定义解析、IPv4/IPv6 动态排序、可选 TLS 忽略）
func newWSDialer() *websocket.Dialer {
	d := &websocket.Dialer{
		HandshakeTimeout:  15 * time.Second,
		NetDialContext:    dnsresolver.GetDialContext(15 * time.Second),
		Proxy:             http.ProxyFromEnvironment,
		EnableCompression: !flags.DisableCompression,
	}
	if flags.IgnoreUnsafeCert {
		d.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return d
}

// newWSHeaders 统一构造 WS 请求头（含 Cloudflare Access 头）
func newWSHeaders() http.Header {
	headers := http.Header{}
	headers.Set("X-Client-Token", flags.Token)
	if flags.CFAccessClientID != "" && flags.CFAccessClientSecret != "" {
		headers.Set("CF-Access-Client-Id", flags.CFAccessClientID)
		headers.Set("CF-Access-Client-Secret", flags.CFAccessClientSecret)
	}
	return headers
}
