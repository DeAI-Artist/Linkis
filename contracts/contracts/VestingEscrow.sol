// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;
import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";
contract VestingEscrow is LinkisUpgradeable {
    using SafeERC20 for IERC20; bytes32 public constant REWARD_ROOT_ROLE=keccak256("REWARD_ROOT_ROLE"); uint256 public constant DURATION=30 days; IERC20 public token;
    struct Schedule {address beneficiary;uint128 amount;uint128 released;uint64 start;} mapping(bytes32=>Schedule) public schedules;
    function initialize(address admin,address upgrader,address pauser,address rootManager,IERC20 token_) external initializer {__Linkis_init(admin,upgrader,pauser);require(rootManager!=address(0)&&address(token_)!=address(0),"zero address");_grantRole(REWARD_ROOT_ROLE,rootManager);token=token_;}
    function create(bytes32 id,address beneficiary,uint128 amount) external onlyRole(REWARD_ROOT_ROLE) whenNotPaused {require(id!=bytes32(0)&&beneficiary!=address(0)&&amount!=0&&schedules[id].beneficiary==address(0),"invalid schedule");schedules[id]=Schedule(beneficiary,amount,0,uint64(block.timestamp));}
    function vested(bytes32 id,uint256 timestamp) public view returns(uint256){Schedule memory s=schedules[id];if(timestamp<=s.start){return 0;}uint256 elapsed=timestamp-s.start;if(elapsed>=DURATION){return s.amount;}return uint256(s.amount)*elapsed/DURATION;}
    function withdraw(bytes32 id) external {Schedule storage s=schedules[id];require(msg.sender==s.beneficiary,"not beneficiary");uint256 amount=vested(id,block.timestamp)-s.released;require(amount!=0,"nothing vested");s.released+=uint128(amount);token.safeTransfer(msg.sender,amount);}
}
