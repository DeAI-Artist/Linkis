// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {Math} from "@openzeppelin/contracts/utils/math/Math.sol";
import {SafeCast} from "@openzeppelin/contracts/utils/math/SafeCast.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";

/// @title EmissionController
/// @notice How fast rewards may leave the treasury, and how much of that each
/// epoch has to share out.
///
/// The supply is fixed; what grows is the part of it outside the reward
/// treasury. It grows by `annualRateBps` a year, 10% to begin with: evenly
/// within a year, and each year on what the last one ended with, until the
/// treasury's 40% is spent.
///
/// An epoch may share out everything released over the time it covers. The
/// layer one never closes an epoch nobody worked in: the next one covers that
/// time too, so what a day without providers released waits for the first one
/// that serves. Whatever an epoch leaves unspent is `carried` into the next.
///
/// Nothing leaves twice. What an epoch is given is `reserved` for its claims,
/// and every other release has to fit in what is neither spent nor reserved.
contract EmissionController is LinkisUpgradeable {
    bytes32 public constant REWARD_DISTRIBUTOR_ROLE = keccak256("REWARD_DISTRIBUTOR_ROLE");
    bytes32 public constant EPOCH_BUDGET_ROLE = keccak256("EPOCH_BUDGET_ROLE");
    uint256 public constant YEAR = 365 days;
    uint256 public constant BPS = 10_000;
    uint256 public constant DEFAULT_ANNUAL_RATE_BPS = 1_000;

    /// @dev A rate, from when it applies, and what had been released by then.
    struct Schedule {
        uint64 from;
        uint64 rateBps;
        uint256 released;
    }

    uint256 public totalSupply;
    uint256 public rewardCap;
    uint256 public genesisTime;
    /// @notice Everything that has left the treasury.
    uint256 public emitted;
    // Appended.
    /// @notice Given to published epochs and not claimed yet.
    uint256 public reserved;
    /// @notice Left unspent by published epochs, for the next one.
    uint256 public carried;
    Schedule[] private schedules;

    event EmissionRecorded(uint256 amount, uint256 cumulative);
    event AnnualRateSet(uint256 rateBps, uint256 from, uint256 released);
    event EpochReserved(uint64 indexed epochStart, uint64 indexed epochEnd, uint256 budget, uint256 amount);

    function initialize(address admin, address upgrader, address pauser, uint256 supply, uint256 genesis)
        external
        initializer
    {
        _initializeEmission(admin, upgrader, pauser, admin, supply, genesis);
    }

    function initializeWithDistributor(
        address admin,
        address upgrader,
        address pauser,
        address distributor,
        uint256 supply,
        uint256 genesis
    ) external initializer {
        _initializeEmission(admin, upgrader, pauser, distributor, supply, genesis);
    }

    /// @notice Put a controller that ran on the halving schedule onto this one.
    /// What it has already emitted is where the new schedule starts from, and
    /// what the old one would still have allowed is dropped.
    function startSchedule(uint256 from, uint256 rateBps) external reinitializer(2) onlyRole(DEFAULT_ADMIN_ROLE) {
        require(schedules.length == 0 && from != 0, "schedule running");
        _setRate(from, rateBps, emitted);
    }

    /// @notice Change the rate from now on. What has been released stays so.
    function setAnnualRate(uint256 rateBps) external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(block.timestamp >= schedules[schedules.length - 1].from, "schedule not started");
        _setRate(block.timestamp, rateBps, maximumEmissionAt(block.timestamp));
    }

    function annualRateBps() external view returns (uint256) {
        return schedules.length == 0 ? 0 : schedules[schedules.length - 1].rateBps;
    }

    /// @notice Everything the schedule has released by a time.
    function maximumEmissionAt(uint256 timestamp) public view returns (uint256) {
        uint256 count = schedules.length;
        if (count == 0) return 0;
        for (uint256 i = count; i != 0; --i) {
            if (schedules[i - 1].from <= timestamp) return _releasedBy(schedules[i - 1], timestamp);
        }
        return schedules[0].released;
    }

    /// @notice What is released and neither spent nor promised to an epoch.
    function unreserved() public view returns (uint256) {
        return maximumEmissionAt(block.timestamp) - emitted - reserved;
    }

    /// @notice What an epoch over this time has to share out.
    function epochBudget(uint64 epochStart, uint64 epochEnd) public view returns (uint256) {
        uint256 accrued = maximumEmissionAt(epochEnd) - maximumEmissionAt(epochStart) + carried;
        return Math.min(accrued, unreserved());
    }

    /// @notice Set aside what an epoch will pay; the rest of its budget goes to
    /// the next.
    function reserveEpoch(uint64 epochStart, uint64 epochEnd, uint256 amount)
        external
        onlyRole(EPOCH_BUDGET_ROLE)
        whenNotPaused
    {
        uint256 budget = epochBudget(epochStart, epochEnd);
        require(amount <= budget, "epoch budget");
        carried = budget - amount;
        reserved += amount;
        emit EpochReserved(epochStart, epochEnd, budget, amount);
    }

    /// @notice Turn part of what was set aside into an emission about to be
    /// recorded in the same transaction.
    function releaseReserved(uint256 amount) external onlyRole(EPOCH_BUDGET_ROLE) whenNotPaused {
        require(amount <= reserved, "not reserved");
        reserved -= amount;
    }

    function recordEmission(uint256 amount) external onlyRole(REWARD_DISTRIBUTOR_ROLE) whenNotPaused {
        require(amount != 0 && amount <= unreserved(), "emission cap");
        emitted += amount;
        emit EmissionRecorded(amount, emitted);
    }

    function _releasedBy(Schedule memory schedule, uint256 timestamp) private view returns (uint256 released) {
        released = schedule.released;
        uint256 issued = totalSupply - rewardCap + released;
        uint256 elapsed = timestamp - schedule.from;
        for (; elapsed >= YEAR; elapsed -= YEAR) {
            uint256 year = Math.mulDiv(issued, schedule.rateBps, BPS);
            if (year == 0) return released;
            if (year >= rewardCap - released) return rewardCap;
            released += year;
            issued += year;
        }
        uint256 part = Math.mulDiv(issued, schedule.rateBps * elapsed, BPS * YEAR);
        return part >= rewardCap - released ? rewardCap : released + part;
    }

    function _setRate(uint256 from, uint256 rateBps, uint256 released) private {
        require(rateBps <= BPS, "rate above 100%");
        schedules.push(Schedule(SafeCast.toUint64(from), uint64(rateBps), released));
        emit AnnualRateSet(rateBps, from, released);
    }

    function _initializeEmission(
        address admin,
        address upgrader,
        address pauser,
        address distributor,
        uint256 supply,
        uint256 genesis
    ) private {
        __Linkis_init(admin, upgrader, pauser);
        require(distributor != address(0) && supply != 0 && genesis != 0, "invalid config");
        _grantRole(REWARD_DISTRIBUTOR_ROLE, distributor);
        totalSupply = supply;
        rewardCap = Math.mulDiv(supply, 40, 100);
        genesisTime = genesis;
        _setRate(genesis, DEFAULT_ANNUAL_RATE_BPS, 0);
    }
}
