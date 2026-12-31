// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";

contract TextGenerationPolicy is LinkisUpgradeable {
    uint256 public bandwidthPerRequest;

    event BandwidthPerRequestSet(uint256 previousUnits, uint256 newUnits);

    function initialize(address admin, address upgrader, address pauser, uint256 units) external initializer {
        __Linkis_init(admin, upgrader, pauser);
        require(units != 0, "zero units");
        bandwidthPerRequest = units;
        emit BandwidthPerRequestSet(0, units);
    }

    function setBandwidthPerRequest(uint256 units) external onlyRole(DEFAULT_ADMIN_ROLE) whenNotPaused {
        require(units != 0, "zero units");
        uint256 previous = bandwidthPerRequest;
        bandwidthPerRequest = units;
        emit BandwidthPerRequestSet(previous, units);
    }
}
