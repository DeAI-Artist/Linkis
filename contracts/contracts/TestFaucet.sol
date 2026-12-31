// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";

/// @dev The two things the faucet asks of the stake vault.
interface IStakeGrants {
    function MIN_LOCK() external view returns (uint256);
    function stakeFor(address account, uint256 amount, uint256 duration) external;
}

/// @notice Treasury-funded faucet that exists only in explicitly enabled test profiles.
/// @dev It gives in two ways. claim hands tokens to anyone who asks, as often
/// as they ask, and can be shut. grant stakes a fixed amount for an account
/// that has never had one, once; only the faucet's own service may call it,
/// because telling people apart takes more than an address, which costs
/// nothing to make.
contract TestFaucet is LinkisUpgradeable {
    using SafeERC20 for IERC20;

    bytes32 public constant GRANTER_ROLE = keccak256("GRANTER_ROLE");

    IERC20 public token;
    uint256 public maxClaim;
    bool public enabled;
    // Appended for upgrade safety.
    IStakeGrants public vault;
    uint256 public grantAmount;
    mapping(address => bool) public granted;

    event FaucetClaimed(address indexed recipient, uint256 amount, address indexed caller);
    event ClaimsEnabled(bool enabled);
    event GrantsConfigured(address indexed vault, uint256 amount);
    event FaucetGranted(address indexed account, uint256 amount);

    function initialize(
        address admin,
        address upgrader,
        address pauser,
        IERC20 token_,
        uint256 maxClaim_,
        bool enabled_
    ) external initializer {
        __Linkis_init(admin, upgrader, pauser);
        require(address(token_) != address(0) && maxClaim_ != 0, "invalid config");
        token = token_;
        maxClaim = maxClaim_;
        enabled = enabled_;
    }

    function claim(address recipient, uint256 amount) external whenNotPaused {
        require(enabled, "faucet disabled");
        require(recipient != address(0) && amount != 0 && amount <= maxClaim, "invalid claim");
        token.safeTransfer(recipient, amount);
        emit FaucetClaimed(recipient, amount, msg.sender);
    }

    /// @notice Opens or shuts claim. grant does not depend on it.
    function setEnabled(bool enabled_) external onlyRole(DEFAULT_ADMIN_ROLE) {
        enabled = enabled_;
        emit ClaimsEnabled(enabled_);
    }

    /// @notice Sets the vault grants are staked in and what each one is; zero
    /// stops them.
    function configureGrants(IStakeGrants vault_, uint256 amount) external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(address(vault_) != address(0), "invalid config");
        vault = vault_;
        grantAmount = amount;
        emit GrantsConfigured(address(vault_), amount);
    }

    /// @notice Stakes the grant for an account's first position, once ever.
    function grant(address account) external whenNotPaused onlyRole(GRANTER_ROLE) {
        require(grantAmount != 0, "grants disabled");
        require(!granted[account], "already granted");
        granted[account] = true;
        token.forceApprove(address(vault), grantAmount);
        vault.stakeFor(account, grantAmount, vault.MIN_LOCK());
        emit FaucetGranted(account, grantAmount);
    }
}
