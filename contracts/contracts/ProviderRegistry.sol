// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";
import {RewardAccounts} from "./RewardAccounts.sol";
import {ServiceRegistry} from "./ServiceRegistry.sol";
import {IStakeAttestationVerifier} from "./StakeVault.sol";

/// @title ProviderRegistry
/// @notice Where a service provider joins and leaves the network.
///
/// Joining locks a bond of LINKIS and states the provider's metadata; it is one
/// transaction and needs nobody's permission. Leaving is another: the provider
/// stops being offered work at once and its bond can be taken back
/// UNBONDING_PERIOD later. Going missing never costs the bond: that is dealt
/// with on the layer one, by what work a provider is given and what that work
/// earns. Only a proven lie about the work does, see penalize.
///
/// The layer one follows this contract through a list of changes. Every change
/// to a provider appends its id, so a reader that has seen the first N entries
/// asks for what comes after N and is told the present state of every provider
/// those entries name. That is exhaustive -- a departure cannot be left out --
/// and costs one call whether there are ten providers or ten thousand.
contract ProviderRegistry is LinkisUpgradeable {
    using SafeERC20 for IERC20;

    bytes32 public constant SERVICE_MANAGER_ROLE = keccak256("SERVICE_MANAGER_ROLE");
    uint64 public constant UNBONDING_PERIOD = 7 days;
    uint256 public constant MAX_SERVICES = 16;

    /// @dev The record this contract kept when an administrator listed
    /// providers by hand. Kept for storage layout; nothing writes it any more.
    struct LegacyProvider {
        address operator;
        address rewardAddress;
        bytes32 metadataHash;
        bool active;
    }

    mapping(bytes32 => LegacyProvider) private legacyProviders;

    // Appended for upgrade safety.
    struct Provider {
        address operator;
        /// Numbers each registration. A provider that leaves and comes back is
        /// a new registration, with none of the old one's history.
        uint64 registration;
        /// When a leaving provider's bond can be taken back; zero if it is not
        /// leaving.
        uint64 withdrawableAt;
        address rewardAddress;
        uint256 bond;
        /// The ed25519 key that signs the provider's heartbeats and completed
        /// work on the layer one. It can do nothing here.
        bytes32 serviceKey;
        bytes32 metadataHash;
        bytes32[] services;
    }

    /// @notice One provider as the layer one reads it.
    struct ProviderView {
        bytes32 id;
        address operator;
        uint64 registration;
        bool leaving;
        address rewardAddress;
        uint256 bond;
        bytes32 serviceKey;
        bytes32 metadataHash;
        bytes32[] services;
    }

    IERC20 public token;
    ServiceRegistry public serviceRegistry;
    uint256 public minimumBond;
    uint256 public totalBonded;
    uint64 public registrations;
    mapping(bytes32 => Provider) private registered;
    bytes32[] private changes;
    /// @dev The length of the change list just after a provider's latest entry,
    /// so an older entry can be told from the one that counts.
    mapping(bytes32 => uint256) private latestChange;

    // Appended. Penalties.
    //
    // A provider reports how many tokens a request took, and is paid by them.
    // The client can challenge the count; the layer one's seats count again
    // and vote. A provider they find to have counted too much loses part of
    // its bond here, on their signatures: the same two thirds of the stake
    // that a cashout or a freeze takes.
    IStakeAttestationVerifier public verifier;
    /// @notice Where what is taken goes, less the challenger's reward.
    address public treasury;
    /// @notice Which penalties have been carried out, by their evidence: the
    /// layer one's hash of the request that was challenged.
    mapping(bytes32 => bool) public penalized;

    // Appended. What a provider has earned and not been let have yet answers
    // for its work before its bond does, so a fine need not stop it from
    // working, and one with more to lose loses more by lying.
    RewardAccounts public rewardAccounts;
    /// @dev When each name's present registration was made. Zero for those made
    /// before this was kept.
    mapping(bytes32 => uint64) private registeredAt;

    /// @notice One penalty, as the seats sign it.
    struct Penalty {
        bytes32 id;
        /// The registration that did it. A name that left and came back is not
        /// answerable for what the one before it did.
        uint64 registration;
        /// What to take, or all there is if that is less.
        uint256 amount;
        /// The client that challenged, and its share of what is taken.
        address claimant;
        uint16 rewardBps;
        bytes32 evidence;
    }

    /// @notice The most a challenger can be given. A provider can challenge
    /// itself through a wallet of its own; at a tenth, that is no way to get a
    /// bond out before UNBONDING_PERIOD.
    uint16 public constant MAX_REWARD_BPS = 1000;
    bytes32 private constant DOMAIN_TYPEHASH =
        keccak256("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)");
    bytes32 public constant PENALTY_TYPEHASH = keccak256(
        "Penalty(bytes32 id,uint64 registration,uint256 amount,address claimant,uint16 rewardBps,bytes32 evidence)"
    );
    string public constant PENALTY_DOMAIN_NAME = "Linkis ProviderRegistry";
    string public constant PENALTY_DOMAIN_VERSION = "1";

    event StakingConfigured(address indexed token, address indexed serviceRegistry, uint256 minimumBond);
    event MinimumBondSet(uint256 previous, uint256 current);
    event ProviderRegistered(
        bytes32 indexed id, address indexed operator, uint64 registration, address rewardAddress, uint256 bond
    );
    event ProviderUpdated(bytes32 indexed id, address rewardAddress, bytes32 serviceKey, bytes32 metadataHash);
    event BondAdded(bytes32 indexed id, uint256 amount, uint256 bond);
    event ProviderDeregistered(bytes32 indexed id, uint256 bond, uint64 withdrawableAt);
    event BondWithdrawn(bytes32 indexed id, address indexed operator, uint256 amount);
    event PenaltiesConfigured(address indexed verifier, address indexed treasury);
    event RewardAccountsSet(address indexed accounts);
    event ProviderPenalized(
        bytes32 indexed id, bytes32 indexed evidence, address indexed claimant, uint256 taken, uint256 reward, uint256 bond
    );

    error NotConfigured();
    error InvalidProvider();
    error InvalidService(bytes32 id);
    error ProviderExists();
    error NotOperator();
    error BondTooSmall(uint256 bond, uint256 minimum);
    error Leaving();
    error StillBonded(uint64 withdrawableAt);
    error InvalidPenalty();
    error AlreadyPenalized();
    error NotAttested();

    function initialize(address admin, address upgrader, address pauser, address manager) external initializer {
        __Linkis_init(admin, upgrader, pauser);
        require(manager != address(0), "zero manager");
        _grantRole(SERVICE_MANAGER_ROLE, manager);
    }

    /// @notice Name the token bonds are held in and the services on offer.
    function configureStaking(IERC20 token_, ServiceRegistry serviceRegistry_, uint256 minimumBond_)
        external
        reinitializer(2)
        onlyRole(DEFAULT_ADMIN_ROLE)
    {
        require(address(token_) != address(0) && address(serviceRegistry_) != address(0), "zero address");
        require(minimumBond_ != 0, "zero bond");
        token = token_;
        serviceRegistry = serviceRegistry_;
        minimumBond = minimumBond_;
        emit StakingConfigured(address(token_), address(serviceRegistry_), minimumBond_);
    }

    /// @notice Set what a new provider has to lock. Providers already here keep
    /// the bond they joined with.
    function setMinimumBond(uint256 minimumBond_) external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(minimumBond_ != 0, "zero bond");
        emit MinimumBondSet(minimumBond, minimumBond_);
        minimumBond = minimumBond_;
    }

    /// @notice Join as a provider: lock `bond` and state what is offered.
    /// @param id a name of 3 to 31 characters out of a-z, 0-9 and '-', written
    /// as a short string. It is the provider's name on both chains.
    function register(
        bytes32 id,
        address rewardAddress,
        bytes32 serviceKey,
        bytes32 metadataHash,
        bytes32[] calldata services,
        uint256 bond
    ) external whenNotPaused {
        if (address(token) == address(0)) revert NotConfigured();
        if (registered[id].operator != address(0)) revert ProviderExists();
        if (bond < minimumBond) revert BondTooSmall(bond, minimumBond);
        _checkName(id);
        Provider storage provider = registered[id];
        provider.operator = msg.sender;
        provider.registration = ++registrations;
        registeredAt[id] = uint64(block.timestamp);
        provider.bond = bond;
        totalBonded += bond;
        _describe(provider, rewardAddress, serviceKey, metadataHash, services);
        _changed(id);
        token.safeTransferFrom(msg.sender, address(this), bond);
        emit ProviderRegistered(id, msg.sender, provider.registration, rewardAddress, bond);
    }

    /// @notice Change a provider's metadata. Its bond and history stay.
    function update(
        bytes32 id,
        address rewardAddress,
        bytes32 serviceKey,
        bytes32 metadataHash,
        bytes32[] calldata services
    ) external whenNotPaused {
        Provider storage provider = _operated(id);
        if (provider.withdrawableAt != 0) revert Leaving();
        _describe(provider, rewardAddress, serviceKey, metadataHash, services);
        _changed(id);
        emit ProviderUpdated(id, rewardAddress, serviceKey, metadataHash);
    }

    /// @notice Lock more behind a provider.
    function addBond(bytes32 id, uint256 amount) external whenNotPaused {
        Provider storage provider = _operated(id);
        if (provider.withdrawableAt != 0) revert Leaving();
        require(amount != 0, "zero bond");
        provider.bond += amount;
        totalBonded += amount;
        _changed(id);
        token.safeTransferFrom(msg.sender, address(this), amount);
        emit BondAdded(id, amount, provider.bond);
    }

    /// @notice Leave. No more work is given out as soon as the layer one reads
    /// this, the history kept there is dropped, and the whole bond can be taken
    /// back UNBONDING_PERIOD from now. It cannot be undone.
    function deregister(bytes32 id) external whenNotPaused {
        Provider storage provider = _operated(id);
        if (provider.withdrawableAt != 0) revert Leaving();
        uint64 until = uint64(block.timestamp) + UNBONDING_PERIOD;
        provider.withdrawableAt = until;
        _changed(id);
        emit ProviderDeregistered(id, provider.bond, until);
    }

    /// @notice Take back the whole bond of a provider that left.
    function withdraw(bytes32 id) external whenNotPaused {
        Provider storage provider = _operated(id);
        uint64 until = provider.withdrawableAt;
        if (until == 0 || block.timestamp < until) revert StillBonded(until);
        uint256 amount = provider.bond;
        // The name is free again, and whoever takes it starts from nothing.
        // Nothing is appended to the list of changes: the layer one dropped
        // this registration when it read the departure.
        delete registered[id];
        totalBonded -= amount;
        token.safeTransfer(msg.sender, amount);
        emit BondWithdrawn(id, msg.sender, amount);
    }

    /// @notice Name who weighs the seats' signatures and where penalties go.
    function configurePenalties(IStakeAttestationVerifier verifier_, address treasury_)
        external
        onlyRole(DEFAULT_ADMIN_ROLE)
    {
        require(address(verifier_) != address(0) && treasury_ != address(0), "zero address");
        verifier = verifier_;
        treasury = treasury_;
        emit PenaltiesConfigured(address(verifier_), treasury_);
    }

    /// @notice Name the contract that providers' rewards are held in.
    function configureRewards(RewardAccounts accounts) external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(address(accounts) != address(0), "zero address");
        rewardAccounts = accounts;
        emit RewardAccountsSet(address(accounts));
    }

    /// @notice The reward account of one registration. A name that is given up
    /// and taken again comes with a new account.
    function rewardAccountOf(bytes32 id, uint64 registration) public pure returns (bytes32) {
        return keccak256(abi.encode(id, registration));
    }

    /// @notice Where what a provider earned by a time goes, and what it has to
    /// lose: its bond, and its rewards that are still locked.
    /// @return account zero if the provider that earned it is gone and its bond
    /// paid back. Whoever has the name now registered later than that: a bond
    /// is paid back a week after its provider stopped working.
    function standing(bytes32 id, uint64 earnedAt) external view returns (bytes32 account, uint256 collateral) {
        Provider storage provider = registered[id];
        if (provider.operator == address(0) || registeredAt[id] >= earnedAt) return (0, 0);
        account = rewardAccountOf(id, provider.registration);
        collateral = provider.bond + rewardAccounts.lockedOf(account);
    }

    /// @notice The EIP-712 digest the layer one's seats sign for a penalty.
    function penaltyDigest(Penalty calldata penalty) public view returns (bytes32) {
        bytes32 domain = keccak256(abi.encode(
            DOMAIN_TYPEHASH,
            keccak256(bytes(PENALTY_DOMAIN_NAME)),
            keccak256(bytes(PENALTY_DOMAIN_VERSION)),
            block.chainid,
            address(this)
        ));
        bytes32 structHash = keccak256(abi.encode(
            PENALTY_TYPEHASH, penalty.id, penalty.registration, penalty.amount, penalty.claimant, penalty.rewardBps,
            penalty.evidence
        ));
        return keccak256(abi.encodePacked("\x19\x01", domain, structHash));
    }

    /// @notice Take what the seats have judged from a provider: from its locked
    /// rewards first, and from its bond what those do not cover.
    /// @dev Permissionless: the signatures are the authorisation, and whoever
    /// carries them only pays the gas. A provider that is leaving still
    /// answers until its bond is paid out, which is what the wait is for. A
    /// provider left with less than the minimum gets no more work until it
    /// adds to its bond.
    function penalize(Penalty calldata penalty, bytes[] calldata signatures) external whenNotPaused {
        IStakeAttestationVerifier held = verifier;
        if (address(held) == address(0)) revert NotConfigured();
        if (
            penalty.evidence == bytes32(0) || penalty.amount == 0 || penalty.claimant == address(0)
                || penalty.rewardBps > MAX_REWARD_BPS
        ) revert InvalidPenalty();
        if (penalized[penalty.evidence]) revert AlreadyPenalized();
        Provider storage provider = registered[penalty.id];
        if (provider.operator == address(0) || provider.registration != penalty.registration) revert InvalidProvider();
        if (!held.verify(penaltyDigest(penalty), signatures)) revert NotAttested();
        penalized[penalty.evidence] = true;
        uint256 taken;
        if (address(rewardAccounts) != address(0)) {
            taken = rewardAccounts.forfeit(rewardAccountOf(penalty.id, penalty.registration), penalty.amount);
        }
        uint256 fromBond = penalty.amount - taken < provider.bond ? penalty.amount - taken : provider.bond;
        provider.bond -= fromBond;
        totalBonded -= fromBond;
        taken += fromBond;
        // Also when the bond is untouched: the layer one has counted the fine
        // against it, and learns here that it still stands.
        _changed(penalty.id);
        uint256 reward = taken * penalty.rewardBps / 10_000;
        if (reward != 0) token.safeTransfer(penalty.claimant, reward);
        if (taken != reward) token.safeTransfer(treasury, taken - reward);
        emit ProviderPenalized(penalty.id, penalty.evidence, penalty.claimant, taken, reward, provider.bond);
    }

    function providers(bytes32 id) external view returns (Provider memory) {
        return registered[id];
    }

    /// @notice How many changes there have been.
    function changeCount() external view returns (uint256) {
        return changes.length;
    }

    /// @notice The present state of every provider named by the changes after
    /// the first `from`, reading at most `limit` of them.
    /// @return upTo how many changes the caller has now seen
    /// @return views each named provider once, in the order of its latest change
    function changesSince(uint256 from, uint256 limit)
        external
        view
        returns (uint256 upTo, ProviderView[] memory views)
    {
        uint256 count = changes.length;
        if (from >= count) return (count, new ProviderView[](0));
        upTo = limit > count - from ? count : from + limit;
        uint256 named;
        for (uint256 i = from; i < upTo; ++i) {
            if (_counts(i, upTo)) ++named;
        }
        views = new ProviderView[](named);
        uint256 next;
        for (uint256 i = from; i < upTo; ++i) {
            if (!_counts(i, upTo)) continue;
            bytes32 id = changes[i];
            Provider storage p = registered[id];
            // A provider that left and has taken its bond back reads as one
            // that is leaving: to the layer one the two are the same.
            views[next++] = ProviderView(
                id, p.operator, p.registration, p.withdrawableAt != 0 || p.operator == address(0),
                p.rewardAddress, p.bond, p.serviceKey, p.metadataHash, p.services
            );
        }
    }

    /// @dev Whether entry i is the one to report its provider under: its latest
    /// of all, or, when a later entry lies past this page, still this one, so
    /// that no page ever leaves out a provider it names.
    function _counts(uint256 i, uint256 upTo) private view returns (bool) {
        uint256 latest = latestChange[changes[i]];
        if (latest == i + 1) return true;
        if (latest <= upTo) return false;
        for (uint256 j = i + 1; j < upTo; ++j) {
            if (changes[j] == changes[i]) return false;
        }
        return true;
    }

    function _operated(bytes32 id) private view returns (Provider storage provider) {
        provider = registered[id];
        if (provider.operator != msg.sender) revert NotOperator();
    }

    function _changed(bytes32 id) private {
        changes.push(id);
        latestChange[id] = changes.length;
    }

    function _describe(
        Provider storage provider,
        address rewardAddress,
        bytes32 serviceKey,
        bytes32 metadataHash,
        bytes32[] calldata services
    ) private {
        if (rewardAddress == address(0) || serviceKey == bytes32(0) || metadataHash == bytes32(0)) {
            revert InvalidProvider();
        }
        if (services.length == 0 || services.length > MAX_SERVICES) revert InvalidProvider();
        for (uint256 i; i < services.length; ++i) {
            // Increasing order is how a repeated service is refused.
            if (i != 0 && services[i] <= services[i - 1]) revert InvalidService(services[i]);
            if (!serviceRegistry.isActive(services[i])) revert InvalidService(services[i]);
        }
        provider.rewardAddress = rewardAddress;
        provider.serviceKey = serviceKey;
        provider.metadataHash = metadataHash;
        provider.services = services;
    }

    /// @dev The name goes into the layer one's state keys, so what it may
    /// contain is settled here, before the layer one ever sees it.
    function _checkName(bytes32 id) private pure {
        uint256 length;
        while (length < 32 && id[length] != 0) {
            bytes1 c = id[length];
            bool allowed = (c >= "a" && c <= "z") || (c >= "0" && c <= "9") || (c == "-" && length != 0);
            if (!allowed) revert InvalidProvider();
            ++length;
        }
        if (length < 3 || length > 31) revert InvalidProvider();
        for (uint256 i = length; i < 32; ++i) {
            if (id[i] != 0) revert InvalidProvider();
        }
    }
}
