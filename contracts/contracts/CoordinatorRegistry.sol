// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";

contract CoordinatorRegistry is LinkisUpgradeable {
    uint256 public constant GENESIS_COORDINATORS = 5;
    uint256 public constant QUORUM = 4;
    mapping(address => bool) public active;
    uint256 public activeCount;
    mapping(address => bool) public member;
    event CoordinatorStatus(address indexed coordinator, bool active);
    function initialize(address admin,address upgrader,address pauser,address[] calldata initial) external initializer {
        __Linkis_init(admin,upgrader,pauser);
        require(initial.length==GENESIS_COORDINATORS,"five coordinators required");
        for(uint256 i;i<initial.length;i++) { require(!member[initial[i]],"duplicate coordinator"); member[initial[i]]=true; _set(initial[i],true); }
    }
    function setCoordinator(address coordinator,bool enabled) external onlyRole(DEFAULT_ADMIN_ROLE) whenNotPaused { require(member[coordinator]||active[coordinator],"fixed membership"); member[coordinator]=true; _set(coordinator,enabled); }
    function threshold() public pure returns(uint256) { return QUORUM; }
    function quorumAvailable() public view returns(bool) { return activeCount>=QUORUM; }
    function _set(address coordinator,bool enabled) internal { require(coordinator!=address(0),"zero address"); if(active[coordinator]==enabled){return;} active[coordinator]=enabled; enabled?activeCount++:activeCount--; emit CoordinatorStatus(coordinator,enabled); }
}
