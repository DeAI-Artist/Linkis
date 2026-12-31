// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";

/// @notice One other token, or ether, staked for bandwidth on Linkis.
/// @dev Whoever stakes names the Linkis account that is to have the bandwidth.
/// The layer one reads this contract: every change of what stands behind an
/// account is an entry in a journal, numbered from 1, and its seats go through
/// the journal in order. Nothing here waits for the layer one, and nothing it
/// does can move what is staked.
///
/// There is no owner and no upgrade. Other terms are another contract, which
/// the seats would have to vote for. stellar/stake is the same on Stellar.
contract PledgeVault {
    using SafeERC20 for IERC20;

    /// @notice What one address has staked.
    struct Position {
        address account;
        uint96 amount;
        /// When it may be withdrawn, in unix seconds.
        uint64 until;
    }

    /// @notice What stands behind an account after a change.
    struct Entry {
        address account;
        uint96 total;
    }

    /// @dev The most that journal returns at once.
    uint256 private constant PAGE = 256;

    /// @notice The token staked here; zero is ether.
    IERC20 public immutable token;
    /// @notice The least that one stake may add. It keeps the journal from
    /// being filled for nothing.
    uint256 public immutable least;
    /// @notice How many seconds a stake stays, from the last addition to it.
    uint256 public immutable lock;

    mapping(address staker => Position) public positions;
    /// @notice What all who stake for an account have staked for it.
    mapping(address account => uint256) public totals;
    Entry[] private _journal;

    event Staked(address indexed from, address indexed account, uint256 amount, uint256 until);
    event Withdrawn(address indexed from, address indexed account, uint256 amount);

    error BadTerms();
    error TooLittle();
    error TooMuch();
    /// @dev Ether was sent to a vault of a token, or not as much as was named.
    error WrongValue();
    error NoAccount();
    /// @dev This address already stakes for another account.
    error OtherAccount();
    error NothingStaked();
    error Locked(uint256 until);
    error Unpaid();

    constructor(IERC20 token_, uint256 least_, uint256 lock_) {
        require(least_ != 0 && lock_ != 0 && lock_ <= 90 days, BadTerms());
        require(address(token_) == address(0) || address(token_).code.length != 0, BadTerms());
        token = token_;
        least = least_;
        lock = lock_;
    }

    /// @notice Stakes for a Linkis account, or adds to what the caller has
    /// staked for it. All of it is then locked anew.
    function stake(address account, uint256 amount) external payable {
        require(account != address(0), NoAccount());
        require(amount >= least, TooLittle());
        require(msg.value == (address(token) == address(0) ? amount : 0), WrongValue());
        Position storage position = positions[msg.sender];
        require(position.amount == 0 || position.account == account, OtherAccount());
        // What stands behind an account is never less than one position.
        uint256 total = totals[account] + amount;
        require(total <= type(uint96).max, TooMuch());

        position.account = account;
        position.amount += uint96(amount);
        position.until = uint64(block.timestamp + lock);
        _record(account, total);
        emit Staked(msg.sender, account, amount, position.until);
        if (address(token) != address(0)) token.safeTransferFrom(msg.sender, address(this), amount);
    }

    /// @notice Pays all that the caller has staked back, once the lock is over.
    function withdraw() external {
        Position memory position = positions[msg.sender];
        require(position.amount != 0, NothingStaked());
        require(block.timestamp >= position.until, Locked(position.until));

        delete positions[msg.sender];
        _record(position.account, totals[position.account] - position.amount);
        emit Withdrawn(msg.sender, position.account, position.amount);
        if (address(token) != address(0)) {
            token.safeTransfer(msg.sender, position.amount);
        } else {
            (bool paid,) = msg.sender.call{value: position.amount}("");
            require(paid, Unpaid());
        }
    }

    /// @notice How many entries the journal has.
    function entries() external view returns (uint256) {
        return _journal.length;
    }

    /// @notice The journal from an entry on, up to its end or `most` entries.
    function journal(uint256 first, uint256 most) external view returns (Entry[] memory page) {
        uint256 length = _journal.length;
        if (first == 0 || first > length) return page;
        uint256 count = length - first + 1;
        if (count > most) count = most;
        if (count > PAGE) count = PAGE;
        page = new Entry[](count);
        for (uint256 index; index < count; ++index) {
            page[index] = _journal[first - 1 + index];
        }
    }

    function _record(address account, uint256 total) private {
        totals[account] = total;
        _journal.push(Entry(account, uint96(total)));
    }
}
