// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";
import {ERC20Upgradeable} from "@openzeppelin/contracts-upgradeable/token/ERC20/ERC20Upgradeable.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";

/// @notice Non-transferable 1:1 lock receipt for LINKIS, with a governed exit.
///
/// `lock` escrows LINKIS and mints exactly the same number of bandwidth tokens;
/// `unlock` burns bandwidth tokens and returns exactly the same number of
/// LINKIS. Total supply is therefore always equal to the escrowed LINKIS
/// balance, which makes redemption unconditional: every outstanding token is
/// backed one for one and nothing but a burn can move the escrow.
///
/// Bandwidth entitlement keeps the protocol's 10-LINKIS-per-unit projection,
/// so `available + reserved == floor(balanceOf / 10 LINKIS)` continues to hold
/// for every account and the L1 stake projection is unchanged in meaning.
///
/// Holder-to-holder transfer is closed at genesis and stays closed until
/// governance opens it. Two independent doors exist so the decision does not
/// have to be all or nothing: `setTransfersEnabled` opens it for everyone, and
/// `TRANSFER_ROLE` exempts one counterparty at a time, which is how a future
/// migration contract or market adapter can be admitted without unlocking the
/// whole supply. Both are held by `DEFAULT_ADMIN_ROLE`, the governance
/// timelock.
///
/// While the door is shut, balance changes can only come from `lock` and
/// `unlock`. That is what lets every L1 node reconstruct an exact, continuous
/// bandwidth balance for every holder from the event stream alone. Opening
/// transfers does not break that reconstruction, because a plain transfer is
/// checkpointed on both sides below; it only adds volume to it.
///
/// There is deliberately no time lock. `StakeVault` could enforce one because
/// its position was not a token at all. Here a per-account unlock timestamp
/// would survive only as long as transfers stay shut, and would become
/// evadable the moment governance opened them, so it is not offered at all
/// rather than offered and quietly voided later.
contract BandwidthToken is LinkisUpgradeable, ERC20Upgradeable {
    using SafeERC20 for IERC20;

    bytes32 public constant STAKE_OBSERVER_ROLE = keccak256("STAKE_OBSERVER_ROLE");
    /// @notice Per-address exemption from the transfer gate, granted by governance.
    bytes32 public constant TRANSFER_ROLE = keccak256("TRANSFER_ROLE");
    uint256 public constant TOKENS_PER_BANDWIDTH = 10 ether;
    uint256 public constant MAX_OBSERVABLE_BANDWIDTH = type(uint64).max;

    IERC20 public linkis;
    mapping(address => uint256) public reservedBandwidth;
    /// @notice Global transfer gate. False at genesis; only governance opens it.
    bool public transfersEnabled;

    event Locked(address indexed account, uint256 amount, uint256 bandwidth);
    event Unlocked(address indexed account, uint256 amount, uint256 bandwidth);
    /// @dev Deliberately NOT named BandwidthChanged. StakeVault emits an event
    /// of that exact name and ABI shape, and the stake observer records no
    /// source contract for stake-kind logs, so an observer watching both
    /// addresses would merge the two contracts' bandwidth accounting into one
    /// account aggregate with no way to tell them apart afterwards.
    event ReceiptBandwidthChanged(address indexed account, uint256 available, uint256 reserved);
    event TransfersEnabledChanged(bool enabled);

    function initialize(address admin, address upgrader, address pauser, address observer, IERC20 linkis_)
        external
        initializer
    {
        __Linkis_init(admin, upgrader, pauser);
        __ERC20_init("Linkis Bandwidth", "bwLINKIS");
        require(observer != address(0) && address(linkis_) != address(0), "zero address");
        _grantRole(STAKE_OBSERVER_ROLE, observer);
        linkis = linkis_;
    }

    function bandwidthOf(address account) public view returns (uint256) {
        return balanceOf(account) / TOKENS_PER_BANDWIDTH;
    }

    function availableBandwidth(address account) public view returns (uint256) {
        return bandwidthOf(account) - reservedBandwidth[account];
    }

    /// @notice Balance that must stay put to back `account`'s active reservations.
    function reservedBalanceOf(address account) public view returns (uint256) {
        return reservedBandwidth[account] * TOKENS_PER_BANDWIDTH;
    }

    /// @notice Whether a holder-to-holder transfer between these two is open.
    /// Minting and burning are not transfers and are never gated here.
    function transferAllowed(address from, address to) public view returns (bool) {
        return transfersEnabled || hasRole(TRANSFER_ROLE, from) || hasRole(TRANSFER_ROLE, to);
    }

    /// @notice Open or close the global transfer gate.
    /// @dev Deliberately not `whenNotPaused`: an emergency pause already stops
    /// every balance movement, and governance must stay able to shut the gate
    /// while paused rather than having to unpause first.
    function setTransfersEnabled(bool enabled) external onlyRole(DEFAULT_ADMIN_ROLE) {
        transfersEnabled = enabled;
        emit TransfersEnabledChanged(enabled);
    }

    /// @notice Escrow `amount` LINKIS and mint the same number of bandwidth tokens.
    function lock(uint256 amount) external whenNotPaused {
        require(amount != 0, "invalid lock");
        // LINKIS is fixed supply with no transfer hook, so the escrowed amount
        // equals the requested amount and the 1:1 mint below stays exact.
        linkis.safeTransferFrom(msg.sender, address(this), amount);
        _mint(msg.sender, amount);
        // Primary first, then the checkpoint that proves the resulting
        // cumulative bandwidth, matching the order the L1 projection requires
        // of StakeVault.
        emit Locked(msg.sender, amount, bandwidthOf(msg.sender));
        emit ReceiptBandwidthChanged(msg.sender, availableBandwidth(msg.sender), reservedBandwidth[msg.sender]);
    }

    /// @notice Burn `amount` bandwidth tokens and return exactly that many LINKIS.
    function unlock(uint256 amount) external whenNotPaused {
        require(amount != 0, "invalid unlock");
        // Burn before the outbound transfer: effects precede interactions and
        // the reservation floor in _update rejects an over-redemption first.
        _burn(msg.sender, amount);
        linkis.safeTransfer(msg.sender, amount);
        emit Unlocked(msg.sender, amount, bandwidthOf(msg.sender));
        emit ReceiptBandwidthChanged(msg.sender, availableBandwidth(msg.sender), reservedBandwidth[msg.sender]);
    }

    function reserve(address account, uint256 units) external onlyRole(STAKE_OBSERVER_ROLE) whenNotPaused {
        require(units != 0 && availableBandwidth(account) >= units, "insufficient bandwidth");
        reservedBandwidth[account] += units;
        emit ReceiptBandwidthChanged(account, availableBandwidth(account), reservedBandwidth[account]);
    }

    function release(address account, uint256 units) external onlyRole(STAKE_OBSERVER_ROLE) whenNotPaused {
        require(units != 0 && reservedBandwidth[account] >= units, "invalid release");
        reservedBandwidth[account] -= units;
        emit ReceiptBandwidthChanged(account, availableBandwidth(account), reservedBandwidth[account]);
    }

    /// @dev One choke point for every balance movement: mint, burn and transfer.
    function _update(address from, address to, uint256 value) internal override whenNotPaused {
        super._update(from, to, value);
        if (from != address(0)) {
            // Capacity that is currently reserved cannot be sold or redeemed.
            // Without this the account's available bandwidth would underflow
            // and `available + reserved == floor(balance / 10)` would break.
            require(balanceOf(from) >= reservedBalanceOf(from), "bandwidth reserved");
        }
        if (to != address(0)) {
            // L1 snapshots expose bandwidth as uint64. Reject here so no
            // successful balance can become unobservable.
            require(bandwidthOf(to) <= MAX_OBSERVABLE_BANDWIDTH, "bandwidth overflow");
        }
        // lock/unlock emit their own primary plus checkpoint. A plain transfer
        // has the ERC-20 Transfer log as its primary, so both sides are
        // checkpointed here, strictly after it.
        if (from != address(0) && to != address(0)) {
            require(transferAllowed(from, to), "transfers disabled");
            emit ReceiptBandwidthChanged(from, availableBandwidth(from), reservedBandwidth[from]);
            emit ReceiptBandwidthChanged(to, availableBandwidth(to), reservedBandwidth[to]);
        }
    }
}
