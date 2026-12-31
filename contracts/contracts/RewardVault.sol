// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;
import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";
import {EIP712Upgradeable} from "@openzeppelin/contracts-upgradeable/utils/cryptography/EIP712Upgradeable.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";
import {AttestationVerifier} from "./AttestationVerifier.sol";
import {EmissionController} from "./EmissionController.sol";
import {RewardTreasury} from "./RewardTreasury.sol";

contract RewardVault is LinkisUpgradeable, EIP712Upgradeable {
    using SafeERC20 for IERC20;
    error ThresholdNotReached();
    uint256 public constant PROTOCOL_VERSION = 1;
    uint256 public constant SOURCE_NETWORK_ID = 666;
    /// @notice Optional governance-maintained identity marker for operational
    /// relayers. Holding this role never substitutes for a valid quorum, and
    /// accounts without it may still submit valid cashouts.
    bytes32 public constant RELAYER_ROLE = keccak256("RELAYER_ROLE");
    bytes32 private constant CASHOUT_TYPEHASH=keccak256("Cashout(uint256 protocolVersion,uint256 sourceNetworkId,uint256 sourceL1Height,bytes32 sourceAppHash,bytes32 cashoutId,address recipient,uint256 amount,uint256 nonce,uint256 destinationChainId,address destinationContract,uint256 expiry)");
    IERC20 public token; AttestationVerifier public verifier; mapping(bytes32=>bool) public executed; mapping(uint256=>bool) public nonceUsed;
    // Appended for upgrade safety. Individual cashouts and batch claims share
    // these same two contracts, so neither path can bypass the time-based
    // emission schedule or the permanent 40% treasury release ceiling.
    RewardTreasury public treasury;
    EmissionController public emissionController;
    struct Cashout {uint256 protocolVersion;uint256 sourceNetworkId;uint256 sourceL1Height;bytes32 sourceAppHash;bytes32 cashoutId;address recipient;uint256 amount;uint256 nonce;uint256 destinationChainId;address destinationContract;uint256 expiry;}
    event CashoutExecuted(bytes32 indexed cashoutId,address indexed recipient,uint256 amount,uint256 nonce);
    event RewardSourceConfigured(address indexed treasury, address indexed emissionController);
    event LegacyInventoryRecovered(address indexed recipient, uint256 amount);
    function initialize(address admin,address upgrader,address pauser,IERC20 token_,AttestationVerifier verifier_) external initializer { __Linkis_init(admin,upgrader,pauser);__EIP712_init("Linkis RewardVault","1");require(address(token_)!=address(0)&&address(verifier_)!=address(0),"zero address");token=token_;verifier=verifier_; }

    /// @notice One-shot wiring used by fresh deployments and by the V1
    /// migration. Keeping it separate preserves the original proxy initializer
    /// ABI while making an unconfigured legacy Vault fail closed.
    function configureRewardSource(RewardTreasury treasury_, EmissionController emissionController_)
        external
        onlyRole(DEFAULT_ADMIN_ROLE)
        whenNotPaused
    {
        _configureRewardSource(treasury_, emissionController_);
    }

    /// @notice Atomic upgrade migration for legacy proxies that were funded
    /// from the non-reward allocation. Governance supplies this calldata to
    /// upgradeToAndCall, wires the shared reward source, and returns every
    /// legacy token to the designated remainder principal in one operation.
    function migrateRewardSource(
        RewardTreasury treasury_,
        EmissionController emissionController_,
        address legacyRemainderRecipient
    ) external reinitializer(2) onlyRole(DEFAULT_ADMIN_ROLE) whenNotPaused {
        require(legacyRemainderRecipient != address(0), "zero address");
        _configureRewardSource(treasury_, emissionController_);
        uint256 legacyBalance = token.balanceOf(address(this));
        if (legacyBalance != 0) {
            token.safeTransfer(legacyRemainderRecipient, legacyBalance);
            emit LegacyInventoryRecovered(legacyRemainderRecipient, legacyBalance);
        }
    }

    function execute(Cashout calldata c,bytes[] calldata signatures) external whenNotPaused {
        // How much agreement is enough is the verifier's question, and it
        // answers it in stake. Counting signatures here as well would put a
        // second, different rule in front of it: three seats holding most of
        // the stake would be refused, and four holding little would get past
        // this line only to be refused there.
        if(signatures.length==0) {
            revert ThresholdNotReached();
        }
        require(c.protocolVersion==PROTOCOL_VERSION,"wrong protocol version");
        require(c.sourceNetworkId==SOURCE_NETWORK_ID,"wrong source network");
        require(c.destinationChainId==block.chainid&&c.destinationContract==address(this),"wrong destination");
        require(c.expiry>block.timestamp,"expired");
        require(c.recipient!=address(0)&&c.amount!=0,"invalid cashout");
        require(address(treasury)!=address(0)&&address(emissionController)!=address(0),"reward source not configured");
        require(!executed[c.cashoutId]&&!nonceUsed[c.nonce],"replay");
        bytes32 structHash=keccak256(abi.encode(CASHOUT_TYPEHASH,c.protocolVersion,c.sourceNetworkId,c.sourceL1Height,c.sourceAppHash,c.cashoutId,c.recipient,c.amount,c.nonce,c.destinationChainId,c.destinationContract,c.expiry));
        require(verifier.verify(_hashTypedDataV4(structHash),signatures),"invalid quorum");
        executed[c.cashoutId]=true;
        nonceUsed[c.nonce]=true;
        emissionController.recordEmission(c.amount);
        treasury.release(c.recipient,c.amount);
        emit CashoutExecuted(c.cashoutId,c.recipient,c.amount,c.nonce);
    }

    function _configureRewardSource(RewardTreasury treasury_, EmissionController emissionController_) private {
        require(address(treasury) == address(0) && address(emissionController) == address(0), "reward source configured");
        require(address(treasury_) != address(0) && address(emissionController_) != address(0), "zero address");
        require(address(treasury_.token()) == address(token), "reward token mismatch");
        require(emissionController_.totalSupply() == token.totalSupply(), "reward supply mismatch");
        require(treasury_.immutableReleaseCap() == emissionController_.rewardCap(), "reward cap mismatch");
        treasury = treasury_;
        emissionController = emissionController_;
        emit RewardSourceConfigured(address(treasury_), address(emissionController_));
    }
}
