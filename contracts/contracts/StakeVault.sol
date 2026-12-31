// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";

/// @dev The one call StakeVault makes on the verifier. An interface rather than
/// the contract itself, because the verifier already imports this file to read
/// the stake it weighs.
interface IStakeAttestationVerifier {
    function verify(bytes32 digest, bytes[] calldata signatures) external view returns (bool);
}

contract StakeVault is LinkisUpgradeable {
    using SafeERC20 for IERC20;

    bytes32 public constant STAKE_OBSERVER_ROLE = keccak256("STAKE_OBSERVER_ROLE");
    /// @dev Held by the faucet, which stakes a first position for people who
    /// have no gas to do it themselves.
    bytes32 public constant STAKE_GRANTER_ROLE = keccak256("STAKE_GRANTER_ROLE");
    uint256 public constant MIN_LOCK = 7 days;
    /// @dev How long unstaked tokens wait in the vault, still freezable,
    /// before they can be withdrawn. It must outlast the layer one's state
    /// sync trusting period (six days, chain/statesync.go), which trusts a
    /// header on the premise that the stake that signed it cannot leave
    /// sooner, and the minutes the seats need to carry a freeze here.
    uint256 public constant UNBONDING_PERIOD = 7 days;
    uint256 public constant TOKENS_PER_BANDWIDTH = 10 ether;
    uint256 public constant MAX_OBSERVABLE_BANDWIDTH = type(uint64).max;
    // Last Unix second accepted by Go's RFC3339 JSON encoding (year 9999).
    uint256 public constant MAX_OBSERVABLE_UNLOCK_AT = 253_402_300_799;

    IERC20 public token;
    mapping(address => uint256) public staked;
    mapping(address => uint256) public reservedBandwidth;
    mapping(address => uint256) public unlockAt;
    // Appended for upgrade safety. The running total exists so that a
    // two-thirds-of-stake rule can be checked on this chain: nothing can
    // enumerate the holders of a mapping, so without an accumulator the only
    // way to know what two thirds means is to be told, and a quorum that can
    // state its own denominator is not a quorum.
    uint256 public totalStaked;
    bool public totalStakedSynced;
    // Appended. Slashing reaches this contract.
    //
    // The layer one jails a stake account whose seat signed two conflicting
    // votes, and until now that was the whole penalty: the balance stayed here,
    // kept its signing weight, stayed in the denominator every attestation is
    // weighed against, and could be withdrawn the moment its lock ran out. A
    // jail the asset layer never hears of raises the bar the honest seats have
    // to clear and lets the offender walk away with the stake.
    //
    // A freeze is the asset layer's half of that penalty. It is authorised the
    // way a cashout is -- by signatures carrying two thirds of the stake here,
    // over a digest naming the account and the layer one's evidence -- and it
    // is permanent: the balance moves out of the account into frozenStake, out
    // of totalStaked, and can be neither withdrawn nor topped up. What becomes
    // of frozen tokens later (burn, treasury) is a separate governance call;
    // until then they sit here, counted in totalFrozen.
    IStakeAttestationVerifier public verifier;
    mapping(address => bool) public frozen;
    mapping(address => uint256) public frozenStake;
    uint256 public totalFrozen;
    // Appended. Unbonding.
    //
    // A lock used to run only until unlockAt; past it, unstake paid out in the
    // same transaction. That made a freeze a race the offender could win: a
    // seat past its lock could sign two conflicting votes and withdraw before
    // the seats' freeze reached this contract.
    //
    // Now unstake starts an unbonding. The amount leaves the account's stake
    // at once, so it stops weighing on both chains the moment it is asked
    // for, but it stays in this contract for UNBONDING_PERIOD, where a freeze
    // still takes it. Only withdraw pays it out. Unbonding tokens are no one's
    // stake: they are in neither totalStaked nor totalFrozen.
    mapping(address => uint256) public unbonding;
    mapping(address => uint256) public withdrawableAt;
    uint256 public totalUnbonding;
    // Appended. Forfeits.
    //
    // A client that challenges a provider's token count puts a deposit out of
    // its stake behind the challenge. If the layer one's seats count again and
    // the provider was right, the deposit is forfeited here, on their
    // signatures, and goes to the treasury. Everything else about the position
    // stays as it is.
    address public treasury;
    /// @notice Which forfeits have been carried out, by their evidence: the
    /// layer one's hash of the request that was challenged.
    mapping(bytes32 => bool) public forfeited;

    /// @dev One forfeit can never take more than this, whatever is signed.
    uint256 public constant MAX_FORFEIT = 10 ether;
    bytes32 private constant FORFEIT_TYPEHASH =
        keccak256("Forfeit(address account,uint256 amount,bytes32 evidence)");
    bytes32 private constant DOMAIN_TYPEHASH =
        keccak256("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)");
    bytes32 private constant FREEZE_TYPEHASH = keccak256("Freeze(address account,bytes32 evidence)");
    string public constant FREEZE_DOMAIN_NAME = "Linkis StakeVault";
    string public constant FREEZE_DOMAIN_VERSION = "1";

    event Staked(address indexed account, uint256 amount, uint256 bandwidth, uint256 unlockAt);
    event StakeIncreased(address indexed account, uint256 amount, uint256 bandwidth, uint256 unlockAt);
    event Unstaked(address indexed account, uint256 amount, uint256 bandwidth, uint256 unlockAt);
    event BandwidthChanged(address indexed account, uint256 available, uint256 reserved);
    event TotalStakedSynced(uint256 totalStaked);
    /// @dev Same shape as Staked and Unstaked -- the account indexed, then
    /// amount, bandwidth and unlock time -- so the layer one decodes it with
    /// the reader it already has.
    event Frozen(address indexed account, uint256 amount, uint256 bandwidth, uint256 unlockAt);
    event FreezeAuthorized(address indexed account, bytes32 indexed evidence, address relayer);
    event VerifierConfigured(address indexed verifier);
    event FrozenReleased(address indexed account, address indexed to, uint256 amount);
    /// @dev Neither event is one the layer one reads: it follows Unstaked,
    /// which unstake still emits as before.
    event UnbondingStarted(address indexed account, uint256 amount, uint256 unbonding, uint256 withdrawableAt);
    event Withdrawn(address indexed account, uint256 amount);
    event TreasuryConfigured(address indexed treasury);
    /// @dev Follows Unstaked, by which the layer one learns that the stake
    /// has shrunk.
    event Forfeited(address indexed account, bytes32 indexed evidence, uint256 amount);

    function initialize(address admin, address upgrader, address pauser, address observer, IERC20 token_) external initializer {
        __Linkis_init(admin, upgrader, pauser);
        require(observer != address(0) && address(token_) != address(0), "zero address");
        _grantRole(STAKE_OBSERVER_ROLE, observer);
        token = token_;
    }

    function bandwidthOf(address account) public view returns (uint256) {
        return staked[account] / TOKENS_PER_BANDWIDTH;
    }

    /// @notice Every observable unit of stake this vault holds.
    /// @dev The denominator of the stake-weighted quorum, in the same units
    /// as bandwidthOf, so a caller can compare the two without knowing what a
    /// token is worth.
    function totalBandwidth() public view returns (uint256) {
        return totalStaked / TOKENS_PER_BANDWIDTH;
    }

    /// @notice One-shot seeding of the running total for a vault that already
    /// held stake before this accumulator existed.
    /// @dev Seeded from the balance actually held rather than from a figure
    /// passed in, so the upgrade cannot be used to understate the
    /// denominator. A stray transfer into the vault would overstate it, which
    /// only raises the bar a quorum has to clear.
    function syncTotalStaked() external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(!totalStakedSynced, "already synced");
        totalStakedSynced = true;
        // Frozen and unbonding tokens are still held here but are nobody's
        // stake: counting them would hand voting weight back to a slashed
        // seat's tokens or to tokens on their way out.
        uint256 held = token.balanceOf(address(this));
        uint256 notStake = totalFrozen + totalUnbonding;
        totalStaked = held >= notStake ? held - notStake : 0;
        emit TotalStakedSynced(totalStaked);
    }

    /// @notice Point the vault at the verifier that weighs a freeze.
    function configureVerifier(IStakeAttestationVerifier verifier_) external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(address(verifier_) != address(0), "zero address");
        verifier = verifier_;
        emit VerifierConfigured(address(verifier_));
    }

    /// @notice The EIP-712 digest the layer one's seats sign to freeze an
    /// account. evidence is the layer one's hash of the equivocation report.
    function freezeDigest(address account, bytes32 evidence) public view returns (bytes32) {
        return _typed(keccak256(abi.encode(FREEZE_TYPEHASH, account, evidence)));
    }

    /// @notice The EIP-712 digest the seats sign for a lost challenge.
    /// evidence is the layer one's hash of the request that was challenged.
    function forfeitDigest(address account, uint256 amount, bytes32 evidence) public view returns (bytes32) {
        return _typed(keccak256(abi.encode(FORFEIT_TYPEHASH, account, amount, evidence)));
    }

    function _typed(bytes32 structHash) private view returns (bytes32) {
        bytes32 domain = keccak256(abi.encode(
            DOMAIN_TYPEHASH,
            keccak256(bytes(FREEZE_DOMAIN_NAME)),
            keccak256(bytes(FREEZE_DOMAIN_VERSION)),
            block.chainid,
            address(this)
        ));
        return keccak256(abi.encodePacked("\x19\x01", domain, structHash));
    }

    /// @notice Name where forfeited deposits go.
    function configureTreasury(address treasury_) external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(treasury_ != address(0) && treasury_ != address(this), "invalid treasury");
        treasury = treasury_;
        emit TreasuryConfigured(treasury_);
    }

    /// @notice Take the deposit of a client that lost its challenge.
    /// @dev Permissionless, like freeze. It comes out of the stake first and
    /// then out of what is unbonding, so asking for the stake back does not
    /// save it. An account that holds less loses what it holds.
    function forfeit(address account, uint256 amount, bytes32 evidence, bytes[] calldata signatures)
        external
        whenNotPaused
    {
        require(account != address(0) && evidence != bytes32(0) && amount != 0 && amount <= MAX_FORFEIT, "invalid forfeit");
        require(!forfeited[evidence], "already forfeited");
        IStakeAttestationVerifier held = verifier;
        address to = treasury;
        require(address(held) != address(0) && to != address(0), "not configured");
        require(held.verify(forfeitDigest(account, amount, evidence), signatures), "not attested");
        forfeited[evidence] = true;
        uint256 taken = _takeFromStake(account, amount);
        taken += _takeFromUnbonding(account, amount - taken);
        if (taken != 0) token.safeTransfer(to, taken);
        emit Forfeited(account, evidence, taken);
    }

    function _takeFromStake(address account, uint256 amount) private returns (uint256 taken) {
        taken = amount < staked[account] ? amount : staked[account];
        if (taken == 0) return 0;
        uint256 lost = bandwidthOf(account);
        staked[account] -= taken;
        totalStaked = totalStaked >= taken ? totalStaked - taken : 0;
        uint256 units = bandwidthOf(account);
        lost -= units;
        if (reservedBandwidth[account] > units) reservedBandwidth[account] = units;
        emit Unstaked(account, taken, lost, unlockAt[account]);
        emit BandwidthChanged(account, availableBandwidth(account), reservedBandwidth[account]);
    }

    function _takeFromUnbonding(address account, uint256 amount) private returns (uint256 taken) {
        taken = amount < unbonding[account] ? amount : unbonding[account];
        if (taken == 0) return 0;
        unbonding[account] -= taken;
        totalUnbonding -= taken;
        if (unbonding[account] == 0) withdrawableAt[account] = 0;
    }

    /// @notice Freeze a jailed account's stake for good.
    /// @dev Permissionless: the signatures are the authorisation, and a
    /// relayer only pays the gas. The verifier weighs them against the stake
    /// as it stands before the freeze, the same denominator the layer one
    /// checked when it called the freeze claimable.
    /// @notice Hand a frozen account's stake to where governance decides,
    /// the reward treasury on the testnet. The account stays frozen: it can
    /// never stake again, so a slashed seat cannot come back on the same key.
    /// @dev Only the admin -- the timelock -- may do this. The tokens are not
    /// burned: the token cannot mint, so every burn would shrink the supply
    /// for good, and a treasury can be told to burn later while a burn cannot
    /// be undone.
    function releaseFrozen(address account, address to) external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(frozen[account], "not frozen");
        require(to != address(0) && to != address(this), "invalid recipient");
        uint256 amount = frozenStake[account];
        require(amount > 0, "nothing frozen");
        frozenStake[account] = 0;
        totalFrozen -= amount;
        token.safeTransfer(to, amount);
        emit FrozenReleased(account, to, amount);
    }

    function freeze(address account, bytes32 evidence, bytes[] calldata signatures) external whenNotPaused {
        require(account != address(0) && evidence != bytes32(0), "invalid freeze");
        require(!frozen[account], "already frozen");
        IStakeAttestationVerifier held = verifier;
        require(address(held) != address(0), "verifier not configured");
        require(held.verify(freezeDigest(account, evidence), signatures), "not attested");
        uint256 amount = staked[account];
        uint256 units = bandwidthOf(account);
        // What the account asked to take out is still here, waiting out its
        // unbonding, and is taken with the rest: that is what the wait is for.
        uint256 pending = unbonding[account];
        frozen[account] = true;
        staked[account] = 0;
        reservedBandwidth[account] = 0;
        if (pending != 0) {
            unbonding[account] = 0;
            withdrawableAt[account] = 0;
            totalUnbonding -= pending;
        }
        frozenStake[account] = amount + pending;
        totalFrozen += amount + pending;
        totalStaked = totalStaked >= amount ? totalStaked - amount : 0;
        emit Frozen(account, amount + pending, units, unlockAt[account]);
        emit FreezeAuthorized(account, evidence, msg.sender);
    }

    function availableBandwidth(address account) public view returns (uint256) {
        return bandwidthOf(account) - reservedBandwidth[account];
    }

    function stake(uint256 amount, uint256 duration) external whenNotPaused {
        _stake(msg.sender, amount, duration);
    }

    /// @notice Stakes the caller's tokens as someone else's first position.
    /// @dev Only for an account that holds none, and only by the granter: a
    /// stake moves its account's unlock time out, so anyone who could add to
    /// a position could keep its owner locked in for good.
    function stakeFor(address account, uint256 amount, uint256 duration)
        external
        whenNotPaused
        onlyRole(STAKE_GRANTER_ROLE)
    {
        require(account != address(0) && staked[account] == 0, "already staked");
        _stake(account, amount, duration);
    }

    function _stake(address account, uint256 amount, uint256 duration) private {
        // A jailed account never draws weight again; taking more of its tokens
        // would only lock them up beside the frozen ones.
        require(!frozen[account], "frozen");
        require(amount != 0 && duration >= MIN_LOCK, "invalid stake");
        uint256 beforeStake = staked[account];
        uint256 beforeUnits = bandwidthOf(account);
        uint256 afterStake = beforeStake + amount;
        // A new position must mint at least one observable bandwidth unit.
        // Once a position exists, smaller top-ups are accepted so fractional
        // LINK is conserved and can accumulate into a later whole unit.
        require(beforeStake != 0 || afterStake / TOKENS_PER_BANDWIDTH != 0, "invalid stake");
        // L1 snapshots expose bandwidth as uint64. Reject before token
        // transfer so no successful StakeVault state can become unobservable.
        require(afterStake / TOKENS_PER_BANDWIDTH <= MAX_OBSERVABLE_BANDWIDTH, "bandwidth overflow");
        uint256 until = block.timestamp + duration;
        // The stake observer, coordinator snapshots and generated API encode
        // RFC3339 time.Time values. Fence the EVM value before moving funds.
        require(until <= MAX_OBSERVABLE_UNLOCK_AT, "unlock overflow");
        token.safeTransferFrom(msg.sender, address(this), amount);
        staked[account] = afterStake;
        totalStaked += amount;
        if (until > unlockAt[account]) unlockAt[account] = until;
        uint256 addedUnits = bandwidthOf(account) - beforeUnits;
        if (beforeStake == 0) { emit Staked(account, amount, addedUnits, unlockAt[account]); }
        else emit StakeIncreased(account, amount, addedUnits, unlockAt[account]);
        emit BandwidthChanged(account, availableBandwidth(account), reservedBandwidth[account]);
    }

    function reserve(address account, uint256 units) external onlyRole(STAKE_OBSERVER_ROLE) whenNotPaused {
        require(units != 0 && availableBandwidth(account) >= units, "insufficient bandwidth");
        reservedBandwidth[account] += units;
        emit BandwidthChanged(account, availableBandwidth(account), reservedBandwidth[account]);
    }

    function release(address account, uint256 units) external onlyRole(STAKE_OBSERVER_ROLE) whenNotPaused {
        require(units != 0 && reservedBandwidth[account] >= units, "invalid release");
        reservedBandwidth[account] -= units;
        emit BandwidthChanged(account, availableBandwidth(account), reservedBandwidth[account]);
    }

    /// @notice Take amount out of stake. It stops counting at once and can be
    /// withdrawn UNBONDING_PERIOD later; until then a freeze still takes it.
    /// @dev Emits Unstaked with the same arguments the old immediate unstake
    /// did, so the layer one, which reads only the stake events it always
    /// has, drops the power in the same block the stake leaves the account.
    /// A second request adds to what is unbonding and restarts the wait for
    /// all of it.
    function unstake(uint256 amount) external whenNotPaused {
        require(!frozen[msg.sender], "frozen");
        require(block.timestamp >= unlockAt[msg.sender], "locked");
        require(amount != 0 && amount <= staked[msg.sender], "invalid amount");
        uint256 afterStake = staked[msg.sender] - amount;
        require(afterStake / TOKENS_PER_BANDWIDTH >= reservedBandwidth[msg.sender], "bandwidth reserved");
        uint256 units = bandwidthOf(msg.sender) - afterStake / TOKENS_PER_BANDWIDTH;
        staked[msg.sender] = afterStake;
        totalStaked = totalStaked >= amount ? totalStaked - amount : 0;
        uint256 pending = unbonding[msg.sender] + amount;
        uint256 until = block.timestamp + UNBONDING_PERIOD;
        unbonding[msg.sender] = pending;
        withdrawableAt[msg.sender] = until;
        totalUnbonding += amount;
        emit Unstaked(msg.sender, amount, units, unlockAt[msg.sender]);
        emit BandwidthChanged(msg.sender, availableBandwidth(msg.sender), reservedBandwidth[msg.sender]);
        emit UnbondingStarted(msg.sender, amount, pending, until);
    }

    /// @notice Pay out everything that has finished unbonding.
    function withdraw() external whenNotPaused {
        require(!frozen[msg.sender], "frozen");
        uint256 amount = unbonding[msg.sender];
        require(amount != 0, "nothing unbonding");
        require(block.timestamp >= withdrawableAt[msg.sender], "unbonding");
        unbonding[msg.sender] = 0;
        withdrawableAt[msg.sender] = 0;
        totalUnbonding -= amount;
        token.safeTransfer(msg.sender, amount);
        emit Withdrawn(msg.sender, amount);
    }
}
