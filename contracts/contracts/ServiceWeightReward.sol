// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {Math} from "@openzeppelin/contracts/utils/math/Math.sol";
import {IRewardFunction} from "./IRewardFunction.sol";
import {ServiceRegistry} from "./ServiceRegistry.sol";

/// @title ServiceWeightReward
/// @notice Shares an epoch's budget between the provisions completed in it,
/// each by the weight of its service, and pays no provider more than its stake
/// in the network justifies.
///
/// The layer one counts provisions in credits, fewer to a provider that has
/// lately gone missing. The budget is divided over what every provision would
/// be worth in good standing, so what a provider loses by its strikes goes to
/// nobody.
///
/// A provider can ask itself. Work alone therefore proves little, and on a day
/// when almost nobody asks anything, one question would earn all of the day's
/// rewards. What it cannot fake is what it has to lose, so a day never pays a
/// provider more than `dailyReturnBps` of its bond and its locked rewards. What
/// the limit holds back stays in the treasury; others are not paid more for it.
///
/// The coordinators that validated the work get 2% of whatever is paid out for
/// it, by voting power, and the providers the rest.
contract ServiceWeightReward is IRewardFunction {
    uint8 public constant PROVIDER = 1;
    uint8 public constant COORDINATOR = 2;
    uint256 public constant BPS = 10_000;
    uint256 public constant COORDINATOR_SHARE_BPS = 200;

    ServiceRegistry public immutable registry;
    /// @notice The most a day may pay a provider, of what it has at stake.
    uint256 public immutable dailyReturnBps;

    error InvalidFacts();

    constructor(ServiceRegistry registry_, uint256 dailyReturnBps_) {
        require(address(registry_) != address(0) && dailyReturnBps_ != 0 && dailyReturnBps_ <= BPS, "invalid config");
        registry = registry_;
        dailyReturnBps = dailyReturnBps_;
    }

    /// @param totals abi.encode(bytes32[] services, uint256[] credits,
    /// uint256[] full), `full` being the credits the same provisions would have
    /// earned in good standing.
    /// @param shares a provider's facts are abi.encode(bytes32 provider,
    /// bytes32[] services, uint256[] credits); a coordinator's are
    /// abi.encode(bytes32[] services, uint256[] parts), its part of each
    /// service's credits by voting power, in units of 1e-18.
    function rewards(
        uint64 epochStart,
        uint64 epochEnd,
        uint256 budget,
        bytes calldata totals,
        Share[] calldata shares
    ) external view returns (uint256[] memory amounts) {
        (bytes32[] memory services, uint256[] memory rates) = _rates(budget, totals);
        // An epoch that covers idle days still holds one day of work: the layer
        // one ends it with the first day anybody did any.
        uint256 time = Math.min(epochEnd - epochStart, 1 days);
        amounts = new uint256[](shares.length);
        uint256 paid;
        uint256 validated;
        for (uint256 i; i < shares.length; ++i) {
            Share calldata share = shares[i];
            if (share.kind == PROVIDER) {
                (, bytes32[] memory done, uint256[] memory credits) =
                    abi.decode(share.facts, (bytes32, bytes32[], uint256[]));
                uint256 earned = _worth(services, rates, done, credits) * (BPS - COORDINATOR_SHARE_BPS) / BPS;
                amounts[i] = Math.min(earned, Math.mulDiv(share.collateral, dailyReturnBps * time, BPS * 1 days));
                paid += amounts[i];
            } else if (share.kind == COORDINATOR) {
                (bytes32[] memory done, uint256[] memory parts) = abi.decode(share.facts, (bytes32[], uint256[]));
                amounts[i] = _worth(services, rates, done, parts);
                validated += amounts[i];
            } else {
                revert InvalidFacts();
            }
        }
        uint256 pool = paid * COORDINATOR_SHARE_BPS / (BPS - COORDINATOR_SHARE_BPS);
        for (uint256 i; i < shares.length; ++i) {
            if (shares[i].kind == COORDINATOR && validated != 0) amounts[i] = Math.mulDiv(pool, amounts[i], validated);
        }
    }

    /// @dev What one credit of each service is worth, if nothing is held back.
    function _rates(uint256 budget, bytes calldata totals)
        private
        view
        returns (bytes32[] memory services, uint256[] memory rates)
    {
        uint256[] memory credits;
        uint256[] memory full;
        (services, credits, full) = abi.decode(totals, (bytes32[], uint256[], uint256[]));
        if (services.length != credits.length || services.length != full.length) revert InvalidFacts();
        rates = new uint256[](services.length);
        uint256 weighed;
        for (uint256 i; i < services.length; ++i) {
            if (credits[i] > full[i]) revert InvalidFacts();
            rates[i] = registry.weightOf(services[i]);
            weighed += rates[i] * full[i];
        }
        for (uint256 i; i < services.length; ++i) {
            rates[i] = weighed == 0 ? 0 : Math.mulDiv(budget, rates[i], weighed);
        }
    }

    function _worth(
        bytes32[] memory services,
        uint256[] memory rates,
        bytes32[] memory done,
        uint256[] memory quantities
    ) private pure returns (uint256 worth) {
        if (done.length != quantities.length) revert InvalidFacts();
        for (uint256 i; i < done.length; ++i) {
            uint256 at;
            while (at < services.length && services[at] != done[i]) ++at;
            if (at == services.length) revert InvalidFacts();
            worth += rates[at] * quantities[i];
        }
    }
}
