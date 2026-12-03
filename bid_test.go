package main

import (
	"encoding/hex"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	v3 "github.com/smartcontractkit/data-streams-sdk/go/report/v3"
)

// Generated with svr-auction-don oevauction/internal/integration.NewBid using
// the same inputs, so this pins byte-for-byte compatibility with the DON.
const (
	refRawBid = "0000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000a8690102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20000100000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000001400000000000000000000000002c7536e3605d9c16a7a3d7b1898e529396a65c2300000000000000000000000011111111111111111111111111111111111111110000000000000000000000000000000000000000000000000000000000003039000000000000000000000000000000000000000000000000000000000007a12000000000000000000000000000000000000000000000000000000000000001a000000000000000000000000000000000000000000000000000000000000001e000000000000000000000000000000000000000000000000000000000000000025566ad18f48e77044b8f87c0753c69b75f06f85fc6308f1ad98218ee0b25a3a4fbd13bfd98470fae6b5feef635e4f1f5791033cefa0ab672004b83a156ad961a0000000000000000000000000000000000000000000000000000000000000004deadbeef000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000041b3d310f07ef0182671a72e76d6d49dddf80cd376cbfc04a9f0604c4c83b52e641b0784414f0138e3e20e5bcbcb0cc0054cd18cb374e6f7bc8b98cc3c4edd91e71b00000000000000000000000000000000000000000000000000000000000000"
	refBidID  = "36992217a658da27552c0267e7b0614e5e64a2033e1addf49b3e85778ba350bd"
)

func refBid(t *testing.T) *Bid {
	t.Helper()
	priv, _ := crypto.HexToECDSA("4c0883a69102937d6231471b5dbb6204fe5129617082792ae468d01a3f362318")
	var auction [32]byte
	for i := range auction {
		auction[i] = byte(i + 1)
	}
	b, err := NewSignedBid(big.NewInt(43113), auction, [2]byte{0, 1},
		[][32]byte{crypto.Keccak256Hash([]byte("report-1")), crypto.Keccak256Hash([]byte("report-2"))},
		common.HexToAddress("0x1111111111111111111111111111111111111111"), []byte{0xde, 0xad, 0xbe, 0xef},
		big.NewInt(500000), big.NewInt(12345), priv)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBidMatchesDONEncoding(t *testing.T) {
	raw, err := refBid(t).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(raw); got != refRawBid {
		t.Fatalf("raw bid mismatch\n got %s\nwant %s", got, refRawBid)
	}
	id := BidID(raw)
	if got := hex.EncodeToString(id[:]); got != refBidID {
		t.Fatalf("bid ID mismatch: got %s want %s", got, refBidID)
	}
}

func TestBidRoundTripAndVerify(t *testing.T) {
	b := refBid(t)
	raw, _ := b.Marshal()
	d, err := UnmarshalBid(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Verify(); err != nil {
		t.Fatal(err)
	}
	if d.AuctionID != b.AuctionID || d.Sender != b.Sender || d.SvrPathID != b.SvrPathID || d.EstimatedValue.Cmp(b.EstimatedValue) != 0 {
		t.Fatalf("round trip mismatch: %+v vs %+v", d, b)
	}
	d.EstimatedValue = big.NewInt(1)
	if err := d.Verify(); err == nil {
		t.Fatal("tampered bid verified")
	}
}

func TestStateUpdateDecode(t *testing.T) {
	msg := []byte(`{"jsonrpc":"2.0","method":"state_update","params":{"chain_id":"43113","auction_id":"AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=","winners":[],"gas_price":"25000000000","price_reports":["bm90LWEtcmVwb3J0"],"auction_config":{"MaxReportsPerBid":3,"MinGasLimit":21000,"MaxGasLimit":2000000}}}`)
	var got *StateUpdate
	g := NewGateway(nil, "", "", func(u *StateUpdate) { got = u })
	g.dispatch(msg)
	if got == nil {
		t.Fatal("no update dispatched")
	}
	if got.ChainID != "43113" || got.AuctionID[0] != 1 || got.AuctionID[31] != 32 || got.GasPrice.String() != "25000000000" {
		t.Fatalf("bad decode: %+v", got)
	}
	if !got.Open() || got.BadReports != 1 || got.AuctionConfig.MaxReportsPerBid != 3 {
		t.Fatalf("bad decode: %+v cfg=%+v", got, got.AuctionConfig)
	}
}

func TestDispatchAck(t *testing.T) {
	g := NewGateway(nil, "", "", nil)
	ch := make(chan SubmitResult, 1)
	g.pending.Store(uint64(7), ch)
	g.dispatch([]byte(`{"jsonrpc":"2.0","id":7,"error":{"code":-32000,"message":"rate limited"}}`))
	if r := <-ch; r.Err == nil || r.Err.Code != -32000 {
		t.Fatalf("unexpected %+v", r)
	}
}

func TestContractCalldataPacks(t *testing.T) {
	b := refBid(t)
	cb := compressedBid{ChainId: b.ChainID, AuctionId: big.NewInt(1), SvrPathId: b.SvrPathID, PriceIndexes: []byte{0, 1},
		Sender: b.Sender, To: b.To, EstimatedValue: b.EstimatedValue, GasLimit: b.GasLimit, Payload: b.Payload, Signature: b.Signature}
	if _, err := entrypointABI.Pack("simulateAuction", [][]byte{{1}, {2}}, []compressedBid{cb}, []*big.Int{big.NewInt(1)}, false); err != nil {
		t.Fatal(err)
	}
	tp, err := SearcherPayload(big.NewInt(7), big.NewInt(1))
	if err != nil {
		t.Fatal(err)
	}
	// abi.encode(uint256 tag, uint256 amount): two words, no selector.
	if len(tp) != 64 || tp[31] != 7 || tp[63] != 1 {
		t.Fatalf("searcher payload = %x", tp)
	}
	if _, ok := searcherABI.Methods["svrSearcherCall"]; !ok {
		t.Fatal("SearcherContract ABI has no svrSearcherCall")
	}
	(&Chain{}).searcherInitCode() // zero entrypoint must not panic
	ic, err := (&Chain{entrypoint: common.Address{1}}).searcherInitCode()
	if err != nil || len(ic) <= 32 {
		t.Fatalf("init code: %v len=%d", err, len(ic))
	}
	sel := entrypointABI.Errors["BelowEstimatedValue"].ID
	if got := ErrorName([4]byte(sel[:4])); got != "BelowEstimatedValue" {
		t.Fatalf("ErrorName = %q", got)
	}
}

func TestSelectReportsByFeedID(t *testing.T) {
	mk := func(b byte) *PriceReport {
		r := &PriceReport{Data: &v3.Data{}}
		r.Data.FeedID[0] = b
		return r
	}
	reports := []*PriceReport{mk(3), mk(1), mk(2), mk(1)}
	got := selectReports(reports, nil, 2)
	if len(got) != 2 || got[0].Data.FeedID[0] != 1 || got[1].Data.FeedID[0] != 2 {
		t.Fatalf("unexpected selection")
	}
	only := map[string]bool{strings.ToLower(mk(3).FeedIDHex()): true}
	if got := selectReports(reports, only, 5); len(got) != 1 || got[0].Data.FeedID[0] != 3 {
		t.Fatalf("feed filter failed")
	}
}

func TestExecTracker(t *testing.T) {
	tr := newExecTracker()
	var a, b [32]byte
	a[0], b[0] = 1, 2
	tr.add(a)
	tr.add(b)
	if tr.resolve(a) != true || tr.resolve(a) != false {
		t.Fatal("resolve should return true once, then false")
	}
	if got := tr.expire(time.Hour); len(got) != 0 {
		t.Fatalf("nothing should expire, got %v", got)
	}
	if got := tr.expire(0); len(got) != 1 || got[0] != b {
		t.Fatalf("expected [b] to expire, got %v", got)
	}
}
