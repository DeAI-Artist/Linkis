// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;
import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";
contract RewardTreasury is LinkisUpgradeable {
    using SafeERC20 for IERC20;
    bytes32 public constant REWARD_ROOT_ROLE = keccak256("REWARD_ROOT_ROLE");
    IERC20 public token;
    uint256 public immutableReleaseCap;
    uint256 public released;

    event TokenConfigured(address indexed token);

    function initialize(
        address admin,
        address upgrader,
        address pauser,
        address distributor,
        IERC20 token_,
        uint256 cap
    ) external initializer {
        _initializeTreasury(admin, upgrader, pauser, distributor, cap);
        _configureToken(token_);
    }

    /// @dev Breaks the token/treasury address cycle while still atomically
    /// initializing the proxy. configureToken remains admin-only and one-shot.
    function initializeBootstrap(address admin, address upgrader, address pauser, address distributor, uint256 cap)
        external
        initializer
    {
        _initializeTreasury(admin, upgrader, pauser, distributor, cap);
    }

    function configureToken(IERC20 token_) external onlyRole(DEFAULT_ADMIN_ROLE) whenNotPaused {
        _configureToken(token_);
    }

    function release(address recipient, uint256 amount) external onlyRole(REWARD_ROOT_ROLE) whenNotPaused {
        require(address(token) != address(0), "token not configured");
        require(recipient != address(0) && amount != 0, "invalid release");
        require(released + amount <= immutableReleaseCap, "reward cap");
        released += amount;
        token.safeTransfer(recipient, amount);
    }

    function _initializeTreasury(
        address admin,
        address upgrader,
        address pauser,
        address distributor,
        uint256 cap
    ) private {
        __Linkis_init(admin, upgrader, pauser);
        require(distributor != address(0) && cap != 0, "invalid config");
        _grantRole(REWARD_ROOT_ROLE, distributor);
        immutableReleaseCap = cap;
    }

    function _configureToken(IERC20 token_) private {
        require(address(token) == address(0) && address(token_) != address(0), "invalid token");
        token = token_;
        emit TokenConfigured(address(token_));
    }
}
