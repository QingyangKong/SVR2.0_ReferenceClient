package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

var (
	//go:embed abi/AuctionEntrypoint.abi.json
	entrypointABIJSON string
	//go:embed abi/AuctionEscrow.abi.json
	escrowABIJSON string
	//go:embed abi/SearcherContract.abi.json
	searcherABIJSON string
	//go:embed abi/SearcherContract.bin
	searcherBin string

	entrypointABI = mustParseABI(entrypointABIJSON)
	escrowABI     = mustParseABI(escrowABIJSON)
	searcherABI   = mustParseABI(searcherABIJSON)
)

func mustParseABI(s string) abi.ABI {
	a, err := abi.JSON(strings.NewReader(s))
	if err != nil {
		panic(err)
	}
	return a
}

// Chain wraps an RPC client plus the AuctionEntrypoint/AuctionEscrow contracts.
type Chain struct {
	cli        *ethclient.Client
	chainID    *big.Int
	entrypoint common.Address
	escrow     common.Address
	// overrides is an eth_call state override set applied to Simulate (dry runs only).
	overrides map[common.Address]overrideAccount
}

type overrideAccount struct {
	Code    hexutil.Bytes `json:"code,omitempty"`
	Balance *hexutil.Big  `json:"balance,omitempty"`
}

// dryRunSearcher is where the virtual SearcherContract lives during --dry-run
// (it exists only inside eth_call via a state override).
var dryRunSearcher = common.HexToAddress("0x00000000000000000000000000000000d27e5e4c")

// AddVirtualSearcher installs the sample SearcherContract's runtime code with
// the given balance at dryRunSearcher, for simulations only. Nothing is deployed.
// owner becomes the contract's OWNER, the only bid sender it accepts.
func (c *Chain) AddVirtualSearcher(ctx context.Context, owner common.Address, balance *big.Int) (common.Address, error) {
	initCode, err := c.searcherInitCode()
	if err != nil {
		return common.Address{}, err
	}
	// eth_call of creation code without `to` returns the runtime code, with OWNER
	// (the caller) and ENTRYPOINT baked in.
	var runtime hexutil.Bytes
	arg := map[string]any{"from": owner, "data": hexutil.Bytes(initCode)}
	if err := c.cli.Client().CallContext(ctx, &runtime, "eth_call", arg, "latest"); err != nil {
		return common.Address{}, fmt.Errorf("derive SearcherContract runtime code: %w", err)
	}
	if len(runtime) == 0 {
		return common.Address{}, errors.New("derive SearcherContract runtime code: empty result")
	}
	if c.overrides == nil {
		c.overrides = map[common.Address]overrideAccount{}
	}
	c.overrides[dryRunSearcher] = overrideAccount{Code: runtime, Balance: (*hexutil.Big)(balance)}
	return dryRunSearcher, nil
}

// zeroCallerFunds gives address(0) — the mandatory caller of simulateAuction —
// virtual funds, so that an eth_call carrying a non-zero gasPrice passes the
// node's upfront gas-cost balance check. The DON's own simulation does the same
// (oevauction/internal/chainservice/chainservice.go).
var zeroCallerFunds = overrideAccount{Balance: (*hexutil.Big)(new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18)))}

// simCall is eth_call from address(0) at latest, with state overrides if any.
// gasPrice is the auction's agreed gas price: the DON simulates with it set on
// the call, and a contract that reads tx.gasprice would otherwise see 0 here
// and could simulate differently locally than on the DON.
func (c *Chain) simCall(ctx context.Context, to common.Address, data []byte, gasPrice *big.Int) ([]byte, error) {
	arg := map[string]any{"from": common.Address{}, "to": to, "data": hexutil.Bytes(data)}
	overrides := make(map[common.Address]overrideAccount, len(c.overrides)+1)
	for a, o := range c.overrides {
		overrides[a] = o
	}
	if gasPrice != nil && gasPrice.Sign() > 0 {
		arg["gasPrice"] = (*hexutil.Big)(gasPrice)
		if _, ok := overrides[common.Address{}]; !ok {
			overrides[common.Address{}] = zeroCallerFunds
		}
	}
	var out hexutil.Bytes
	err := c.cli.Client().CallContext(ctx, &out, "eth_call", arg, "latest", overrides)
	return out, err
}

func NewChain(ctx context.Context, rpcURL string, entrypoint common.Address) (*Chain, error) {
	cli, err := ethclient.DialContext(ctx, rpcURL)
	if err != nil {
		return nil, fmt.Errorf("dial rpc: %w", err)
	}
	chainID, err := cli.ChainID(ctx)
	if err != nil {
		return nil, fmt.Errorf("chain id: %w", err)
	}
	c := &Chain{cli: cli, chainID: chainID, entrypoint: entrypoint}
	if entrypoint != (common.Address{}) {
		out, err := c.call(ctx, entrypoint, entrypointABI, "getAuctionEscrow")
		if err != nil {
			return nil, fmt.Errorf("getAuctionEscrow (is AUCTION_ENTRYPOINT correct for chain %s?): %w", chainID, err)
		}
		c.escrow = out[0].(common.Address)
	}
	return c, nil
}

func (c *Chain) call(ctx context.Context, to common.Address, a abi.ABI, method string, args ...any) ([]any, error) {
	data, err := a.Pack(method, args...)
	if err != nil {
		return nil, err
	}
	res, err := c.cli.CallContract(ctx, ethereum.CallMsg{To: &to, Data: data}, nil)
	if err != nil {
		return nil, err
	}
	return a.Unpack(method, res)
}

// symbol labels the chain's native token (the bid and escrow asset) in logs.
func (c *Chain) symbol() string {
	return "ETH"
}

type EscrowStatus struct {
	Total, Effective, WithdrawalRequested, WithdrawalTimestamp *big.Int
}

func (c *Chain) EscrowStatus(ctx context.Context, who common.Address) (*EscrowStatus, error) {
	out, err := c.call(ctx, c.escrow, escrowABI, "getEscrowStatus", who)
	if err != nil {
		return nil, err
	}
	return &EscrowStatus{out[0].(*big.Int), out[1].(*big.Int), out[2].(*big.Int), out[3].(*big.Int)}, nil
}

type SvrPathConfig struct {
	PayoutAddress     common.Address
	FeePermille       uint16
	TolerancePermille uint16
}

func (c *SvrPathConfig) Registered() bool { return c.PayoutAddress != (common.Address{}) }

func (c *Chain) SvrPathConfig(ctx context.Context, id [2]byte) (*SvrPathConfig, error) {
	out, err := c.call(ctx, c.entrypoint, entrypointABI, "getSvrPathConfig", id)
	if err != nil {
		return nil, err
	}
	cfg := *abi.ConvertType(out[0], new(SvrPathConfig)).(*SvrPathConfig)
	return &cfg, nil
}

// ---------------------------------------------------------------------------
// Simulation
// ---------------------------------------------------------------------------

// compressedBid matches IAuctionEntrypoint.CompressedBid: reports are referenced
// by their index in the priceReports array instead of by ID.
type compressedBid struct {
	ChainId        *big.Int
	AuctionId      *big.Int
	SvrPathId      [2]byte
	PriceIndexes   []byte
	Sender         common.Address
	To             common.Address
	EstimatedValue *big.Int
	GasLimit       *big.Int
	Payload        []byte
	Signature      []byte
}

type SimResult struct {
	Success         bool
	ChainId         *big.Int
	BlockHeight     *big.Int
	ParentHash      [32]byte
	ConfigDigest    [32]byte
	RecapturedValue *big.Int
	ErrorSelector   [4]byte
}

// Simulate runs AuctionEntrypoint.simulateAuction via eth_call from the zero
// address, the same check the oracles perform before accepting a bid. gasPrice
// is the auction's agreed gas price, set on the call to mirror the DON.
func (c *Chain) Simulate(ctx context.Context, b *Bid, reports [][]byte, escrowToCharge, gasPrice *big.Int) (*SimResult, error) {
	idx := make(map[[32]byte]byte, len(reports))
	for i, r := range reports {
		idx[crypto.Keccak256Hash(r)] = byte(i)
	}
	indexes := make([]byte, len(b.ReportIDs))
	for i, id := range b.ReportIDs {
		j, ok := idx[id]
		if !ok {
			return nil, fmt.Errorf("report %x not in reports", id)
		}
		indexes[i] = j
	}
	cb := compressedBid{
		ChainId:        b.ChainID,
		AuctionId:      new(big.Int).SetBytes(b.AuctionID[:]),
		SvrPathId:      b.SvrPathID,
		PriceIndexes:   indexes,
		Sender:         b.Sender,
		To:             b.To,
		EstimatedValue: b.EstimatedValue,
		GasLimit:       b.GasLimit,
		Payload:        b.Payload,
		Signature:      b.Signature,
	}
	data, err := entrypointABI.Pack("simulateAuction", reports, []compressedBid{cb}, []*big.Int{escrowToCharge}, false)
	if err != nil {
		return nil, fmt.Errorf("pack simulateAuction: %w", err)
	}
	res, err := c.simCall(ctx, c.entrypoint, data, gasPrice)
	if err != nil {
		return nil, fmt.Errorf("eth_call simulateAuction: %w", err)
	}
	out, err := entrypointABI.Unpack("simulateAuction", res)
	if err != nil {
		return nil, fmt.Errorf("unpack simulateAuction: %w", err)
	}
	results := *abi.ConvertType(out[0], new([]SimResult)).(*[]SimResult)
	if len(results) != 1 {
		return nil, fmt.Errorf("expected 1 result, got %d", len(results))
	}
	return &results[0], nil
}

// ErrorName maps a 4-byte selector to an AuctionEntrypoint error name.
func ErrorName(sel [4]byte) string {
	if sel == [4]byte{} {
		return ""
	}
	for name, e := range entrypointABI.Errors {
		if bytes.Equal(e.ID[:4], sel[:]) {
			return name
		}
	}
	// Custom errors bubbled from the sample SearcherContract.
	for name, e := range searcherABI.Errors {
		if bytes.Equal(e.ID[:4], sel[:]) {
			return name + " from SearcherContract"
		}
	}
	// Error(string) / Panic(uint256) bubbled from the bid target.
	switch hex.EncodeToString(sel[:]) {
	case "08c379a0":
		return "Error(string) from bid target"
	case "4e487b71":
		return "Panic(uint256) from bid target"
	}
	return "0x" + hex.EncodeToString(sel[:])
}

// EscrowCharge mirrors the DON's per-bid escrow charge (integration.gasToCharge
// × gasPrice; escrow divisor is 1 on Arbitrum).
func EscrowCharge(cfg *AuctionConfig, gasLimit *big.Int, nReports, payloadLen int, gasPrice *big.Int) *big.Int {
	if cfg == nil {
		return new(big.Int)
	}
	gas := new(big.Int).SetUint64(cfg.BidOverheadGas)
	gas.Add(gas, gasLimit)
	gas.Add(gas, new(big.Int).Mul(new(big.Int).SetUint64(cfg.PerReportGas), big.NewInt(int64(nReports))))
	gas.Add(gas, new(big.Int).Mul(new(big.Int).SetUint64(cfg.PerBytePayloadGas), big.NewInt(int64(payloadLen))))
	return gas.Mul(gas, gasPrice)
}

// ---------------------------------------------------------------------------
// Transactions
// ---------------------------------------------------------------------------

func (c *Chain) sendTx(ctx context.Context, priv *ecdsa.PrivateKey, to *common.Address, value *big.Int, data []byte) (*types.Receipt, error) {
	from := crypto.PubkeyToAddress(priv.PublicKey)
	nonce, err := c.cli.PendingNonceAt(ctx, from)
	if err != nil {
		return nil, fmt.Errorf("nonce: %w", err)
	}
	tip, err := c.cli.SuggestGasTipCap(ctx)
	if err != nil {
		return nil, fmt.Errorf("tip: %w", err)
	}
	head, err := c.cli.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("head: %w", err)
	}
	feeCap := new(big.Int).Add(tip, new(big.Int).Mul(head.BaseFee, big.NewInt(2)))
	gas, err := c.cli.EstimateGas(ctx, ethereum.CallMsg{From: from, To: to, Value: value, Data: data})
	if err != nil {
		return nil, fmt.Errorf("estimate gas: %w", err)
	}
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID: c.chainID, Nonce: nonce, GasTipCap: tip, GasFeeCap: feeCap,
		Gas: gas * 12 / 10, To: to, Value: value, Data: data,
	})
	signed, err := types.SignTx(tx, types.LatestSignerForChainID(c.chainID), priv)
	if err != nil {
		return nil, err
	}
	if err := c.cli.SendTransaction(ctx, signed); err != nil {
		return nil, fmt.Errorf("send: %w", err)
	}
	log.Printf("tx sent: %s, waiting for receipt...", signed.Hash().Hex())
	for {
		r, err := c.cli.TransactionReceipt(ctx, signed.Hash())
		if err == nil {
			if r.Status != types.ReceiptStatusSuccessful {
				return r, fmt.Errorf("tx %s reverted", signed.Hash().Hex())
			}
			return r, nil
		}
		if !errors.Is(err, ethereum.NotFound) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (c *Chain) Deposit(ctx context.Context, priv *ecdsa.PrivateKey, amount *big.Int) error {
	data, err := escrowABI.Pack("depositEscrow", big.NewInt(0)) // native: amount=0, value=msg.value
	if err != nil {
		return err
	}
	_, err = c.sendTx(ctx, priv, &c.escrow, amount, data)
	return err
}

func (c *Chain) RequestWithdrawal(ctx context.Context, priv *ecdsa.PrivateKey, amount *big.Int) error {
	data, err := escrowABI.Pack("requestWithdrawal", amount)
	if err != nil {
		return err
	}
	_, err = c.sendTx(ctx, priv, &c.escrow, nil, data)
	return err
}

func (c *Chain) Withdraw(ctx context.Context, priv *ecdsa.PrivateKey) error {
	data, err := escrowABI.Pack("withdrawEscrow")
	if err != nil {
		return err
	}
	_, err = c.sendTx(ctx, priv, &c.escrow, nil, data)
	return err
}

// searcherInitCode is the SearcherContract creation code plus its constructor
// argument (this chain's AuctionEntrypoint, the only allowed caller of svrSearcherCall).
func (c *Chain) searcherInitCode() ([]byte, error) {
	if c.entrypoint == (common.Address{}) {
		return nil, errors.New("AUCTION_ENTRYPOINT is required to build SearcherContract")
	}
	code, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(searcherBin), "0x"))
	if err != nil {
		return nil, err
	}
	args, err := searcherABI.Pack("", c.entrypoint)
	if err != nil {
		return nil, err
	}
	return append(code, args...), nil
}

// DeploySearcher deploys the sample SearcherContract funded with value. The
// deployer becomes OWNER (the only accepted bid sender, and the only one who can
// withdraw); ENTRYPOINT is this chain's entrypoint.
func (c *Chain) DeploySearcher(ctx context.Context, priv *ecdsa.PrivateKey, value *big.Int) (common.Address, error) {
	code, err := c.searcherInitCode()
	if err != nil {
		return common.Address{}, err
	}
	r, err := c.sendTx(ctx, priv, nil, value, code)
	if err != nil {
		return common.Address{}, err
	}
	return r.ContractAddress, nil
}

// searcherPayloadArgs is the layout the sample SearcherContract decodes its
// payload with: abi.encode(uint256 tag, uint256 amount).
var searcherPayloadArgs = abi.Arguments{{Type: mustABIType("uint256", nil)}, {Type: mustABIType("uint256", nil)}}

// SearcherPayload is the bid payload for the sample SearcherContract. The
// entrypoint passes it unchanged as the `payload` argument of
// svrSearcherCall(bidSender, payload); it is not calldata and has no selector.
// The contract records `tag` (svr-bot uses the auction ID) and the bid sender,
// bumps testCount and pays `value` to the entrypoint. No liquidation.
func SearcherPayload(tag, value *big.Int) ([]byte, error) {
	return searcherPayloadArgs.Pack(tag, value)
}

// SearcherState is the observable state of a deployed SearcherContract.
type SearcherState struct {
	Owner, Entrypoint common.Address
	TestCount         *big.Int
	LastAuctionTag    *big.Int
	LastBidSender     common.Address
	LastTestTimestamp *big.Int
	Balance           *big.Int
}

func (c *Chain) SearcherState(ctx context.Context, addr common.Address) (*SearcherState, error) {
	st := &SearcherState{}
	read := func(method string) (any, error) {
		out, err := c.call(ctx, addr, searcherABI, method)
		if err != nil {
			return nil, fmt.Errorf("%s: %w (is %s the new SearcherContract?)", method, err, addr.Hex())
		}
		return out[0], nil
	}
	for _, f := range []struct {
		method string
		set    func(any)
	}{
		{"OWNER", func(v any) { st.Owner = v.(common.Address) }},
		{"ENTRYPOINT", func(v any) { st.Entrypoint = v.(common.Address) }},
		{"testCount", func(v any) { st.TestCount = v.(*big.Int) }},
		{"lastAuctionTag", func(v any) { st.LastAuctionTag = v.(*big.Int) }},
		{"lastBidSender", func(v any) { st.LastBidSender = v.(common.Address) }},
		{"lastTestTimestamp", func(v any) { st.LastTestTimestamp = v.(*big.Int) }},
	} {
		v, err := read(f.method)
		if err != nil {
			return nil, err
		}
		f.set(v)
	}
	bal, err := c.cli.BalanceAt(ctx, addr, nil)
	if err != nil {
		return nil, err
	}
	st.Balance = bal
	return st, nil
}

// SearcherWithdraw calls SearcherContract.withdraw(amount); amount 0 = whole balance. Owner only.
func (c *Chain) SearcherWithdraw(ctx context.Context, priv *ecdsa.PrivateKey, addr common.Address, amount *big.Int) error {
	data, err := searcherABI.Pack("withdraw", amount)
	if err != nil {
		return err
	}
	_, err = c.sendTx(ctx, priv, &addr, big.NewInt(0), data)
	return err
}

// ---------------------------------------------------------------------------
// Execution watcher
// ---------------------------------------------------------------------------

// WatchExecutions polls AuctionExecuted events from startBlock and logs:
//   - auctions executed with winner = sender (our bid landed on-chain);
//   - auctions the gateway said we won but that executed with winner = 0,
//     meaning our bid reverted on-chain (the escrow charge still applies);
//   - auctions won off-chain for which no event appeared within 2 minutes.
func (c *Chain) WatchExecutions(ctx context.Context, sender common.Address, startBlock uint64, tracker *execTracker) {
	ev := entrypointABI.Events["AuctionExecuted"]
	senderTopic := common.BytesToHash(sender.Bytes())
	zeroWinner := common.Hash{} // winner = address(0): executed with no winning bid
	from := startBlock
	for ctx.Err() == nil {
		head, err := c.cli.BlockNumber(ctx)
		if err == nil && head >= from {
			to := min(head, from+1999)
			query := ethereum.FilterQuery{
				FromBlock: new(big.Int).SetUint64(from),
				ToBlock:   new(big.Int).SetUint64(to),
				Addresses: []common.Address{c.entrypoint},
			}
			ok := true
			query.Topics = [][]common.Hash{{ev.ID}, nil, nil, {senderTopic}}
			logs, err := c.cli.FilterLogs(ctx, query)
			if err != nil {
				log.Printf("[chain] FilterLogs: %v", err)
				ok = false
			} else {
				for _, l := range logs {
					vals, _ := ev.Inputs.NonIndexed().Unpack(l.Data)
					log.Printf("🏆 [chain] AuctionExecuted won by us: auctionId=0x%x svrPathId=%s block=%d tx=%s data=%v",
						l.Topics[1].Bytes(), l.Topics[2].Hex()[:6], l.BlockNumber, l.TxHash.Hex(), vals)
					tracker.resolve([32]byte(l.Topics[1]))
				}
			}
			query.Topics = [][]common.Hash{{ev.ID}, nil, nil, {zeroWinner}}
			logs, err = c.cli.FilterLogs(ctx, query)
			if err != nil {
				log.Printf("[chain] FilterLogs: %v", err)
				ok = false
			} else {
				for _, l := range logs {
					if tracker.resolve([32]byte(l.Topics[1])) {
						log.Printf("❌ [chain] auction 0x%x: our winning bid failed on-chain (winner=0, escrow still charged); re-run simulateAuction with the same reports to find out why",
							l.Topics[1].Bytes())
					}
				}
			}
			if ok {
				from = to + 1
			}
		}
		for _, id := range tracker.expire(2 * time.Minute) {
			log.Printf("⚠️ [chain] auction 0x%x: won off-chain but no AuctionExecuted seen within 2m (not transmitted, or the event was missed)", id[:5])
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}
