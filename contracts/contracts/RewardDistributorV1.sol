// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";
import {RewardTreasury} from "./RewardTreasury.sol";
import {EmissionController} from "./EmissionController.sol";
import {RewardAccounts} from "./RewardAccounts.sol";

/// @notice The only release path for epoch rewards in the production graph.
/// How much a recipient earned is the reward function's business; this contract
/// takes an epoch's rewards from the treasury, holds them to the emission
/// schedule and writes them into their accounts, all in one transaction.
contract RewardDistributorV1 is LinkisUpgradeable {
    bytes32 public constant REWARD_ROOT_ROLE = keccak256("REWARD_ROOT_ROLE");

    RewardTreasury public treasury;
    EmissionController public emissionController;
    /// @notice Where rewards are held until their owners take them.
    /// @dev In the place of the escrow that rewards went to before.
    RewardAccounts public accounts;
    uint256 public providerReleased;
    uint256 public coordinatorReleased;

    event RewardsDistributed(uint256 indexed epochId, uint256 toProviders, uint256 toCoordinators);
    event AccountsSet(address indexed previous, address indexed current);

    function initialize(
        address admin,
        address upgrader,
        address pauser,
        address rootManager,
        RewardTreasury treasury_,
        EmissionController emissionController_,
        RewardAccounts accounts_
    ) external initializer {
        __Linkis_init(admin, upgrader, pauser);
        require(
            rootManager != address(0) && address(treasury_) != address(0)
                && address(emissionController_) != address(0) && address(accounts_) != address(0),
            "invalid configuration"
        );
        require(address(treasury_.token()) != address(0), "reward token not configured");
        require(address(accounts_.token()) == address(treasury_.token()), "reward token mismatch");
        require(treasury_.token().totalSupply() == emissionController_.totalSupply(), "reward supply mismatch");
        require(treasury_.immutableReleaseCap() == emissionController_.rewardCap(), "reward cap mismatch");
        _grantRole(REWARD_ROOT_ROLE, rootManager);
        treasury = treasury_;
        emissionController = emissionController_;
        accounts = accounts_;
    }

    /// @notice Send rewards from now on somewhere else. What the present
    /// contract holds stays there, on its terms.
    function setAccounts(RewardAccounts accounts_) external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(address(accounts_) != address(0), "zero address");
        require(address(accounts_.token()) == address(treasury.token()), "reward token mismatch");
        emit AccountsSet(address(accounts), address(accounts_));
        accounts = accounts_;
    }

    /// @notice Pay out an epoch.
    /// @param earnedAt when the epoch ended, which the accounts release from.
    /// @param toProviders how much of it all goes to providers.
    function distribute(
        uint256 epochId,
        uint64 earnedAt,
        RewardAccounts.Credit[] calldata credits,
        uint256 toProviders
    ) external onlyRole(REWARD_ROOT_ROLE) whenNotPaused {
        uint256 total;
        for (uint256 i; i < credits.length; ++i) {
            total += credits[i].amount;
        }
        require(total != 0 && toProviders <= total, "invalid distribution");
        // Account before interactions. Any downstream revert rolls the
        // counters back with the rest of this transaction.
        providerReleased += toProviders;
        coordinatorReleased += total - toProviders;
        emissionController.recordEmission(total);
        treasury.release(address(accounts), total);
        accounts.credit(credits, earnedAt);
        emit RewardsDistributed(epochId, toProviders, total - toProviders);
    }
}
