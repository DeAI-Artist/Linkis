// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

/// @notice Turns what the layer one recorded about an epoch into rewards.
///
/// The layer one reports facts: who completed how many provisions of which
/// service, and which seats validated them. What those facts are worth is
/// decided here, by whatever contract governance has installed. Facts reach the
/// function as bytes, so a later layer one can report more of them, and a later
/// function can use them, with no change to the contracts in between.
///
/// An epoch is settled in one call, with everybody's facts and everybody's
/// stake in it at hand, so a function may set one reward against another. It
/// may use all of the budget or part of it. Whatever it does, an epoch is never
/// paid more than its budget.
interface IRewardFunction {
    /// @notice One recipient's part in an epoch.
    struct Share {
        uint8 kind;
        bytes facts;
        /// What the recipient has to lose: for a provider, its bond and its
        /// locked rewards. Nothing for a coordinator, whose stake is weighed
        /// by the layer one.
        uint256 collateral;
    }

    /// @param totals what all the facts add up to, as the seats signed it.
    /// @return amounts what each share is paid, in the same order.
    function rewards(
        uint64 epochStart,
        uint64 epochEnd,
        uint256 budget,
        bytes calldata totals,
        Share[] calldata shares
    ) external view returns (uint256[] memory amounts);
}
