// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";

contract AddressRegistry is LinkisUpgradeable {
    mapping(bytes32 => address) public addresses;

    event AddressSet(bytes32 indexed key, address value);

    function initialize(address admin, address upgrader, address pauser) external initializer {
        __Linkis_init(admin, upgrader, pauser);
    }

    function set(bytes32 key, address value) external onlyRole(DEFAULT_ADMIN_ROLE) whenNotPaused {
        require(value != address(0), "zero address");
        addresses[key] = value;
        emit AddressSet(key, value);
    }
}
