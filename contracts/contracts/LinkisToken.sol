// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {ERC20Permit} from "@openzeppelin/contracts/token/ERC20/extensions/ERC20Permit.sol";
import {Math} from "@openzeppelin/contracts/utils/math/Math.sol";

/// @notice Fixed-supply, deliberately non-upgradeable LINKIS token.
contract LinkisToken is ERC20, ERC20Permit {
    error ZeroAddress();
    error ZeroSupply();
    constructor(uint256 totalSupply_, address rewardTreasury, address remainder) ERC20("Linkis", "LINKIS") ERC20Permit("Linkis") {
        if (rewardTreasury == address(0) || remainder == address(0)) { revert ZeroAddress(); }
        if (totalSupply_ == 0) { revert ZeroSupply(); }
        // mulDiv keeps the exact floor(40%) allocation valid across the full
        // uint256 supply domain; the residual wei always belongs to remainder.
        uint256 rewardPool = Math.mulDiv(totalSupply_, 40, 100);
        _mint(rewardTreasury, rewardPool);
        _mint(remainder, totalSupply_ - rewardPool);
    }
}
