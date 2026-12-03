package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// The gateway pings every 54s and drops us if no pong within 60s. We use a
	// slightly longer read deadline so a dead connection surfaces on our side.
	readDeadline = 90 * time.Second
	writeTimeout = 10 * time.Second
)

// AuctionConfig is the oracle-agreed auction.OnChainConfig echoed in every state_update.
type AuctionConfig struct {
	AuctionDuration    time.Duration
	MaxWinners         int
	MaxReportsPerBid   int
	MaxBidsPerSender   int
	MaxBidsPerIdentity int
	MaxBidsPerAuction  int
	PricesInterval     time.Duration
	MaxBidLength       int
	MinGasLimit        uint64
	MaxGasLimit        uint64
	BidOverheadGas     uint64
	TxOverheadGas      uint64
	PerReportGas       uint64
	PerBytePayloadGas  uint64
}

// StateUpdate is a decoded state_update notification.
type StateUpdate struct {
	ChainID       string
	AuctionID     [32]byte
	GasPrice      *big.Int
	PriceReports  []*PriceReport
	BadReports    int
	Winners       [][]byte
	AuctionConfig *AuctionConfig
	Raw           []byte
	ReceivedAt    time.Time
}

func (u *StateUpdate) Open() bool { return len(u.Winners) == 0 }

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// SubmitResult is the gateway's answer to one submit_bid.
type SubmitResult struct {
	Accepted bool
	Err      *rpcError
}

// Gateway is a reconnecting client for the SVR auction gateway.
type Gateway struct {
	endpoints []string
	chains    string
	apiKey    string
	onUpdate  func(*StateUpdate)

	mu      sync.Mutex // guards conn writes and conn swap
	conn    *websocket.Conn
	current string

	nextID  atomic.Uint64
	pending sync.Map // id(uint64) -> chan SubmitResult
}

func NewGateway(endpoints []string, chains, apiKey string, onUpdate func(*StateUpdate)) *Gateway {
	return &Gateway{endpoints: endpoints, chains: chains, apiKey: apiKey, onUpdate: onUpdate}
}

func (g *Gateway) url(base string) string {
	if g.chains == "" {
		return base
	}
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return base + sep + "chains=" + g.chains
}

// HandshakeError carries the HTTP status of a refused upgrade.
type HandshakeError struct {
	URL    string
	Status int
	Body   string
	Err    error
}

func (e *HandshakeError) Error() string {
	if e.Status == 0 {
		return fmt.Sprintf("%s: %v", e.URL, e.Err)
	}
	return fmt.Sprintf("%s: HTTP %d %s", e.URL, e.Status, e.Body)
}

// Retryable: 503 (not ready / too many connections) and network errors are
// transient; 400 (unknown chain) and 401/403 (edge access control) are not.
func (e *HandshakeError) Retryable() bool {
	return e.Status == 0 || e.Status == http.StatusServiceUnavailable || e.Status >= 500
}

func (g *Gateway) dial(ctx context.Context, base string) (*websocket.Conn, error) {
	u := g.url(base)
	hdr := http.Header{}
	if g.apiKey != "" {
		hdr.Set("x-api-key", g.apiKey)
	}
	d := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: 15 * time.Second,
		ReadBufferSize:   1 << 20,
		WriteBufferSize:  1 << 16,
	}
	conn, resp, err := d.DialContext(ctx, u, hdr)
	if err != nil {
		he := &HandshakeError{URL: u, Err: err}
		if resp != nil {
			he.Status = resp.StatusCode
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			he.Body = summarizeBody(b)
			resp.Body.Close()
		}
		return nil, he
	}
	return conn, nil
}

func summarizeBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if strings.Contains(s, "Cloudflare") {
		return "(blocked by Cloudflare edge — IP not allowlisted or API key required)"
	}
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

// Probe tries every endpoint once and reports the handshake outcome.
func (g *Gateway) Probe(ctx context.Context) {
	for _, ep := range g.endpoints {
		conn, err := g.dial(ctx, ep)
		if err != nil {
			log.Printf("✗ %v", err)
			continue
		}
		// The gateway first sends "subscribed" per chain, then only live state_updates
		// (no cached snapshot), so wait long enough for the next auction to open.
		log.Printf("✓ %s connected; waiting up to 15s for the first state_update...", g.url(ep))
		_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				log.Printf("  no state_update received: %v", err)
				break
			}
			log.Printf("  message (%d bytes): %.300s", len(data), data)
			if strings.Contains(string(data), `"state_update"`) {
				break
			}
		}
		conn.Close()
	}
}

// Run connects (trying endpoints in order), reads until the connection dies,
// and reconnects with jittered backoff until ctx is cancelled.
func (g *Gateway) Run(ctx context.Context) error {
	backoff := time.Second
	for ctx.Err() == nil {
		conn, ep, err := g.connectAny(ctx)
		if err != nil {
			var fatal *fatalErr
			if errors.As(err, &fatal) {
				return fatal.err
			}
			sleep := backoff + time.Duration(rand.Int64N(int64(backoff)))
			log.Printf("connect failed: %v; retrying in %s", err, sleep.Round(time.Millisecond))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(sleep):
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		log.Printf("connected to %s", g.url(ep))
		g.mu.Lock()
		g.conn, g.current = conn, ep
		g.mu.Unlock()

		err = g.readLoop(ctx, conn)

		g.mu.Lock()
		g.conn = nil
		g.mu.Unlock()
		conn.Close()
		g.failPending()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("connection lost: %v; reconnecting", err)
	}
	return ctx.Err()
}

type fatalErr struct{ err error }

func (f *fatalErr) Error() string { return f.err.Error() }

// connectAny tries each endpoint in order. If every endpoint failed with a
// non-retryable status, it returns a fatalErr so Run stops.
func (g *Gateway) connectAny(ctx context.Context) (*websocket.Conn, string, error) {
	var errs []error
	allFatal := true
	for _, ep := range g.endpoints {
		conn, err := g.dial(ctx, ep)
		if err == nil {
			return conn, ep, nil
		}
		log.Printf("  endpoint failed: %v", err)
		errs = append(errs, err)
		var he *HandshakeError
		if !errors.As(err, &he) || he.Retryable() {
			allFatal = false
		}
	}
	err := errors.Join(errs...)
	if allFatal {
		return nil, "", &fatalErr{fmt.Errorf("all gateway endpoints refused the connection (not retryable):\n%w", err)}
	}
	return nil, "", err
}

func (g *Gateway) readLoop(ctx context.Context, conn *websocket.Conn) error {
	_ = conn.SetReadDeadline(time.Now().Add(readDeadline))
	// Answer the gateway's pings (default behaviour) and extend our own deadline.
	conn.SetPingHandler(func(appData string) error {
		_ = conn.SetReadDeadline(time.Now().Add(readDeadline))
		err := conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(writeTimeout))
		if errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		return err
	})
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			conn.Close()
		case <-done:
		}
	}()
	for {
		typ, data, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		_ = conn.SetReadDeadline(time.Now().Add(readDeadline))
		if typ != websocket.TextMessage {
			continue
		}
		g.dispatch(data)
	}
}

// dispatch routes on structure: error → result → notification.
func (g *Gateway) dispatch(data []byte) {
	var msg rpcMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		log.Printf("invalid JSON from gateway: %v", err)
		return
	}
	switch {
	case msg.Error != nil:
		g.resolve(msg.ID, SubmitResult{Err: msg.Error})
	case len(msg.Result) > 0:
		var r struct {
			Accepted bool `json:"accepted"`
		}
		_ = json.Unmarshal(msg.Result, &r)
		g.resolve(msg.ID, SubmitResult{Accepted: r.Accepted})
	case msg.Method == "state_update":
		su, err := decodeStateUpdate(msg.Params)
		if err != nil {
			log.Printf("invalid state_update: %v", err)
			return
		}
		su.Raw = data
		if g.onUpdate != nil {
			g.onUpdate(su) // must not block
		}
	case msg.Method == "subscribed":
		// Sent once per requested chain right after connect. The gateway does not replay a
		// cached state_update: the next state_update is live.
		var p struct {
			ChainID string `json:"chain_id"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		log.Printf("subscribed to chain %s; waiting for the next live state_update", p.ChainID)
	case msg.Method != "":
		log.Printf("ignoring unknown notification %q", msg.Method)
	}
}

func (g *Gateway) resolve(rawID json.RawMessage, res SubmitResult) {
	var id uint64
	if err := json.Unmarshal(rawID, &id); err != nil {
		if res.Err != nil {
			log.Printf("gateway error without matching id (id=%s): %d %s", rawID, res.Err.Code, res.Err.Message)
		}
		return
	}
	if ch, ok := g.pending.LoadAndDelete(id); ok {
		ch.(chan SubmitResult) <- res
	}
}

func (g *Gateway) failPending() {
	g.pending.Range(func(k, _ any) bool {
		if v, ok := g.pending.LoadAndDelete(k); ok {
			v.(chan SubmitResult) <- SubmitResult{Err: &rpcError{Code: 0, Message: "connection closed before ack"}}
		}
		return true
	})
}

// SubmitBid sends submit_bid with a unique id and waits for the ack.
func (g *Gateway) SubmitBid(ctx context.Context, chainID string, raw []byte) (uint64, SubmitResult, error) {
	id := g.nextID.Add(1)
	req, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "submit_bid",
		"params": map[string]string{
			"chain_id": chainID,
			"raw_bid":  base64.StdEncoding.EncodeToString(raw),
		},
	})
	if err != nil {
		return id, SubmitResult{}, err
	}
	ch := make(chan SubmitResult, 1)
	g.pending.Store(id, ch)

	g.mu.Lock()
	conn := g.conn
	if conn == nil {
		g.mu.Unlock()
		g.pending.Delete(id)
		return id, SubmitResult{}, fmt.Errorf("not connected")
	}
	_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	err = conn.WriteMessage(websocket.TextMessage, req)
	g.mu.Unlock()
	if err != nil {
		g.pending.Delete(id)
		return id, SubmitResult{}, fmt.Errorf("write: %w", err)
	}

	select {
	case res := <-ch:
		return id, res, nil
	case <-time.After(15 * time.Second):
		g.pending.Delete(id)
		return id, SubmitResult{}, fmt.Errorf("timed out waiting for ack")
	case <-ctx.Done():
		g.pending.Delete(id)
		return id, SubmitResult{}, ctx.Err()
	}
}

func decodeStateUpdate(params json.RawMessage) (*StateUpdate, error) {
	var p struct {
		ChainID       json.RawMessage `json:"chain_id"`
		AuctionID     []byte          `json:"auction_id"`
		GasPrice      string          `json:"gas_price"`
		PriceReports  [][]byte        `json:"price_reports"`
		Winners       [][]byte        `json:"winners"`
		AuctionConfig *AuctionConfig  `json:"auction_config"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	su := &StateUpdate{
		ChainID:       strings.Trim(string(p.ChainID), `"`),
		Winners:       p.Winners,
		AuctionConfig: p.AuctionConfig,
		ReceivedAt:    time.Now(),
	}
	if len(p.AuctionID) != 32 {
		return nil, fmt.Errorf("auction_id has %d bytes, want 32", len(p.AuctionID))
	}
	copy(su.AuctionID[:], p.AuctionID)
	gp, ok := new(big.Int).SetString(p.GasPrice, 10)
	if !ok {
		return nil, fmt.Errorf("invalid gas_price %q", p.GasPrice)
	}
	su.GasPrice = gp
	for _, raw := range p.PriceReports {
		r, err := DecodePriceReport(raw)
		if err != nil {
			su.BadReports++
			continue
		}
		su.PriceReports = append(su.PriceReports, r)
	}
	return su, nil
}
