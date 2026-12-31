// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {TimelockController} from "@openzeppelin/contracts/governance/TimelockController.sol";

/// @notice Named wrapper that makes the audited OpenZeppelin timelock part of
/// the deterministic Linkis deployment manifest.
contract LinkisTimelock is TimelockController {
    constructor(uint256 delay, address[] memory proposers, address[] memory executors, address bootstrapAdmin)
        TimelockController(delay, proposers, executors, bootstrapAdmin)
    {}
}
