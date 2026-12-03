// svr-bot is a searcher client for the Chainlink SVR 2.0 gateway.
//
// It replaces the Atlas-based test-bot: instead of subscribing to Atlas
// userOperations and submitting EIP-712 SolverOperations, it listens for
// gateway `state_update` notifications (Data Streams v3 price reports) and
// submits ABI-encoded, EIP-191-signed bids via `submit_bid`.
package main

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"math/big"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/joho/godotenv"
)

const (
	stageGateway = "wss://svr.cldev.cloud/ws" // staging
	prodGateway  = "wss://svr.chain.link/ws"  // mainnet (Arbitrum 42161)

	arbChainID   = "42161"
	arbPublicRPC = "https://arb1.arbitrum.io/rpc"
	// AuctionEntrypoint on Arbitrum mainnet. It calls the bid target through
	// svrSearcherCall(bidSender, payload).
	arbEntrypoint = "0x4112959A89927e6a8C47da5306B159D70ea01c50"
)

// 0x0001 is the svrPathId registered on the mainnets. SVR_PATH_ID overrides it.
var defaultSvrPathCandidates = [][2]byte{{0x00, 0x01}}

type Config struct {
	ChainID          string
	Endpoints        []string
	APIKey           string
	RPCURL           string
	Entrypoint       common.Address
	SearcherContract common.Address
	PrivKey          *ecdsa.PrivateKey
	Sender           common.Address
	SvrPaths         [][2]byte
}

func loadConfig(needKey bool) *Config {
	_ = godotenv.Load()
	c := &Config{
		ChainID: envOr("CHAIN_ID", arbChainID),
		APIKey:  os.Getenv("GATEWAY_API_KEY"),
		RPCURL:  envOr("RPC_URL", arbPublicRPC),
	}
	if u := os.Getenv("GATEWAY_URL"); u != "" {
		c.Endpoints = strings.Split(u, ",")
	} else {
		switch strings.ToLower(envOr("SVR_ENV", "auto")) {
		case "stage":
			c.Endpoints = []string{stageGateway}
		case "prod":
			c.Endpoints = []string{prodGateway}
		default: // auto: prod first
			c.Endpoints = []string{prodGateway, stageGateway}
		}
	}
	if s := os.Getenv("AUCTION_ENTRYPOINT"); s != "" {
		c.Entrypoint = mustAddr("AUCTION_ENTRYPOINT", s)
	} else {
		if c.ChainID == arbChainID {
			c.Entrypoint = common.HexToAddress(arbEntrypoint)
		}
	}
	if s := os.Getenv("SEARCHER_CONTRACT"); s != "" {
		c.SearcherContract = mustAddr("SEARCHER_CONTRACT", s)
	}
	if s := os.Getenv("PRIVATE_KEY"); s != "" {
		k, err := crypto.HexToECDSA(strings.TrimPrefix(s, "0x"))
		if err != nil {
			log.Fatalf("PRIVATE_KEY: %v", err)
		}
		c.PrivKey, c.Sender = k, crypto.PubkeyToAddress(k.PublicKey)
	} else if needKey {
		log.Fatal("PRIVATE_KEY is required for this command (see .env.example)")
	}
	c.SvrPaths = defaultSvrPathCandidates
	if s := os.Getenv("SVR_PATH_ID"); s != "" && s != "auto" {
		c.SvrPaths = [][2]byte{parseSvrPath(s)}
	}
	return c
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func mustAddr(name, s string) common.Address {
	if !common.IsHexAddress(s) {
		log.Fatalf("%s: invalid address %q", name, s)
	}
	return common.HexToAddress(s)
}

func parseSvrPath(s string) [2]byte {
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil || len(b) != 2 {
		log.Fatalf("SVR_PATH_ID must be 2 bytes hex like 0x0001, got %q", s)
	}
	return [2]byte{b[0], b[1]}
}

func mustBig(s string) *big.Int {
	v, ok := new(big.Int).SetString(s, 10)
	if !ok || v.Sign() < 0 {
		log.Fatalf("invalid wei amount %q", s)
	}
	return v
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	cmd, args := "monitor", []string{}
	if len(os.Args) > 1 {
		cmd, args = os.Args[1], os.Args[2:]
	}
	switch cmd {
	case "probe":
		cfg := loadConfig(false)
		NewGateway(cfg.Endpoints, cfg.ChainID, cfg.APIKey, nil).Probe(ctx)
	case "monitor":
		runMonitor(ctx, args)
	case "bid":
		runBid(ctx, args)
	case "svr-paths":
		cfg := loadConfig(false)
		chain := mustChain(ctx, cfg)
		printSvrPaths(ctx, chain, cfg.SvrPaths)
	case "escrow":
		cfg := loadConfig(true)
		printEscrow(ctx, mustChain(ctx, cfg), cfg.Sender)
	case "deposit":
		cfg := loadConfig(true)
		need(args, 1, "deposit <wei>")
		chain := mustChain(ctx, cfg)
		check(chain.Deposit(ctx, cfg.PrivKey, mustBig(args[0])))
		printEscrow(ctx, chain, cfg.Sender)
	case "withdraw-request":
		cfg := loadConfig(true)
		need(args, 1, "withdraw-request <wei>")
		chain := mustChain(ctx, cfg)
		check(chain.RequestWithdrawal(ctx, cfg.PrivKey, mustBig(args[0])))
		printEscrow(ctx, chain, cfg.Sender)
	case "withdraw":
		cfg := loadConfig(true)
		chain := mustChain(ctx, cfg)
		check(chain.Withdraw(ctx, cfg.PrivKey))
		printEscrow(ctx, chain, cfg.Sender)
	case "deploy-searcher":
		cfg := loadConfig(true)
		need(args, 1, "deploy-searcher <fund-wei>")
		chain := mustChain(ctx, cfg) // ENTRYPOINT is a constructor argument
		addr, err := chain.DeploySearcher(ctx, cfg.PrivKey, mustBig(args[0]))
		check(err)
		log.Printf("SearcherContract deployed at %s (owner %s, entrypoint %s) — set SEARCHER_CONTRACT=%s in .env",
			addr.Hex(), cfg.Sender.Hex(), chain.entrypoint.Hex(), addr.Hex())
	case "searcher-state":
		cfg := loadConfig(false)
		chain := mustChain(ctx, cfg)
		printSearcherState(ctx, chain, mustSearcher(cfg))
	case "searcher-withdraw":
		cfg := loadConfig(true)
		amount := big.NewInt(0)
		if len(args) > 0 {
			amount = mustBig(args[0])
		}
		chain := mustChain(ctx, cfg)
		addr := mustSearcher(cfg)
		check(chain.SearcherWithdraw(ctx, cfg.PrivKey, addr, amount))
		printSearcherState(ctx, chain, addr)
	case "help", "-h", "--help":
		printUsage()
	default:
		printUsage()
		os.Exit(2)
	}
}

func printUsage() {
	fmt.Print(`svr-bot — Chainlink SVR 2.0 searcher client

Usage: go run . <command> [flags]

  probe                       Try each gateway endpoint and report the handshake result
  monitor [--full] [--duration 90s]
                              Print state_update notifications (default command)
  bid [flags]                 Bid on open auctions and track acks / wins / executions
      --value <wei>           estimatedValue (and amount the searcher contract pays back), default 1
      --gas-limit <n>         gas forwarded to the searcher contract, default 500000 (clamped to config)
      --reports <n>           price reports per bid, default 1 (capped by MaxReportsPerBid)
      --feeds <ids>           only use reports for these comma-separated feed IDs
      --max-bids <n>          stop after submitting n bids (0 = unlimited), default 0
      --no-simulate           skip eth_call simulateAuction before submitting
      --dry-run               build, sign and simulate only; never submit (no key/escrow/contract needed)
  svr-paths                   Show on-chain SvrPathConfig for the svrPathId
  escrow                      Show escrow status of the signing EOA
  deposit <wei>               Deposit native token into AuctionEscrow
  withdraw-request <wei>      Request an escrow withdrawal (lock period applies)
  withdraw                    Complete a pending withdrawal after the lock
  deploy-searcher <fund-wei>  Deploy the sample SearcherContract, funded with <fund-wei>
  searcher-state              Show SearcherContract owner, balance, testCount, lastAuctionTag, lastBidSender
  searcher-withdraw [wei]     Owner withdraws from SearcherContract (no amount / 0 = everything)

Configuration is read from the environment / .env (see .env.example).
`)
}

func need(args []string, n int, usage string) {
	if len(args) < n {
		log.Fatalf("usage: %s", usage)
	}
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func mustChain(ctx context.Context, cfg *Config) *Chain {
	if cfg.Entrypoint == (common.Address{}) {
		log.Fatal("AUCTION_ENTRYPOINT is required for this command")
	}
	chain, err := NewChain(ctx, cfg.RPCURL, cfg.Entrypoint)
	check(err)
	if chain.chainID.String() != cfg.ChainID {
		log.Fatalf("RPC_URL is chain %s but CHAIN_ID is %s", chain.chainID, cfg.ChainID)
	}
	return chain
}

func printEscrow(ctx context.Context, chain *Chain, who common.Address) {
	st, err := chain.EscrowStatus(ctx, who)
	check(err)
	log.Printf("escrow %s for %s: total=%s effective=%s withdrawalRequested=%s withdrawalTimestamp=%s",
		chain.escrow.Hex(), who.Hex(), formatUnits(st.Total, 18), formatUnits(st.Effective, 18),
		formatUnits(st.WithdrawalRequested, 18), st.WithdrawalTimestamp)
}

func mustSearcher(cfg *Config) common.Address {
	if cfg.SearcherContract == (common.Address{}) {
		log.Fatal("SEARCHER_CONTRACT is required (deploy one with: go run . deploy-searcher <fund-wei>)")
	}
	return cfg.SearcherContract
}

func printSearcherState(ctx context.Context, chain *Chain, addr common.Address) {
	st, err := chain.SearcherState(ctx, addr)
	check(err)
	log.Printf("SearcherContract %s: owner=%s entrypoint=%s balance=%s %s", addr.Hex(), st.Owner.Hex(), st.Entrypoint.Hex(), formatUnits(st.Balance, 18), chain.symbol())
	log.Printf("  testCount=%s lastAuctionTag=0x%064x lastBidSender=%s lastTestTimestamp=%s", st.TestCount, st.LastAuctionTag, st.LastBidSender.Hex(), st.LastTestTimestamp)
	if st.Entrypoint != chain.entrypoint {
		log.Printf("  WARNING: contract ENTRYPOINT differs from AUCTION_ENTRYPOINT %s; bids to it will revert", chain.entrypoint.Hex())
	}
}

func printSvrPaths(ctx context.Context, chain *Chain, paths [][2]byte) {
	for _, p := range paths {
		c, err := chain.SvrPathConfig(ctx, p)
		if err != nil {
			log.Printf("svrPathId 0x%x: %v", p, err)
			continue
		}
		log.Printf("svrPathId 0x%x: registered=%v payout=%s fee=%d‰ tolerance=%d‰",
			p, c.Registered(), c.PayoutAddress.Hex(), c.FeePermille, c.TolerancePermille)
	}
}

// ---------------------------------------------------------------------------
// monitor
// ---------------------------------------------------------------------------

func runMonitor(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("monitor", flag.ExitOnError)
	full := fs.Bool("full", false, "also print the raw notification JSON")
	duration := fs.Duration("duration", 0, "exit after this long (e.g. 90s); 0 = run until interrupted")
	_ = fs.Parse(args)
	if *duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *duration)
		defer cancel()
	}
	cfg := loadConfig(false)
	log.Printf("=== svr-bot monitor: chain=%s endpoints=%v ===", cfg.ChainID, cfg.Endpoints)

	var lastCfg string
	gw := NewGateway(cfg.Endpoints, cfg.ChainID, cfg.APIKey, func(u *StateUpdate) {
		logUpdate(u, &lastCfg)
		if *full {
			fmt.Println(string(u.Raw))
		}
	})
	if err := gw.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

func logUpdate(u *StateUpdate, lastCfg *string) {
	status := "OPEN"
	if !u.Open() {
		status = fmt.Sprintf("CLOSED (%d winners)", len(u.Winners))
	}
	log.Printf("state_update chain=%s auction=0x%x %s gasPrice=%s reports=%d undecodable=%d",
		u.ChainID, u.AuctionID[:5], status, u.GasPrice, len(u.PriceReports), u.BadReports)
	if u.AuctionConfig != nil {
		if s := fmt.Sprintf("%+v", *u.AuctionConfig); s != *lastCfg {
			*lastCfg = s
			log.Printf("  auction_config: %s", s)
		}
	}
	for i, r := range u.PriceReports {
		log.Printf("  report[%d] %s", i, r)
	}
	for i, w := range u.Winners {
		b, err := UnmarshalBid(w)
		if err != nil {
			log.Printf("  winner[%d] undecodable: %v", i, err)
			continue
		}
		id := BidID(w)
		log.Printf("  winner[%d] bidId=0x%x sender=%s to=%s estimatedValue=%s svrPathId=0x%x reports=%d",
			i, id[:5], b.Sender.Hex(), b.To.Hex(), b.EstimatedValue, b.SvrPathID, len(b.ReportIDs))
	}
}

// ---------------------------------------------------------------------------
// bid
// ---------------------------------------------------------------------------

type bidOpts struct {
	value      *big.Int
	gasLimit   uint64
	nReports   int
	feeds      map[string]bool
	maxBids    int
	noSimulate bool
	dryRun     bool
}

type myBid struct {
	auction   [32]byte
	svrPathID [2]byte
	sentAt    time.Time
}

// execTracker tracks auctions the gateway said we won until WatchExecutions
// sees their AuctionExecuted event (or they expire).
type execTracker struct {
	mu      sync.Mutex
	pending map[[32]byte]time.Time
}

func newExecTracker() *execTracker { return &execTracker{pending: map[[32]byte]time.Time{}} }

func (t *execTracker) add(auctionID [32]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pending[auctionID] = time.Now()
}

// resolve drops auctionID from the pending set, returning whether it was there.
func (t *execTracker) resolve(auctionID [32]byte) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.pending[auctionID]; !ok {
		return false
	}
	delete(t.pending, auctionID)
	return true
}

// expire drops and returns entries older than d.
func (t *execTracker) expire(d time.Duration) [][32]byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out [][32]byte
	for id, at := range t.pending {
		if time.Since(at) > d {
			delete(t.pending, id)
			out = append(out, id)
		}
	}
	return out
}

func runBid(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("bid", flag.ExitOnError)
	value := fs.String("value", "1", "estimatedValue in wei")
	gasLimit := fs.Uint64("gas-limit", 500_000, "gas forwarded to the searcher contract")
	nReports := fs.Int("reports", 1, "price reports per bid")
	feeds := fs.String("feeds", "", "comma-separated feed IDs to restrict reports to")
	maxBids := fs.Int("max-bids", 0, "stop after n bids (0 = unlimited)")
	noSim := fs.Bool("no-simulate", false, "skip simulateAuction eth_call")
	dryRun := fs.Bool("dry-run", false, "build, sign and simulate bids but never submit them (no funds needed)")
	_ = fs.Parse(args)

	cfg := loadConfig(!*dryRun)
	chain := mustChain(ctx, cfg)
	opts := bidOpts{value: mustBig(*value), gasLimit: *gasLimit, nReports: max(*nReports, 1), maxBids: *maxBids, noSimulate: *noSim, dryRun: *dryRun}
	if *dryRun {
		if *noSim {
			log.Fatal("--dry-run with --no-simulate would check nothing on-chain")
		}
		if opts.maxBids == 0 {
			opts.maxBids = 3
		}
		if cfg.PrivKey == nil {
			k, err := crypto.GenerateKey()
			check(err)
			cfg.PrivKey, cfg.Sender = k, crypto.PubkeyToAddress(k.PublicKey)
			log.Printf("DRY RUN: PRIVATE_KEY not set, signing with a throwaway key")
		}
		if cfg.SearcherContract == (common.Address{}) {
			// Fund the virtual contract generously so payment never limits the simulation.
			bal := new(big.Int).Mul(opts.value, big.NewInt(1000))
			bal.Add(bal, big.NewInt(1e18))
			addr, err := chain.AddVirtualSearcher(ctx, cfg.Sender, bal)
			check(err)
			cfg.SearcherContract = addr
			log.Printf("DRY RUN: SEARCHER_CONTRACT not set, simulating the sample SearcherContract at %s via state override", addr.Hex())
		}
	}
	if cfg.SearcherContract == (common.Address{}) {
		log.Fatal("SEARCHER_CONTRACT is required (deploy one with: go run . deploy-searcher <fund-wei>, or use --dry-run)")
	}
	if *feeds != "" {
		opts.feeds = map[string]bool{}
		for _, f := range strings.Split(*feeds, ",") {
			opts.feeds[strings.ToLower(strings.TrimSpace(f))] = true
		}
	}

	log.Printf("=== svr-bot bid: chain=%s endpoints=%v ===", cfg.ChainID, cfg.Endpoints)
	log.Printf("sender (signing EOA, pays escrow) : %s", cfg.Sender.Hex())
	log.Printf("to (searcher contract)            : %s", cfg.SearcherContract.Hex())
	log.Printf("entrypoint / escrow               : %s / %s", chain.entrypoint.Hex(), chain.escrow.Hex())
	printSvrPaths(ctx, chain, cfg.SvrPaths)
	printEscrow(ctx, chain, cfg.Sender)
	if ov, ok := chain.overrides[cfg.SearcherContract]; ok {
		log.Printf("searcher contract balance          : %s (virtual, state override)", formatUnits(ov.Balance.ToInt(), 18))
	} else if bal, err := chain.cli.BalanceAt(ctx, cfg.SearcherContract, nil); err == nil {
		log.Printf("searcher contract balance          : %s (must cover estimatedValue per win)", formatUnits(bal, 18))
	}

	tracker := newExecTracker()
	if !opts.dryRun {
		head, err := chain.cli.BlockNumber(ctx)
		check(err)
		go chain.WatchExecutions(ctx, cfg.Sender, head, tracker)
	}

	var (
		mu       sync.Mutex
		mine     = map[[32]byte]myBid{} // bidID -> bid
		bidOn    = map[[32]byte]bool{}  // auctions we already bid on
		lastCfg  string
		sent     int
		updates  = make(chan *StateUpdate, 64)
		finished = make(chan struct{})
	)

	gw := NewGateway(cfg.Endpoints, cfg.ChainID, cfg.APIKey, func(u *StateUpdate) {
		logUpdate(u, &lastCfg)
		if !u.Open() {
			mu.Lock()
			matchWinners(u, mine, tracker)
			mu.Unlock()
			return
		}
		select { // hand off; never block the read loop
		case updates <- u:
		default:
			log.Printf("bid worker busy, dropping update for auction 0x%x", u.AuctionID[:5])
		}
	})

	go func() {
		for u := range updates {
			mu.Lock()
			done := bidOn[u.AuctionID]
			mu.Unlock()
			if done {
				continue
			}
			raw, b, err := buildAndCheckBid(ctx, cfg, chain, u, opts)
			if err != nil {
				log.Printf("❌ auction 0x%x: %v", u.AuctionID[:5], err)
				continue
			}
			id := BidID(raw)
			mu.Lock()
			bidOn[u.AuctionID] = true
			mine[id] = myBid{auction: u.AuctionID, svrPathID: b.SvrPathID, sentAt: time.Now()}
			mu.Unlock()

			if opts.dryRun {
				sent++
				log.Printf("🧪 DRY RUN bid %d/%d: bidId=0x%x auction=0x%x svrPathId=0x%x size=%dB built+simulated in %s (NOT submitted)",
					sent, opts.maxBids, id[:5], u.AuctionID[:5], b.SvrPathID, len(raw), time.Since(u.ReceivedAt).Round(time.Millisecond))
				if sent >= opts.maxBids {
					log.Printf("DRY RUN finished: %d bid(s) passed simulation, none submitted", sent)
					close(finished)
					return
				}
				continue
			}

			reqID, res, err := gw.SubmitBid(ctx, cfg.ChainID, raw)
			switch {
			case err != nil:
				log.Printf("❌ submit_bid id=%d bidId=0x%x: %v", reqID, id[:5], err)
			case res.Err != nil:
				log.Printf("❌ submit_bid id=%d bidId=0x%x rejected: code=%d %s%s", reqID, id[:5], res.Err.Code, res.Err.Message, rejectHint(res.Err.Message))
			default:
				log.Printf("✅ submit_bid id=%d bidId=0x%x accepted=%v (auction=0x%x svrPathId=0x%x estimatedValue=%s, %s after update)",
					reqID, id[:5], res.Accepted, u.AuctionID[:5], b.SvrPathID, b.EstimatedValue, time.Since(u.ReceivedAt).Round(time.Millisecond))
			}
			sent++
			if opts.maxBids > 0 && sent >= opts.maxBids {
				log.Printf("reached --max-bids=%d; waiting 60s for results, then exiting", opts.maxBids)
				time.AfterFunc(60*time.Second, func() { close(finished) })
				return
			}
		}
	}()

	runCtx, stop := context.WithCancel(ctx)
	go func() {
		select {
		case <-finished:
			stop()
		case <-runCtx.Done():
		}
	}()
	if err := gw.Run(runCtx); err != nil && runCtx.Err() == nil {
		log.Fatal(err)
	}
}

// buildAndCheckBid selects reports, builds a signed bid for each candidate
// svrPathId, and returns the first one that passes simulation.
func buildAndCheckBid(ctx context.Context, cfg *Config, chain *Chain, u *StateUpdate, o bidOpts) ([]byte, *Bid, error) {
	if u.ChainID != cfg.ChainID {
		return nil, nil, fmt.Errorf("update is for chain %s, not %s", u.ChainID, cfg.ChainID)
	}
	limit := o.nReports
	if u.AuctionConfig != nil && u.AuctionConfig.MaxReportsPerBid > 0 {
		limit = min(limit, u.AuctionConfig.MaxReportsPerBid)
	}
	picked := selectReports(u.PriceReports, o.feeds, limit)
	if len(picked) == 0 {
		return nil, nil, fmt.Errorf("no usable price reports in update")
	}
	ids := make([][32]byte, len(picked))
	for i, r := range picked {
		ids[i] = r.ID
	}

	gasLimit := new(big.Int).SetUint64(o.gasLimit)
	if c := u.AuctionConfig; c != nil {
		if c.MinGasLimit > 0 && o.gasLimit < c.MinGasLimit {
			gasLimit.SetUint64(c.MinGasLimit)
		}
		if c.MaxGasLimit > 0 && o.gasLimit > c.MaxGasLimit {
			gasLimit.SetUint64(c.MaxGasLimit)
		}
	}
	// Record the auction ID so a win is visible on-chain as lastAuctionTag.
	payload, err := SearcherPayload(new(big.Int).SetBytes(u.AuctionID[:]), o.value)
	if err != nil {
		return nil, nil, err
	}
	chainID, _ := new(big.Int).SetString(cfg.ChainID, 10)
	charge := EscrowCharge(u.AuctionConfig, gasLimit, len(ids), len(payload), u.GasPrice)
	simCharge := charge
	if st, err := chain.EscrowStatus(ctx, cfg.Sender); err == nil && st.Effective.Cmp(charge) < 0 {
		if !o.dryRun {
			return nil, nil, fmt.Errorf("effective escrow %s < escrow charge %s; run: go run . deposit <wei>", st.Effective, charge)
		}
		// Dry run: the escrow check is the only one we skip; report what a real bid needs.
		log.Printf("  DRY RUN: escrow %s %s < charge %s %s per bid; simulating with charge 0",
			formatUnits(st.Effective, 18), chain.symbol(), formatUnits(charge, 18), chain.symbol())
		simCharge = new(big.Int)
	}

	allRaw := make([][]byte, len(u.PriceReports))
	for i, r := range u.PriceReports {
		allRaw[i] = r.Raw
	}
	var lastErr error
	for _, path := range cfg.SvrPaths {
		b, err := NewSignedBid(chainID, u.AuctionID, path, ids, cfg.SearcherContract, payload, gasLimit, o.value, cfg.PrivKey)
		if err != nil {
			return nil, nil, err
		}
		raw, err := b.Marshal()
		if err != nil {
			return nil, nil, err
		}
		if u.AuctionConfig != nil && u.AuctionConfig.MaxBidLength > 0 && len(raw) > u.AuctionConfig.MaxBidLength {
			return nil, nil, fmt.Errorf("bid is %d bytes > MaxBidLength %d", len(raw), u.AuctionConfig.MaxBidLength)
		}
		if o.dryRun {
			back, err := UnmarshalBid(raw)
			if err != nil {
				return nil, nil, fmt.Errorf("self-check decode: %w", err)
			}
			if err := back.Verify(); err != nil {
				return nil, nil, fmt.Errorf("self-check signature: %w", err)
			}
		}
		if o.noSimulate {
			return raw, b, nil
		}
		res, err := chain.Simulate(ctx, b, allRaw, simCharge, u.GasPrice)
		if err != nil {
			lastErr = fmt.Errorf("svrPathId 0x%x: %w", path, err)
			log.Printf("  simulate %v", lastErr)
			continue
		}
		if !res.Success {
			lastErr = fmt.Errorf("svrPathId 0x%x: simulation failed: %s", path, ErrorName(res.ErrorSelector))
			log.Printf("  simulate %v", lastErr)
			continue
		}
		log.Printf("  simulate svrPathId 0x%x: OK recaptured=%s escrowCharge=%s block=%s",
			path, res.RecapturedValue, charge, res.BlockHeight)
		return raw, b, nil
	}
	return nil, nil, fmt.Errorf("no svrPathId candidate passed simulation (last: %v)", lastErr)
}

func matchWinners(u *StateUpdate, mine map[[32]byte]myBid, tracker *execTracker) {
	won := false
	for _, w := range u.Winners {
		id := BidID(w)
		if b, ok := mine[id]; ok {
			won = true
			tracker.add(u.AuctionID)
			log.Printf("🏆 WON auction 0x%x with bidId=0x%x svrPathId=0x%x (now watching chain for execution)",
				u.AuctionID[:5], id[:5], b.svrPathID)
		}
	}
	if won {
		return
	}
	for _, b := range mine {
		if b.auction == u.AuctionID {
			log.Printf("auction 0x%x closed; our bid is not among the %d winners (lost, or dropped in transit)",
				u.AuctionID[:5], len(u.Winners))
			return
		}
	}
}

// selectReports picks up to limit reports, one per feed, in ascending feed ID
// order. The gateway does not guarantee report order, so selecting by position
// would be unstable (the reference client selects by feed ID for the same reason).
func selectReports(reports []*PriceReport, feeds map[string]bool, limit int) []*PriceReport {
	byFeed := map[string]*PriceReport{}
	var keys []string
	for _, r := range reports {
		k := strings.ToLower(r.FeedIDHex())
		if feeds != nil && !feeds[k] {
			continue
		}
		if _, dup := byFeed[k]; dup {
			continue
		}
		byFeed[k] = r
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]*PriceReport, 0, min(limit, len(keys)))
	for _, k := range keys[:min(limit, len(keys))] {
		out = append(out, byFeed[k])
	}
	return out
}

// rejectHint explains gateway -32000 rejections added for stale bids.
func rejectHint(msg string) string {
	switch {
	case strings.Contains(msg, "mismatching bid auction ID"):
		return " (auction already moved on before the bid arrived; not retried)"
	case strings.Contains(msg, "no current auction"):
		return " (gateway has no quorum-confirmed auction yet)"
	case strings.Contains(msg, "bid not queued"):
		return " (all oracle queues full; bid dropped)"
	case strings.Contains(msg, "rate limited"):
		return " (per-connection rate limit hit)"
	}
	return ""
}
