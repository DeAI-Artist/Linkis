// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {Math} from "@openzeppelin/contracts/utils/math/Math.sol";
import {SafeCast} from "@openzeppelin/contracts/utils/math/SafeCast.sol";
import {Hashes} from "@openzeppelin/contracts/utils/cryptography/Hashes.sol";
import {EIP712Upgradeable} from "@openzeppelin/contracts-upgradeable/utils/cryptography/EIP712Upgradeable.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";
import {AttestationVerifier} from "./AttestationVerifier.sol";
import {RewardDistributorV1} from "./RewardDistributorV1.sol";
import {IRewardFunction} from "./IRewardFunction.sol";
import {EmissionController} from "./EmissionController.sol";
import {ProviderRegistry} from "./ProviderRegistry.sol";
import {RewardAccounts} from "./RewardAccounts.sol";

/// @notice Settles the layer one's reward epochs once two thirds of the stake
/// behind it has signed them: prices the work in them by the reward function
/// and writes every reward into its owner's account, all in one transaction.
/// The caller is deliberately permissionless: whoever carries an epoch here
/// pays gas and authorizes nothing.
///
/// An epoch is a Merkle root over facts, not amounts: how many provisions of
/// each service a provider completed, and what part of them each coordinator
/// validated. All of them are handed in with the root, so an epoch is settled
/// whole or not at all and nobody is left to claim. The amounts come from the
/// installed reward function, which governance can replace with any other
/// contract of the same interface.
contract RewardRootManager is LinkisUpgradeable, EIP712Upgradeable {
    uint256 public constant PROTOCOL_VERSION = 1;
    /// @dev Kept because it is part of the deployed ABI, and nothing reads it.
    /// A fixed count was never the rule this chain enforces: the verifier
    /// weighs the stake behind each signer, so four signatures may be a
    /// quorum, a minority, or more than is needed.
    uint256 public constant MINIMUM_SIGNATURES = 4;
    /// @notice Optional governance-maintained identity marker for operational
    /// relayers. It is intentionally not an authorization gate: any account
    /// may submit an independently authorized 4-of-5 attestation.
    bytes32 public constant RELAYER_ROLE = keccak256("RELAYER_ROLE");
    bytes32 private constant REWARD_ROOT_TYPEHASH = keccak256(
        "RewardRoot(uint256 protocolVersion,uint256 sourceNetworkId,uint256 epochId,uint64 epochStart,uint64 epochEnd,bytes32 batchId,bytes32 root,uint256 nonce,uint256 destinationChainId,address destinationContract,uint256 expiry)"
    );

    /// @dev Where rewards were released from before the distributor did it. Kept
    /// for storage layout.
    address private legacyTreasury;
    address private legacyEscrow;
    mapping(bytes32 => bool) public roots;
    /// @dev Which leaves were claimed one by one, before epochs were settled
    /// whole. Kept for storage layout.
    mapping(bytes32 => bool) internal claimed;

    AttestationVerifier public verifier;
    uint256 public sourceNetworkId;
    mapping(uint256 => bool) public nonceUsed;
    mapping(uint256 => bool) public epochUsed;
    mapping(bytes32 => RootMetadata) public rootMetadata;
    // Appended for upgrade-safe V1 deployments that use the coupled release path.
    RewardDistributorV1 public distributor;
    // Appended. The function that prices epochs settled from now on.
    IRewardFunction public rewardFunction;
    /// @dev What epochs were priced with while their rewards waited to be
    /// claimed. Kept for storage layout.
    mapping(bytes32 => Pricing) internal pricing;
    // Appended. Which account a provider's work is paid into, and what it has
    // at stake.
    ProviderRegistry public providers;

    struct Pricing {
        address priced;
        bytes terms;
        uint256 unpaid;
        bool budgeted;
    }

    /// @notice One recipient's leaf in an epoch.
    struct Claim {
        uint8 kind;
        address recipient;
        /// What the reward function is given. A provider's begin with its name.
        bytes facts;
    }

    struct RootAttestation {
        uint256 protocolVersion;
        uint256 sourceNetworkId;
        uint256 epochId;
        uint64 epochStart;
        uint64 epochEnd;
        bytes32 batchId;
        bytes32 root;
        uint256 nonce;
        uint256 destinationChainId;
        address destinationContract;
        uint256 expiry;
    }

    struct RootMetadata {
        uint256 epochId;
        uint64 epochStart;
        uint64 epochEnd;
        bytes32 batchId;
    }

    struct Payout {
        RewardAccounts.Credit[] credits;
        uint256 toProviders;
        uint256 paid;
    }

    event RootPublished(bytes32 indexed root);
    event RootAuthorized(bytes32 indexed root, uint256 indexed epochId, uint256 indexed nonce, address relayer);
    event RewardFunctionSet(address indexed previous, address indexed current);
    event ProvidersSet(address indexed providers);
    event EpochSettled(
        uint256 indexed epochId, bytes32 indexed root, address indexed rewardFunction, uint256 budget, uint256 paid
    );

    /// @notice The kinds of recipient a leaf can name.
    uint8 public constant PROVIDER = 1;
    uint8 public constant COORDINATOR = 2;

    function initializeWithDistributor(
        address admin,
        address upgrader,
        address pauser,
        uint256 sourceNetworkId_,
        AttestationVerifier verifier_,
        RewardDistributorV1 distributor_
    ) external initializer {
        __Linkis_init(admin, upgrader, pauser);
        __EIP712_init("Linkis RewardRootManager", "1");
        require(
            sourceNetworkId_ != 0 && address(verifier_) != address(0) && address(distributor_) != address(0),
            "invalid initialization"
        );
        sourceNetworkId = sourceNetworkId_;
        verifier = verifier_;
        distributor = distributor_;
    }

    /// @notice Install the logic that turns epochs into rewards. It may be any
    /// contract: weights, limits, reviews, anything the facts allow.
    function setRewardFunction(IRewardFunction rewardFunction_) external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(address(rewardFunction_).code.length != 0, "no reward function");
        emit RewardFunctionSet(address(rewardFunction), address(rewardFunction_));
        rewardFunction = rewardFunction_;
    }

    /// @notice Name the registry that providers' accounts and stakes are in.
    function setProviders(ProviderRegistry providers_) external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(address(providers_).code.length != 0, "no provider registry");
        providers = providers_;
        emit ProvidersSet(address(providers_));
    }

    /// @notice Publish an epoch and pay everybody in it.
    /// @param totals what the epoch's facts add up to, for the reward function.
    /// The attestation commits to it as its batch id, so whoever carries the
    /// epoch here cannot state other totals than the ones that were signed.
    /// @param claims every leaf under the root, in the order it was built from.
    function publish(
        RootAttestation calldata attestation,
        bytes[] calldata signatures,
        bytes calldata totals,
        Claim[] calldata claims
    ) external whenNotPaused {
        require(attestation.protocolVersion == PROTOCOL_VERSION, "wrong protocol version");
        require(attestation.sourceNetworkId == sourceNetworkId, "wrong source network");
        require(
            attestation.epochId != 0 && attestation.epochEnd > attestation.epochStart
                && attestation.batchId != bytes32(0) && attestation.root != bytes32(0) && attestation.nonce != 0,
            "invalid reward root"
        );
        require(
            attestation.destinationChainId == block.chainid && attestation.destinationContract == address(this),
            "wrong destination"
        );
        require(attestation.epochEnd <= block.timestamp, "epoch not over");
        require(attestation.expiry > block.timestamp, "expired");
        require(!roots[attestation.root], "root replay");
        require(!nonceUsed[attestation.nonce], "nonce replay");
        require(!epochUsed[attestation.epochId], "epoch replay");
        require(signatures.length != 0, "no signatures");
        require(attestation.batchId == keccak256(totals), "wrong totals");
        require(attestation.root == rootOf(attestation.epochId, claims), "wrong claims");
        require(verifier.verify(_attestationDigest(attestation), signatures), "invalid quorum");

        roots[attestation.root] = true;
        nonceUsed[attestation.nonce] = true;
        epochUsed[attestation.epochId] = true;
        emit RootPublished(attestation.root);
        emit RootAuthorized(attestation.root, attestation.epochId, attestation.nonce, msg.sender);
        _settle(attestation, totals, claims);
    }

    /// @dev Price an epoch and pay it out. What it leaves of its budget stays
    /// in the treasury.
    function _settle(RootAttestation calldata attestation, bytes calldata totals, Claim[] calldata claims) private {
        EmissionController emission = distributor.emissionController();
        uint256 budget = _budget(emission, attestation.epochStart, attestation.epochEnd);
        Payout memory payout = _price(attestation, budget, totals, claims);
        require(payout.paid <= budget, "epoch budget");
        emission.reserveEpoch(attestation.epochStart, attestation.epochEnd, payout.paid);
        _pay(attestation.epochId, attestation.epochEnd, payout);
        emit EpochSettled(attestation.epochId, attestation.root, address(rewardFunction), budget, payout.paid);
    }

    function _price(
        RootAttestation calldata attestation,
        uint256 budget,
        bytes calldata totals,
        Claim[] calldata claims
    ) private view returns (Payout memory) {
        require(address(rewardFunction) != address(0), "no reward function");
        (bytes32[] memory accounts, IRewardFunction.Share[] memory shares) = _shares(claims, attestation.epochEnd);
        uint256[] memory amounts =
            rewardFunction.rewards(attestation.epochStart, attestation.epochEnd, budget, totals, shares);
        require(amounts.length == claims.length, "wrong rewards");
        return _payout(claims, accounts, amounts);
    }

    /// @dev What the schedule released over the time an epoch covers, and no
    /// more: what earlier epochs left is not added to it, so a day never pays
    /// out more than the days it covers released.
    function _budget(EmissionController emission, uint64 epochStart, uint64 epochEnd) private view returns (uint256) {
        uint256 released = emission.maximumEmissionAt(epochEnd) - emission.maximumEmissionAt(epochStart);
        return Math.min(released, emission.epochBudget(epochStart, epochEnd));
    }

    /// @dev Whose account each claim goes to, and what the reward function is
    /// told about it.
    function _shares(Claim[] calldata claims, uint64 epochEnd)
        internal
        view
        returns (bytes32[] memory accounts, IRewardFunction.Share[] memory shares)
    {
        accounts = new bytes32[](claims.length);
        shares = new IRewardFunction.Share[](claims.length);
        for (uint256 i; i < claims.length; ++i) {
            Claim calldata claim = claims[i];
            shares[i].kind = claim.kind;
            shares[i].facts = claim.facts;
            if (claim.kind == PROVIDER) {
                (accounts[i], shares[i].collateral) = providers.standing(bytes32(claim.facts[:32]), epochEnd);
            }
            // A coordinator, or a provider whose bond has been paid back since
            // and that answers for nothing any more.
            if (accounts[i] == bytes32(0)) accounts[i] = bytes32(uint256(uint160(claim.recipient)));
        }
    }

    /// @dev The rewards that come to something, as the accounts take them.
    function _payout(Claim[] calldata claims, bytes32[] memory accounts, uint256[] memory amounts)
        internal
        pure
        returns (Payout memory payout)
    {
        RewardAccounts.Credit[] memory credits = new RewardAccounts.Credit[](claims.length);
        uint256 count;
        for (uint256 i; i < claims.length; ++i) {
            if (amounts[i] == 0) continue;
            credits[count++] = RewardAccounts.Credit(accounts[i], claims[i].recipient, SafeCast.toUint128(amounts[i]));
            payout.paid += amounts[i];
            if (claims[i].kind == PROVIDER) payout.toProviders += amounts[i];
        }
        assembly ("memory-safe") {
            mstore(credits, count)
        }
        payout.credits = credits;
    }

    /// @dev Pay what has been reserved.
    function _pay(uint256 epochId, uint64 earnedAt, Payout memory payout) internal {
        if (payout.paid == 0) return;
        distributor.emissionController().releaseReserved(payout.paid);
        distributor.distribute(epochId, earnedAt, payout.credits, payout.toProviders);
    }

    function _attestationDigest(RootAttestation calldata attestation) private view returns (bytes32) {
        bytes32 structHash = keccak256(
            abi.encode(
                REWARD_ROOT_TYPEHASH,
                attestation.protocolVersion,
                attestation.sourceNetworkId,
                attestation.epochId,
                attestation.epochStart,
                attestation.epochEnd,
                attestation.batchId,
                attestation.root,
                attestation.nonce,
                attestation.destinationChainId,
                attestation.destinationContract,
                attestation.expiry
            )
        );
        return _hashTypedDataV4(structHash);
    }

    /// @notice The leaf for one recipient's facts in one epoch.
    function leaf(uint256 epochId, uint8 kind, address recipient, bytes calldata facts)
        public
        view
        returns (bytes32)
    {
        return keccak256(
            bytes.concat(
                keccak256(
                    abi.encode(sourceNetworkId, block.chainid, address(this), epochId, kind, recipient, facts)
                )
            )
        );
    }

    /// @notice The root over an epoch's claims.
    /// @dev Built as the layer one builds it: neighbours are hashed together in
    /// order of value, and one without a neighbour with itself. A list that
    /// repeats its end would make the same root as the one without the
    /// repetition, and pay it twice, so equal neighbours are refused.
    function rootOf(uint256 epochId, Claim[] calldata claims) public view returns (bytes32) {
        uint256 count = claims.length;
        require(count != 0, "no claims");
        bytes32[] memory level = new bytes32[](count);
        for (uint256 i; i < count; ++i) {
            level[i] = leaf(epochId, claims[i].kind, claims[i].recipient, claims[i].facts);
        }
        while (count > 1) {
            uint256 next;
            for (uint256 i; i < count; i += 2) {
                bool paired = i + 1 < count;
                require(!paired || level[i] != level[i + 1], "repeated claim");
                level[next++] = Hashes.commutativeKeccak256(level[i], level[paired ? i + 1 : i]);
            }
            count = next;
        }
        return level[0];
    }
}
