# svr-bot

Sample searcher client for **Chainlink SVR 2.0**. The examples below use **Arbitrum mainnet
(42161)** via the prod gateway.

> **NOTE: Sample code only**
>
> This repository is a sample that shows how the integration works. Do not use it directly in production.
> Write and test your own implementation.

How SVR 2.0 works for searchers (gateway protocol, bid format, escrow, searcher contracts, price reports,
comparison with Atlas) is documented separately in **[SVR_2_0_SEARCHER_GUIDE.md](SVR_2_0_SEARCHER_GUIDE.md)**.

## Setup

```bash
cp .env.example .env            # fill GATEWAY_API_KEY (and PRIVATE_KEY for real bids)
go run . probe                  # check that the gateway accepts the handshake
go run . monitor --duration 90s # watch auctions
go run . svr-paths              # which svrPathId is registered on-chain

# No-cost rehearsal (no PRIVATE_KEY / escrow / contract needed):
go run . bid --dry-run --value 1000 --reports 1 --max-bids 3

# WARNING: everything below spends real ETH on mainnet; failed bids are still charged from escrow.
go run . deploy-searcher 1000000000000          # deploy the sample SearcherContract with 0.000001 ETH
#   -> set SEARCHER_CONTRACT in .env
go run . searcher-state                        # owner, entrypoint, balance, testCount
go run . deposit 500000000000000               # 0.0005 ETH into AuctionEscrow for the signing EOA
go run . escrow
go run . bid --value 1 --reports 1 --max-bids 1
go run . searcher-state                        # a win shows testCount+1, lastAuctionTag = the auction ID, lastBidSender = your EOA

# Recover funds
go run . searcher-withdraw                     # all ETH left in SearcherContract back to the owner
go run . withdraw-request <wei>                # escrow: request, wait the lock period, then
go run . withdraw
```

## Sample SearcherContract

`abi/SearcherContract.sol` (compiled with solc 0.8.26, optimizer on, EVM version `paris`) is a sample contract.
It does no liquidation.

The AuctionEntrypoint executes a bid by calling `svrSearcherCall(address bidSender, bytes payload)` on the bid's
`to` contract, and calls no other function on it. `bidSender` is the address that signed the bid, verified by the
entrypoint. `payload` is the bid's `payload` field, passed through unchanged.

| Function | Who can call | What it does |
|---|---|---|
| `constructor(address entrypoint)` | deployer (becomes `OWNER`) | Sets `ENTRYPOINT`, the only caller allowed for `svrSearcherCall` |
| `svrSearcherCall(address bidSender, bytes payload)` | `ENTRYPOINT`, and only for bids signed by `OWNER` | Decodes `payload` as `abi.encode(uint256 tag, uint256 amount)`. Increments `testCount`, stores `lastAuctionTag = tag` (svr-bot passes the auction ID), `lastBidSender = bidSender` and `lastTestTimestamp`, pays `amount` to the entrypoint, then emits `TestExecuted` |
| `withdraw(uint256 amount)` | `OWNER` | Sends `amount` of the contract's native token to the owner; `0` = everything |

The entrypoint is the `msg.sender` of every bid, for every searcher. The contract therefore makes two checks:

```solidity
if (msg.sender != ENTRYPOINT) revert NotEntrypoint();
if (bidSender != OWNER) revert InvalidBidSender();
```

Without the second check, anyone could sign a bid with `to` = your contract and a payload of their choice.

A winning bid is verifiable on-chain without any protocol: `testCount` goes up by one, `lastAuctionTag` equals
the auction ID of the bid and `lastBidSender` equals your EOA (`searcher-state` prints all three).

`--dry-run`:

- Builds and signs bids, using a throwaway key if `PRIVATE_KEY` is unset.
- Checks that each bid decodes and its signature verifies, and that it fits `MaxBidLength`.
- Runs `simulateAuction` via `eth_call`. If `SEARCHER_CONTRACT` is unset, the sample SearcherContract is
  injected at `0x…d27e5e4c` with a state override, owned by the signing key.
- Skips only the escrow-sufficiency check (it simulates with a charge of 0) and prints the real per-bid charge.
- Submits nothing.

## End-to-End Test on Mainnet (Minimal)

The simplest real test: one bid that wins, executes on-chain and changes the searcher contract's state, with no
liquidation and no protocol needed. It uses the sample SearcherContract. The
walkthrough runs on Arbitrum mainnet.

> **CAUTION**
>
> This spends real ETH. In our test run the whole flow cost **0.0000532 ETH**. The bid itself was only
> 1000 wei; almost all the cost is the escrow charge plus normal transaction gas. See
> [What It Costs](#what-it-costs).

### 0. Prerequisites

- `.env` has `GATEWAY_API_KEY` and `PRIVATE_KEY` (a dedicated hot wallet holding ~0.001 ETH
  is enough).
- `go run . probe` shows `✓ wss://svr.chain.link/ws?chains=42161 connected`, followed by a `state_update`.
- `go run . bid --dry-run --value 1000 --max-bids 1` passes with your key (no funds needed).

### 1. Deploy the Contract (one time)

```bash
go run . deploy-searcher 1000000000000          # 0.000001 ETH into the contract
# → SearcherContract deployed at 0x… (owner <your EOA>, entrypoint 0x4112…)
# put the address in .env:  SEARCHER_CONTRACT=0x…
go run . searcher-state                         # owner = your EOA, entrypoint = 0x4112959A…, testCount=0
```

The contract pays the bid from its own balance, so it must hold at least `--value`. To top it up later, send
ETH straight to its address (it has `receive()`).

### 2. Deposit into Escrow

```bash
go run . deposit 500000000000000                # 0.0005 ETH
go run . escrow                                 # effective=0.000500
```

The escrow pays the gas charge of each bid the entrypoint attempts. Keep at least one charge in it, or the bid
fails simulation and is not selected. `bid --dry-run` prints the charge for your bid at the current gas price.

### 3. Submit One Bid

```bash
go run . bid --value 1000 --gas-limit 100000 --reports 1 --max-bids 1
```

- `--value 1000`: the bid amount (`estimatedValue`), 1000 wei. It is paid to the auction, so keep it tiny.
- `--gas-limit 100000`: the gas forwarded to the contract. The sample contract needs far less, and the escrow
  charge grows with this value. It must be within `[MinGasLimit, MaxGasLimit]` from the live `auction_config`;
  the bot clamps it to that range.
- The payload is `abi.encode(auctionId, 1000)`. The entrypoint passes it to `svrSearcherCall` together with the
  bid sender.
- Add `--feeds 0x00039d9e45394f473ab1f050a1b963e6b05351e52d71e507509ada0c95ed75b8` to put the BTC / USD report
  on-chain. Without it the bot picks the lowest feed ID.

Expected log (from our run):

```
state_update chain=42161 auction=0xaaff1ee31f OPEN gasPrice=38140600 reports=10 undecodable=0
  simulate svrPathId 0x0001: OK recaptured=1000 escrowCharge=38929347608000 block=26496434
✅ submit_bid id=1 bidId=0x9bb9808cfc accepted=true (auction=0xaaff1ee31f svrPathId=0x0001 estimatedValue=1000, 628ms after update)
reached --max-bids=1; waiting 60s for results, then exiting
state_update chain=42161 auction=0xaaff1ee31f CLOSED (1 winners) ...
  winner[0] bidId=0x9bb9808cfc sender=<your EOA> to=<your SearcherContract> estimatedValue=1000 svrPathId=0x0001 reports=1
🏆 WON auction 0xaaff1ee31f with bidId=0x9bb9808cfc svrPathId=0x0001 (now watching chain for execution)
🏆 [chain] AuctionExecuted won by us: auctionId=0xaaff1ee3…05f8 svrPathId=0x0001 block=527609803 tx=0xd6df1587…
```

The three things to look for are `accepted=true` (the gateway queued the bid to at least one oracle),
`CLOSED (1 winners)` with your bid ID (the DON selected it) and `[chain] AuctionExecuted won by us` (it executed
on-chain). Submission to on-chain execution took ~5.3s.

### 4. Verify On-Chain

```bash
go run . searcher-state
# testCount=1 lastAuctionTag=0xaaff1ee31fd52ba7b02c6f7155aa77a5a4a5016bc0fc4e85a1859ade000005f8 lastBidSender=<your EOA>
```

`testCount` went up by one, `lastAuctionTag` equals the auction ID you bid on, and `lastBidSender` is your EOA.
That proves `svrSearcherCall` ran inside the winning auction transaction and received the bid's signer. The
transaction's receipt
([0xd6df1587…](https://arbiscan.io/tx/0xd6df15871f15144fb84b772e48679f51c649d18e5791d94974ba7ad4078b6195))
also shows:

| Event | Emitted by | Meaning |
|---|---|---|
| `ReportVerified` | Data Streams verifier | The report's signatures were verified |
| `FeedUpdated` × 3 and `SvrFeedUpdated` × 3 | DataFeedsStore | Benchmark, bid and ask of the report were written |
| `TestExecuted(count=1, tag=auctionId, bidSender=your EOA, paid=1000)` | your SearcherContract | `svrSearcherCall` ran and paid the bid |
| `EscrowDeducted(…, 38929347608000, …)` | AuctionEscrow | The gas charge taken from your escrow |
| `AuctionExecuted(bidIndex=0, valueRecaptured=1000, …)` | AuctionEntrypoint | You won; 1000 wei was recaptured |

The transaction was sent by a DON transmitter directly to the entrypoint.

### 5. Recover Funds

```bash
go run . searcher-withdraw                      # whole contract balance back to the owner
go run . escrow                                 # note the effective amount
go run . withdraw-request <effective-wei>       # exact wei: cast call <escrow> 'getEffectiveEscrow(address)(uint256)' <EOA>
# wait the lock period (go run . escrow shows the pending request), then
go run . withdraw
go run . escrow                                 # total=0
```

### What It Costs

Our run, starting from 0.021989 ETH and ending at 0.021936 ETH:

| Item | Amount | Set by |
|---|---|---|
| Bid amount (`--value`) | 1000 wei ≈ 0 | You |
| Escrow charge | 0.0000389 ETH | The protocol's formula (below), independent of the bid amount |
| Gas of 5 normal transactions (deploy, deposit, contract withdraw, withdraw request, withdraw) | ~0.0000143 ETH | The network |
| **Total** | **0.0000532 ETH** | |

The escrow charge is fixed before execution:

```
gas    = BidOverheadGas + gasLimit + PerReportGas × reports + PerBytePayloadGas × len(payload)
charge = gas × gas_price
```

The gas constants and `gas_price` come from the live `state_update`; they are chain-dependent. The charge is
based on the declared `gasLimit`, not on gas actually used: in our run the charge was about twice the cost of
the gas the transaction used. A lower `--gas-limit` lowers the charge, and the charge scales linearly with
`gas_price`. Deployment is a one-time cost; later runs only pay steps 2–5.

## Commands

| Command | Description |
|---|---|
| `probe` | Handshake each endpoint and print the status or the first message. |
| `monitor [--full] [--duration 90s]` | Print every `state_update`: reports (feed, price), config, decoded winners. |
| `bid [--value --gas-limit --reports --feeds --max-bids --no-simulate --dry-run]` | For each open auction: pick reports, build the payload (`abi.encode(auctionId, value)` for the sample SearcherContract), sign, simulate with `simulateAuction` and submit. Then match winners and watch `AuctionExecuted`. |
| `svr-paths` | `getSvrPathConfig` for the svrPathId. |
| `escrow` / `deposit <wei>` / `withdraw-request <wei>` / `withdraw` | AuctionEscrow management (withdrawal has a lock period). |
| `deploy-searcher <fund-wei>` | Deploy `abi/SearcherContract.sol` with the entrypoint; the signing EOA becomes the owner, the only bid sender the contract accepts. |
| `searcher-state` | Show the contract's owner, entrypoint, balance, `testCount`, `lastAuctionTag`, `lastBidSender`, `lastTestTimestamp`. |
| `searcher-withdraw [wei]` | Owner withdraws the native token from the contract (no amount or `0` = everything). |

Configuration is read from the environment or `.env` (see `.env.example`). `CHAIN_ID` defaults to
`42161` (Arbitrum mainnet). The entrypoint and public RPC default to the values in
[Contract References](SVR_2_0_SEARCHER_GUIDE.md#contract-references). `RPC_URL` / `AUCTION_ENTRYPOINT` set in
`.env` override the built-in defaults.

### Chain configuration

| Chain | `CHAIN_ID` | Gateway | Public RPC default | AuctionEntrypoint | AuctionEscrow |
|---|---|---|---|---|---|
| Arbitrum | `42161` | prod `wss://svr.chain.link/ws` | `https://arb1.arbitrum.io/rpc` | `0x4112959A89927e6a8C47da5306B159D70ea01c50` | `0xeA5663152cC7bAba3cb9C620A1F63ECe23F1631F` |

The bid and escrow asset is the native token (ETH). The limits (`MinGasLimit`, `MaxGasLimit`,
`MaxBidLength`, `MaxWinners`, `AuctionDuration`) and the escrow charge constants are chain-dependent. The bot
reads them from the live `auction_config`; none of them are hard-coded.

## Notes / Open Points

- **Gateway access**: the prod gateway serves 42161; the entrypoint and RPC defaults are built in.
- The gateway sends `subscribed` per chain on connect; the bot logs it.
- Reports are chosen one per feed, in ascending feed ID order, because the gateway's order is not guaranteed.
- The bot logs `-32000` rejections with a hint and does not retry them.
- `SearcherContract` is a sample contract: it only records the auction ID and the bid sender, and pays
  `estimatedValue` from its own balance. A real strategy contract does the liquidation, then pays the entrypoint.
- `go test ./...` checks the bid encoding against a reference vector.
