package main

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	streamsReport "github.com/smartcontractkit/data-streams-sdk/go/report"
	v3 "github.com/smartcontractkit/data-streams-sdk/go/report/v3"
)

// PriceReport is one entry of state_update.price_reports: a Data Streams v3
// full report. Its report ID (what a bid references and signs) is
// keccak256 of the raw bytes.
type PriceReport struct {
	Raw  []byte
	ID   [32]byte
	Data *v3.Data
}

func DecodePriceReport(raw []byte) (*PriceReport, error) {
	r, err := streamsReport.Decode[v3.Data](raw)
	if err != nil {
		return nil, fmt.Errorf("decode full report: %w", err)
	}
	return &PriceReport{Raw: raw, ID: crypto.Keccak256Hash(raw), Data: &r.Data}, nil
}

func (r *PriceReport) FeedIDHex() string {
	return "0x" + hex.EncodeToString(r.Data.FeedID[:])
}

// String prints the feed, the 18-decimal benchmark price and the observation time.
func (r *PriceReport) String() string {
	ts := time.Unix(int64(r.Data.ObservationsTimestamp), 0).UTC().Format(time.RFC3339)
	return fmt.Sprintf("feed=%s price=%s bid=%s ask=%s observedAt=%s reportId=0x%x",
		r.FeedIDHex(), formatUnits(r.Data.BenchmarkPrice, 18), formatUnits(r.Data.Bid, 18),
		formatUnits(r.Data.Ask, 18), ts, r.ID)
}

// formatUnits renders v / 10^decimals as a decimal string.
func formatUnits(v *big.Int, decimals int) string {
	if v == nil {
		return "<nil>"
	}
	f := new(big.Float).SetPrec(256).SetInt(v)
	f.Quo(f, new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)))
	return f.Text('f', 6)
}
