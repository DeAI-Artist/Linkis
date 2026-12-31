// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";

/// @title RewardAccounts
/// @notice Where rewards are held until their owner takes them.
///
/// Every provider and every coordinator has one account. A reward goes into it
/// locked, and each day a fixed part of what is still locked becomes the
/// owner's to withdraw: 1/182 to begin with, so half of a reward is out after
/// four months and seven eighths after a year. There is nothing to claim and
/// nothing to come back for on a date: the owner withdraws whatever is out,
/// whenever it likes.
///
/// The days are counted from the end of the epoch the reward was earned in,
/// not from when it was written here, so nobody loses by its being written
/// late and nobody gains by writing it early.
///
/// What is still locked in a provider's account answers for its work along with
/// its bond; see ProviderRegistry.penalize. What is out does not.
contract RewardAccounts is LinkisUpgradeable {
    using SafeERC20 for IERC20;

    bytes32 public constant CREDIT_ROLE = keccak256("CREDIT_ROLE");
    bytes32 public constant FORFEIT_ROLE = keccak256("FORFEIT_ROLE");
    uint256 public constant DEFAULT_RELEASE_DAYS = 182;
    uint256 public constant MAX_RELEASE_DAYS = 3650;
    /// @dev Parts are fractions of this.
    uint256 private constant WHOLE = 1e27;

    struct Account {
        address owner;
        /// The day, counted from 1970, the two amounts below are as of.
        uint64 day;
        uint128 locked;
        uint128 available;
    }

    struct Credit {
        bytes32 account;
        address owner;
        uint128 amount;
    }

    /// @dev What part of a locked amount is still locked a day later, from a
    /// given day on.
    struct Release {
        uint64 from;
        uint128 kept;
    }

    struct AccountView {
        bytes32 account;
        uint256 locked;
        uint256 available;
    }

    IERC20 public token;
    /// @notice Everything held here for someone.
    uint256 public totalHeld;
    mapping(bytes32 => Account) private held;
    mapping(address => bytes32[]) private owned;
    Release[] private releases;

    event Credited(bytes32 indexed account, address indexed owner, uint256 amount, uint256 available, uint64 earnedAt);
    event Withdrawn(address indexed owner, uint256 amount);
    event Forfeited(bytes32 indexed account, uint256 amount);
    event ReleaseDaysSet(uint256 releaseDays, uint64 from);

    error InvalidCredit();
    error InvalidReleaseDays();
    error Underfunded();
    error NotOwner(bytes32 account);
    error NothingAvailable();

    function initialize(address admin, address upgrader, address pauser, address distributor, IERC20 token_)
        external
        initializer
    {
        __Linkis_init(admin, upgrader, pauser);
        require(distributor != address(0) && address(token_) != address(0), "zero address");
        _grantRole(CREDIT_ROLE, distributor);
        token = token_;
        _setReleaseDays(DEFAULT_RELEASE_DAYS);
    }

    /// @notice Release one part in `days_` of what is locked each day, from today on.
    /// What the days before today released stays released.
    function setReleaseDays(uint256 days_) external onlyRole(DEFAULT_ADMIN_ROLE) {
        _setReleaseDays(days_);
    }

    /// @notice Write rewards earned by a time into their accounts. The tokens
    /// have already been moved here.
    /// @dev An account belongs to whoever its latest reward is for, so a
    /// provider that changes its reward address takes its account along.
    function credit(Credit[] calldata credits, uint64 earnedAt) external onlyRole(CREDIT_ROLE) whenNotPaused {
        if (earnedAt > block.timestamp) revert InvalidCredit();
        uint256 kept = _keptBetween(earnedAt / 1 days, _today());
        uint256 total;
        for (uint256 i; i < credits.length; ++i) {
            Credit calldata entry = credits[i];
            if (entry.account == bytes32(0) || entry.owner == address(0) || entry.amount == 0) revert InvalidCredit();
            Account storage account = held[entry.account];
            (uint256 locked, uint256 available) = _now(account);
            uint256 still = uint256(entry.amount) * kept / WHOLE;
            if (account.owner != entry.owner) {
                account.owner = entry.owner;
                _own(entry.owner, entry.account);
            }
            _write(account, locked + still, available + entry.amount - still);
            total += entry.amount;
            emit Credited(entry.account, entry.owner, entry.amount, entry.amount - still, earnedAt);
        }
        totalHeld += total;
        if (totalHeld > token.balanceOf(address(this))) revert Underfunded();
    }

    /// @notice Take everything that is out of the caller's accounts.
    function withdraw(bytes32[] calldata accounts) external whenNotPaused returns (uint256 total) {
        for (uint256 i; i < accounts.length; ++i) {
            Account storage account = held[accounts[i]];
            if (account.owner != msg.sender) revert NotOwner(accounts[i]);
            (uint256 locked, uint256 available) = _now(account);
            _write(account, locked, 0);
            total += available;
        }
        if (total == 0) revert NothingAvailable();
        totalHeld -= total;
        token.safeTransfer(msg.sender, total);
        emit Withdrawn(msg.sender, total);
    }

    /// @notice Hand what a judged provider loses to the caller, out of what is
    /// still locked, or all of that if it is less.
    function forfeit(bytes32 accountId, uint256 amount)
        external
        onlyRole(FORFEIT_ROLE)
        whenNotPaused
        returns (uint256 taken)
    {
        Account storage account = held[accountId];
        (uint256 locked, uint256 available) = _now(account);
        taken = amount < locked ? amount : locked;
        if (taken == 0) return 0;
        _write(account, locked - taken, available);
        totalHeld -= taken;
        token.safeTransfer(msg.sender, taken);
        emit Forfeited(accountId, taken);
    }

    function accountOf(bytes32 accountId) external view returns (address owner, uint256 locked, uint256 available) {
        Account storage account = held[accountId];
        (locked, available) = _now(account);
        return (account.owner, locked, available);
    }

    function lockedOf(bytes32 accountId) external view returns (uint256 locked) {
        (locked,) = _now(held[accountId]);
    }

    /// @notice Everything an address owns, which is what its wallet shows and
    /// what withdraw takes.
    function accountsOf(address owner) external view returns (AccountView[] memory views) {
        bytes32[] storage ids = owned[owner];
        uint256 count;
        for (uint256 i; i < ids.length; ++i) {
            if (held[ids[i]].owner == owner) ++count;
        }
        views = new AccountView[](count);
        uint256 next;
        for (uint256 i; i < ids.length; ++i) {
            if (held[ids[i]].owner != owner) continue;
            (uint256 locked, uint256 available) = _now(held[ids[i]]);
            views[next++] = AccountView(ids[i], locked, available);
        }
    }

    /// @notice What part of a locked amount is let go each day, as one in so
    /// many.
    function releaseDays() external view returns (uint256) {
        return WHOLE / (WHOLE - releases[releases.length - 1].kept);
    }

    function _today() private view returns (uint64) {
        return uint64(block.timestamp / 1 days);
    }

    /// @dev What an account holds today. Its amounts are only written on a
    /// change, and the days since are worked out here.
    function _now(Account storage account) private view returns (uint256 locked, uint256 available) {
        (locked, available) = (account.locked, account.available);
        if (locked == 0) return (locked, available);
        uint256 still = locked * _keptBetween(account.day, _today()) / WHOLE;
        return (still, available + locked - still);
    }

    function _write(Account storage account, uint256 locked, uint256 available) private {
        if (locked + available > type(uint128).max) revert InvalidCredit();
        account.day = _today();
        account.locked = uint128(locked);
        account.available = uint128(available);
    }

    /// @dev An address that gives an account up and gets it back is listed once.
    function _own(address owner, bytes32 accountId) private {
        bytes32[] storage ids = owned[owner];
        for (uint256 i; i < ids.length; ++i) {
            if (ids[i] == accountId) return;
        }
        ids.push(accountId);
    }

    /// @dev What part of an amount locked on one day is still locked on another.
    function _keptBetween(uint256 from, uint256 to) private view returns (uint256 kept) {
        kept = WHOLE;
        for (uint256 i = releases.length; i != 0 && to > from; --i) {
            Release memory release = releases[i - 1];
            uint256 since = release.from > from ? release.from : from;
            // The first rate also covers what was earned before it was set.
            if (i == 1) since = from;
            if (since >= to) continue;
            kept = kept * _power(release.kept, to - since) / WHOLE;
            to = since;
        }
    }

    function _power(uint256 base, uint256 exponent) private pure returns (uint256 result) {
        result = WHOLE;
        for (; exponent != 0; exponent >>= 1) {
            if (exponent & 1 != 0) result = result * base / WHOLE;
            base = base * base / WHOLE;
        }
    }

    function _setReleaseDays(uint256 days_) private {
        if (days_ == 0 || days_ > MAX_RELEASE_DAYS) revert InvalidReleaseDays();
        uint64 today = _today();
        uint256 count = releases.length;
        Release memory release = Release(today, uint128(WHOLE - WHOLE / days_));
        if (count != 0 && releases[count - 1].from == today) releases[count - 1] = release;
        else releases.push(release);
        emit ReleaseDaysSet(days_, today);
    }
}
