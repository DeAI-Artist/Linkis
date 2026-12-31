// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";

/// @title ServiceRegistry
/// @notice The kinds of service the network pays for, and what one provision
/// of each is worth next to the others.
///
/// A service id is its name written as a short string (chat, image, video), so
/// it reads the same here and on the layer one. Its weight is how many times
/// the base reward one provision earns: a video costs far more to make than a
/// chat answer, and is paid accordingly.
contract ServiceRegistry is LinkisUpgradeable {
    bytes32 public constant SERVICE_MANAGER_ROLE = keccak256("SERVICE_MANAGER_ROLE");
    uint256 public constant MAX_WEIGHT = 1_000_000;

    struct Service {
        bytes32 schemaHash;
        bool active;
    }

    mapping(bytes32 => Service) public services;
    // Appended for upgrade safety.
    mapping(bytes32 => uint256) public weightOf;
    bytes32[] private weighted;

    event ServiceSet(bytes32 indexed id, bytes32 schemaHash, bool active);
    event ServiceWeightSet(bytes32 indexed id, uint256 previous, uint256 current);

    function initialize(address admin, address upgrader, address pauser, address manager) external initializer {
        __Linkis_init(admin, upgrader, pauser);
        require(manager != address(0), "zero manager");
        _grantRole(SERVICE_MANAGER_ROLE, manager);
    }

    function setService(bytes32 id, bytes32 schemaHash, bool active)
        external
        onlyRole(SERVICE_MANAGER_ROLE)
        whenNotPaused
    {
        _set(id, schemaHash, active);
    }

    /// @notice Register a service together with its reward weight.
    /// @dev Weights decide how rewards are divided, so they are governance's to
    /// set, not the service manager's. A weight of zero stops a service earning
    /// from the next epoch that is published; epochs already published keep the
    /// rates they were published with.
    function registerService(bytes32 id, bytes32 schemaHash, uint256 weight)
        external
        onlyRole(DEFAULT_ADMIN_ROLE)
        whenNotPaused
    {
        _set(id, schemaHash, true);
        _setWeight(id, weight);
    }

    function setWeight(bytes32 id, uint256 weight) external onlyRole(DEFAULT_ADMIN_ROLE) whenNotPaused {
        require(services[id].schemaHash != bytes32(0), "unknown service");
        _setWeight(id, weight);
    }

    /// @notice Whether a provider may offer this service.
    function isActive(bytes32 id) external view returns (bool) {
        return services[id].active;
    }

    /// @notice Every service that has ever been given a weight.
    function serviceIds() external view returns (bytes32[] memory) {
        return weighted;
    }

    function _set(bytes32 id, bytes32 schemaHash, bool active) private {
        require(id != bytes32(0) && schemaHash != bytes32(0), "invalid service");
        services[id] = Service(schemaHash, active);
        emit ServiceSet(id, schemaHash, active);
    }

    function _setWeight(bytes32 id, uint256 weight) private {
        require(weight <= MAX_WEIGHT, "weight too large");
        uint256 previous = weightOf[id];
        if (previous == 0) {
            bool known;
            for (uint256 i; i < weighted.length; ++i) {
                if (weighted[i] == id) known = true;
            }
            if (!known) weighted.push(id);
        }
        weightOf[id] = weight;
        emit ServiceWeightSet(id, previous, weight);
    }
}
