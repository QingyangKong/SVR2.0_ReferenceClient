// SPDX-License-Identifier: MIT
pragma solidity ^0.8.0;

/// @notice Interface every bid target (`bid.to`) must implement. The AuctionEntrypoint executes a bid by calling
/// `svrSearcherCall` on the target and never calls any other function on it.
interface ISearcherContract {
  /// @param bidSender Address that signed the bid. The entrypoint verifies the signature before the call.
  /// @param payload The bid's `payload` field, passed through unchanged. Its format is up to the searcher.
  function svrSearcherCall(address bidSender, bytes calldata payload) external;
}

/// @notice Sample searcher contract for testing SVR 2.0 end to end. It does no liquidation: a bid only records
/// who signed it and which auction it was for, then pays the bid amount to the entrypoint. A winning bid can be
/// verified on-chain by reading `testCount`, `lastAuctionTag` and `lastBidSender`.
/// @dev The entrypoint is the `msg.sender` of every bid, for every searcher. `svrSearcherCall` therefore checks
/// both that the caller is the entrypoint and that the bid was signed by the owner. Without the second check,
/// anyone could sign a bid that targets this contract with a payload of their choice.
/// This is sample code, not a production contract.
contract SearcherContract is ISearcherContract {
  /// Deployer. The only address whose bids this contract executes, and the only one that can withdraw.
  address public immutable OWNER;
  /// AuctionEntrypoint this contract accepts calls from.
  address public immutable ENTRYPOINT;

  /// Number of executed bids.
  uint256 public testCount;
  /// `tag` from the latest executed bid (svr-bot passes the auction ID).
  uint256 public lastAuctionTag;
  /// `bidSender` the entrypoint passed for the latest executed bid.
  address public lastBidSender;
  /// Block timestamp of the latest executed bid.
  uint256 public lastTestTimestamp;

  event TestExecuted(uint256 indexed count, uint256 indexed tag, address indexed bidSender, uint256 paid);
  event Withdrawn(address indexed to, uint256 amount);

  error NotEntrypoint();
  error InvalidBidSender();
  error NotOwner();
  error PaymentFailed();

  constructor(address entrypoint) payable {
    OWNER = msg.sender;
    ENTRYPOINT = entrypoint;
  }

  /// @inheritdoc ISearcherContract
  /// @dev `payload` is `abi.encode(uint256 tag, uint256 amount)`: `tag` is any value to record (svr-bot passes
  /// the auction ID) and `amount` is the native amount to pay the entrypoint (the bid's `estimatedValue`).
  /// A real searcher contract would run its liquidation here and pay the entrypoint from the proceeds.
  function svrSearcherCall(address bidSender, bytes calldata payload) external {
    if (msg.sender != ENTRYPOINT) revert NotEntrypoint();
    if (bidSender != OWNER) revert InvalidBidSender();

    (uint256 tag, uint256 amount) = abi.decode(payload, (uint256, uint256));

    uint256 count = ++testCount;
    lastAuctionTag = tag;
    lastBidSender = bidSender;
    lastTestTimestamp = block.timestamp;

    (bool ok,) = payable(msg.sender).call{value: amount}("");
    if (!ok) revert PaymentFailed();
    emit TestExecuted(count, tag, bidSender, amount);
  }

  /// @notice Owner withdraws `amount` of native token; `amount` = 0 withdraws the whole balance.
  function withdraw(uint256 amount) external {
    if (msg.sender != OWNER) revert NotOwner();
    if (amount == 0) amount = address(this).balance;
    (bool ok,) = payable(OWNER).call{value: amount}("");
    if (!ok) revert PaymentFailed();
    emit Withdrawn(OWNER, amount);
  }

  receive() external payable {}
}
