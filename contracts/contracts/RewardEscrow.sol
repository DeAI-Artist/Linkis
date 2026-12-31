// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";

/// @title RewardEscrow
/// @notice Holds every reward for a fixed time before it can be sold, the way
/// Synthetix's RewardEscrowV2 holds SNX.
///
/// Each reward becomes one entry in its owner's list, with its own end time.
/// Nothing of an entry can be taken before that time and all of it can be
/// taken after: a cliff, not a stream. A day's rewards therefore reach the
/// market a year after they were earned, spread over as many days as they were
/// earned on, instead of on the day they are paid.
///
/// Synthetix has no early exit and no penalty for want of one, and neither has
/// this. An entry's length is fixed when it is written: changing the default
/// length never touches an entry that already exists.
contract RewardEscrow is LinkisUpgradeable {
    using SafeERC20 for IERC20;

    bytes32 public constant REWARD_DISTRIBUTOR_ROLE = keccak256("REWARD_DISTRIBUTOR_ROLE");
    uint64 public constant DEFAULT_DURATION = 52 weeks;
    uint64 public constant MAX_DURATION = 104 weeks;

    struct VestingEntry {
        uint64 endTime;
        uint128 amount;
    }

    struct VestingEntryView {
        uint256 entryId;
        uint64 endTime;
        uint128 amount;
    }

    IERC20 public token;
    /// @notice How long a new entry is held.
    uint64 public duration;
    uint256 public nextEntryId;
    /// @notice Everything still held here for someone.
    uint256 public totalEscrowed;
    mapping(address => uint256) public escrowedOf;
    mapping(address => uint256) public vestedOf;
    mapping(address => mapping(uint256 => VestingEntry)) public entries;
    mapping(address => uint256[]) private entryIds;

    event VestingEntryCreated(address indexed account, uint256 indexed entryId, uint128 amount, uint64 endTime);
    event Vested(address indexed account, uint256 amount);
    event DurationSet(uint64 previous, uint64 current);

    error InvalidEntry();
    error InvalidDuration();
    error Underfunded();
    error NothingVested();

    function initialize(address admin, address upgrader, address pauser, address distributor, IERC20 token_)
        external
        initializer
    {
        __Linkis_init(admin, upgrader, pauser);
        require(distributor != address(0) && address(token_) != address(0), "zero address");
        _grantRole(REWARD_DISTRIBUTOR_ROLE, distributor);
        token = token_;
        duration = DEFAULT_DURATION;
        nextEntryId = 1;
        emit DurationSet(0, DEFAULT_DURATION);
    }

    /// @notice Set how long entries written from now on are held.
    function setDuration(uint64 duration_) external onlyRole(DEFAULT_ADMIN_ROLE) {
        if (duration_ == 0 || duration_ > MAX_DURATION) revert InvalidDuration();
        emit DurationSet(duration, duration_);
        duration = duration_;
    }

    /// @notice Record a reward whose tokens have already been moved here.
    function appendVestingEntry(address account, uint128 amount)
        external
        onlyRole(REWARD_DISTRIBUTOR_ROLE)
        whenNotPaused
        returns (uint256 entryId)
    {
        if (account == address(0) || amount == 0) revert InvalidEntry();
        totalEscrowed += amount;
        if (totalEscrowed > token.balanceOf(address(this))) revert Underfunded();
        entryId = nextEntryId++;
        uint64 endTime = uint64(block.timestamp) + duration;
        entries[account][entryId] = VestingEntry(endTime, amount);
        entryIds[account].push(entryId);
        escrowedOf[account] += amount;
        emit VestingEntryCreated(account, entryId, amount, endTime);
    }

    /// @notice Take every listed entry of the caller that has reached its end.
    /// @dev Entries that have not, or were taken before, are passed over, so a
    /// caller can hand in a whole page of its list.
    function vest(uint256[] calldata ids) external whenNotPaused returns (uint256 total) {
        for (uint256 i; i < ids.length; ++i) {
            VestingEntry storage entry = entries[msg.sender][ids[i]];
            uint256 amount = claimable(msg.sender, ids[i]);
            if (amount == 0) continue;
            // The entry stays in the list with nothing in it, as a record.
            entry.amount = 0;
            total += amount;
        }
        if (total == 0) revert NothingVested();
        totalEscrowed -= total;
        escrowedOf[msg.sender] -= total;
        vestedOf[msg.sender] += total;
        token.safeTransfer(msg.sender, total);
        emit Vested(msg.sender, total);
    }

    /// @notice What an entry would pay now: all of it, or nothing.
    function claimable(address account, uint256 entryId) public view returns (uint256) {
        VestingEntry memory entry = entries[account][entryId];
        return entry.endTime != 0 && block.timestamp >= entry.endTime ? entry.amount : 0;
    }

    /// @notice Escrowed tokens read as a balance, so a wallet can show them.
    function balanceOf(address account) external view returns (uint256) {
        return escrowedOf[account];
    }

    function numVestingEntries(address account) external view returns (uint256) {
        return entryIds[account].length;
    }

    /// @notice A page of an account's entries, oldest first.
    function vestingEntries(address account, uint256 index, uint256 pageSize)
        external
        view
        returns (VestingEntryView[] memory page)
    {
        uint256 count = entryIds[account].length;
        if (index >= count) return new VestingEntryView[](0);
        uint256 end = pageSize > count - index ? count : index + pageSize;
        page = new VestingEntryView[](end - index);
        for (uint256 i = index; i < end; ++i) {
            uint256 id = entryIds[account][i];
            VestingEntry memory entry = entries[account][id];
            page[i - index] = VestingEntryView(id, entry.endTime, entry.amount);
        }
    }
}
