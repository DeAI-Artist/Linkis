// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import {ERC1967Proxy} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Proxy.sol";
import {ActionGateway} from "./ActionGateway.sol";
import {AddressRegistry} from "./AddressRegistry.sol";
import {AttestationVerifier} from "./AttestationVerifier.sol";
import {BandwidthManager} from "./BandwidthManager.sol";
import {BandwidthToken} from "./BandwidthToken.sol";
import {CoordinatorRegistry} from "./CoordinatorRegistry.sol";
import {EmissionController} from "./EmissionController.sol";
import {IRewardFunction} from "./IRewardFunction.sol";
import {ProviderRegistry} from "./ProviderRegistry.sol";
import {RewardDistributorV1} from "./RewardDistributorV1.sol";
import {RewardAccounts} from "./RewardAccounts.sol";
import {RewardEscrow} from "./RewardEscrow.sol";
import {RewardRootManager} from "./RewardRootManager.sol";
import {RewardTreasury} from "./RewardTreasury.sol";
import {RewardVault} from "./RewardVault.sol";
import {ServiceRegistry} from "./ServiceRegistry.sol";
import {StakeVault} from "./StakeVault.sol";
import {TestFaucet} from "./TestFaucet.sol";
import {TextGenerationPolicy} from "./TextGenerationPolicy.sol";
import {VestingEscrow} from "./VestingEscrow.sol";
import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {EIP712Upgradeable} from "@openzeppelin/contracts-upgradeable/utils/cryptography/EIP712Upgradeable.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";
import {PledgeVault} from "./PledgeVault.sol";

/// @dev Compiled only to make the standard proxy artifact available to deployment tests.
contract LinkisERC1967Proxy is ERC1967Proxy {
    constructor(address implementation, bytes memory data) ERC1967Proxy(implementation, data) {}
}

/// @dev Storage-free marker shared by the concrete upgrade test implementations.
/// Every V2 below genuinely inherits its corresponding production contract, so
/// Solidity's storage layout and UUPS compatibility checks are exercised.
abstract contract UpgradeMarkerV2 {
    function version() external pure returns (uint256) { return 2; }
}

contract ActionGatewayV2 is ActionGateway, UpgradeMarkerV2 {}
contract AddressRegistryV2 is AddressRegistry, UpgradeMarkerV2 {}
contract AttestationVerifierV2 is AttestationVerifier, UpgradeMarkerV2 {}
contract BandwidthManagerV2 is BandwidthManager, UpgradeMarkerV2 {}
contract BandwidthTokenV2 is BandwidthToken, UpgradeMarkerV2 {}
contract CoordinatorRegistryV2 is CoordinatorRegistry, UpgradeMarkerV2 {}
contract EmissionControllerV2 is EmissionController, UpgradeMarkerV2 {}
contract ProviderRegistryV2 is ProviderRegistry, UpgradeMarkerV2 {}
contract RewardDistributorV1V2 is RewardDistributorV1, UpgradeMarkerV2 {}
contract RewardAccountsV2 is RewardAccounts, UpgradeMarkerV2 {}
contract RewardEscrowV2 is RewardEscrow, UpgradeMarkerV2 {}
contract RewardRootManagerV2 is RewardRootManager, UpgradeMarkerV2 {}
contract RewardTreasuryV2 is RewardTreasury, UpgradeMarkerV2 {}
contract RewardVaultV2 is RewardVault, UpgradeMarkerV2 {}
contract ServiceRegistryV2 is ServiceRegistry, UpgradeMarkerV2 {}
contract StakeVaultV2 is StakeVault, UpgradeMarkerV2 {}
contract TestFaucetV2 is TestFaucet, UpgradeMarkerV2 {}
contract TextGenerationPolicyV2 is TextGenerationPolicy, UpgradeMarkerV2 {}
contract VestingEscrowV2 is VestingEscrow, UpgradeMarkerV2 {}

/// @dev Exact pre-shared-source RewardVault storage prefix used to prove that
/// upgradeToAndCall can atomically wire the shared source and recover legacy
/// inventory. No post-prefix storage is declared here.
contract LegacyRewardVaultV1 is LinkisUpgradeable, EIP712Upgradeable {
    IERC20 public token;
    AttestationVerifier public verifier;
    mapping(bytes32 => bool) public executed;
    mapping(uint256 => bool) public nonceUsed;

    function initialize(address admin, address upgrader, address pauser, IERC20 token_, AttestationVerifier verifier_)
        external
        initializer
    {
        __Linkis_init(admin, upgrader, pauser);
        __EIP712_init("Linkis RewardVault", "1");
        require(address(token_) != address(0) && address(verifier_) != address(0), "zero address");
        token = token_;
        verifier = verifier_;
    }
}

/// @dev Test-only ERC-20 that attempts a configured callback during transfer.
/// The callback result proves whether a target's state fence rejected reentry.
contract CallbackERC20 is ERC20 {
    address public callbackTarget;
    bytes public callbackData;
    bool public callbackAttempted;
    bool public callbackSucceeded;

    constructor(uint256 supply) ERC20("Callback", "CALLBACK") {
        _mint(msg.sender, supply);
    }

    function arm(address target, bytes calldata data) external {
        callbackTarget = target;
        callbackData = data;
        callbackAttempted = false;
        callbackSucceeded = false;
    }

    function transfer(address recipient, uint256 amount) public override returns (bool) {
        bool transferred = super.transfer(recipient, amount);
        if (callbackTarget != address(0)) {
            callbackAttempted = true;
            (callbackSucceeded,) = callbackTarget.call(callbackData);
        }
        return transferred;
    }
}

/// @dev Pays everybody seven tokens whatever they did, or too much, or not
/// everybody: a reward function with nothing in common with the first one but
/// the interface.
contract FlatRewardFixture is IRewardFunction {
    uint256 private immutable each;
    uint256 private immutable forgotten;

    constructor(uint256 each_, uint256 forgotten_) {
        (each, forgotten) = (each_, forgotten_);
    }

    function rewards(uint64, uint64, uint256, bytes calldata, Share[] calldata shares)
        external
        view
        returns (uint256[] memory amounts)
    {
        amounts = new uint256[](shares.length - forgotten);
        for (uint256 i; i < amounts.length; ++i) {
            amounts[i] = each;
        }
    }
}


/// @dev Asks for its stake a second time while it is being paid the first.
contract PledgeReentrant {
    PledgeVault private immutable vault;
    bool public again;
    bool private refusing;

    constructor(PledgeVault vault_) {
        vault = vault_;
    }

    function stake() external payable {
        vault.stake{value: msg.value}(address(this), msg.value);
    }

    function withdraw() external {
        vault.withdraw();
    }

    function refuse() external {
        refusing = true;
    }

    receive() external payable {
        require(!refusing, "refused");
        (again,) = address(vault).call(abi.encodeCall(PledgeVault.withdraw, ()));
    }
}
