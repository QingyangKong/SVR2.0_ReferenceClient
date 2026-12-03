package main

// Bid encoding and signing. This mirrors svr-auction-don
// oevauction/internal/integration/bid.go (which is an internal package and
// cannot be imported). Field order and the signing payload must match the
// on-chain verifier (AuctionEntrypoint._isValidBidSigner) exactly.

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	bidArgs = abi.Arguments{{Type: mustABIType("tuple", []abi.ArgumentMarshaling{
		{Name: "chainId", Type: "uint256"},
		{Name: "auctionId", Type: "uint256"},
		{Name: "svrPathId", Type: "bytes2"},
		{Name: "reportIds", Type: "bytes32[]"},
		{Name: "sender", Type: "address"},
		{Name: "to", Type: "address"},
		{Name: "estimatedValue", Type: "uint256"},
		{Name: "gasLimit", Type: "uint256"},
		{Name: "payload", Type: "bytes"},
		{Name: "signature", Type: "bytes"},
	})}}

	// Signing payload: note auctionId comes BEFORE chainId here.
	bidSignArgs = abi.Arguments{
		{Type: mustABIType("uint256", nil)},   // auctionId
		{Type: mustABIType("uint256", nil)},   // chainId
		{Type: mustABIType("bytes2", nil)},    // svrPathId
		{Type: mustABIType("bytes32[]", nil)}, // reportIds
		{Type: mustABIType("address", nil)},   // sender
		{Type: mustABIType("address", nil)},   // to
		{Type: mustABIType("uint256", nil)},   // estimatedValue
		{Type: mustABIType("uint256", nil)},   // gasLimit
		{Type: mustABIType("bytes", nil)},     // payload
	}
)

func mustABIType(t string, components []abi.ArgumentMarshaling) abi.Type {
	typ, err := abi.NewType(t, "", components)
	if err != nil {
		panic(err)
	}
	return typ
}

// Bid is a searcher bid as accepted by the gateway's submit_bid.
type Bid struct {
	ChainID        *big.Int
	AuctionID      [32]byte
	SvrPathID      [2]byte
	ReportIDs      [][32]byte
	Sender         common.Address
	To             common.Address
	EstimatedValue *big.Int
	GasLimit       *big.Int
	Payload        []byte
	Signature      []byte
}

// NewSignedBid builds a bid and signs it with priv. Sender is derived from priv.
func NewSignedBid(chainID *big.Int, auctionID [32]byte, svrPathID [2]byte, reportIDs [][32]byte,
	to common.Address, payload []byte, gasLimit, estimatedValue *big.Int, priv *ecdsa.PrivateKey,
) (*Bid, error) {
	b := &Bid{
		ChainID:        chainID,
		AuctionID:      auctionID,
		SvrPathID:      svrPathID,
		ReportIDs:      reportIDs,
		Sender:         crypto.PubkeyToAddress(priv.PublicKey),
		To:             to,
		EstimatedValue: estimatedValue,
		GasLimit:       gasLimit,
		Payload:        payload,
	}
	if err := b.validate(); err != nil {
		return nil, fmt.Errorf("invalid bid: %w", err)
	}
	pld, err := b.signingPayload()
	if err != nil {
		return nil, fmt.Errorf("pack signing payload: %w", err)
	}
	sig, err := crypto.Sign(accounts.TextHash(pld), priv)
	if err != nil {
		return nil, fmt.Errorf("sign: %w", err)
	}
	sig[64] += 27
	b.Signature = sig
	return b, nil
}

func (b *Bid) validate() error {
	if b.ChainID == nil || b.ChainID.Sign() < 0 {
		return fmt.Errorf("bad chain ID")
	}
	if b.SvrPathID == [2]byte{} {
		return fmt.Errorf("svrPathId must be non-zero")
	}
	if len(b.ReportIDs) == 0 {
		return fmt.Errorf("no report IDs")
	}
	seen := make(map[[32]byte]bool, len(b.ReportIDs))
	for _, id := range b.ReportIDs {
		if seen[id] {
			return fmt.Errorf("duplicate report ID %x", id)
		}
		seen[id] = true
	}
	if b.GasLimit == nil || b.GasLimit.Sign() < 0 {
		return fmt.Errorf("bad gas limit")
	}
	if b.EstimatedValue == nil || b.EstimatedValue.Sign() < 0 {
		return fmt.Errorf("bad estimated value")
	}
	return nil
}

func (b *Bid) signingPayload() ([]byte, error) {
	return bidSignArgs.Pack(
		new(big.Int).SetBytes(b.AuctionID[:]),
		b.ChainID,
		b.SvrPathID,
		b.ReportIDs,
		b.Sender,
		b.To,
		b.EstimatedValue,
		b.GasLimit,
		b.Payload,
	)
}

// abiBid is the struct shape go-ethereum packs/unpacks for the bid tuple.
type abiBid struct {
	ChainId        *big.Int       `json:"chainId"`
	AuctionId      *big.Int       `json:"auctionId"`
	SvrPathId      [2]byte        `json:"svrPathId"`
	ReportIds      [][32]byte     `json:"reportIds"`
	Sender         common.Address `json:"sender"`
	To             common.Address `json:"to"`
	EstimatedValue *big.Int       `json:"estimatedValue"`
	GasLimit       *big.Int       `json:"gasLimit"`
	Payload        []byte         `json:"payload"`
	Signature      []byte         `json:"signature"`
}

// Marshal returns the ABI-encoded bid; base64 of this is the gateway's raw_bid.
func (b *Bid) Marshal() ([]byte, error) {
	return bidArgs.Pack(abiBid{
		ChainId:        b.ChainID,
		AuctionId:      new(big.Int).SetBytes(b.AuctionID[:]),
		SvrPathId:      b.SvrPathID,
		ReportIds:      b.ReportIDs,
		Sender:         b.Sender,
		To:             b.To,
		EstimatedValue: b.EstimatedValue,
		GasLimit:       b.GasLimit,
		Payload:        b.Payload,
		Signature:      b.Signature,
	})
}

// UnmarshalBid decodes an ABI-encoded bid (e.g. an entry of state_update.winners).
func UnmarshalBid(data []byte) (*Bid, error) {
	vals, err := bidArgs.Unpack(data)
	if err != nil {
		return nil, fmt.Errorf("unpack bid: %w", err)
	}
	if len(vals) != 1 {
		return nil, fmt.Errorf("unexpected %d values", len(vals))
	}
	d := *abi.ConvertType(vals[0], new(abiBid)).(*abiBid)
	b := &Bid{
		ChainID:        d.ChainId,
		SvrPathID:      d.SvrPathId,
		ReportIDs:      d.ReportIds,
		Sender:         d.Sender,
		To:             d.To,
		EstimatedValue: d.EstimatedValue,
		GasLimit:       d.GasLimit,
		Payload:        d.Payload,
		Signature:      d.Signature,
	}
	d.AuctionId.FillBytes(b.AuctionID[:])
	return b, nil
}

// BidID is the canonical bid identifier used by the DON: sha256 of the marshaled bid.
func BidID(raw []byte) [32]byte {
	return sha256.Sum256(raw)
}

// Verify checks the signature recovers to Sender (same rules as the DON/contract).
func (b *Bid) Verify() error {
	if len(b.Signature) != 65 {
		return fmt.Errorf("invalid signature length %d", len(b.Signature))
	}
	sig := make([]byte, 65)
	copy(sig, b.Signature)
	sig[64] -= 27
	pld, err := b.signingPayload()
	if err != nil {
		return err
	}
	pub, err := crypto.SigToPub(accounts.TextHash(pld), sig)
	if err != nil {
		return fmt.Errorf("ecrecover: %w", err)
	}
	if crypto.PubkeyToAddress(*pub) != b.Sender {
		return fmt.Errorf("signature does not recover to sender")
	}
	return nil
}
