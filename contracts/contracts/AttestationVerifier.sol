// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;
import {ECDSA} from "@openzeppelin/contracts/utils/cryptography/ECDSA.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";
import {CoordinatorRegistry} from "./CoordinatorRegistry.sol";
import {StakeVault} from "./StakeVault.sol";

/// @title AttestationVerifier
/// @notice Decides whether a digest carries the consent of two thirds of the
/// stake behind the layer one.
///
/// It used to count signatures to four and look each signer up in a registry
/// of five fixed addresses. Both of those described a different chain. The
/// layer one derives a seat's weight from the stake in this very vault and
/// lets seats change at any height, so a registry here could only ever be a
/// second, stale copy of who matters -- and a count of four says nothing
/// about how much stake agreed. Reading the vault instead means there is one
/// answer to that question and both chains get it from the same place.
contract AttestationVerifier is LinkisUpgradeable {
    error ThresholdNotReached();
    error SignersNotStrictlySorted();
    error InactiveSigner();
    error StakeVaultNotConfigured();

    /// @dev Kept for storage-layout compatibility with the deployed proxy.
    /// Nothing reads it: membership is no longer a list.
    CoordinatorRegistry public registry;
    /// @dev Appended. The vault whose stake confers both voting power on the
    /// layer one and signing weight here.
    StakeVault public vault;
    /// @dev Appended. The seat set the layer one last published here. Once
    /// one is published, only stake held by these accounts is weighed --
    /// on both sides of the threshold. Before, all of the vault was.
    address[] private seatList;
    mapping(address => bool) public isSeat;
    uint64 public seatEpoch;

    uint256 public constant MAX_SEATS = 64;
    string public constant SEATS_DOMAIN_NAME = "Linkis AttestationVerifier";
    string public constant SEATS_DOMAIN_VERSION = "1";
    bytes32 private constant DOMAIN_TYPEHASH =
        keccak256("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)");
    bytes32 public constant SEATS_TYPEHASH = keccak256("Seats(uint64 epoch,address[] accounts)");

    error StaleSeatEpoch();
    error InvalidSeats();

    event StakeVaultConfigured(address indexed vault);
    event SeatsPublished(uint64 indexed epoch, address[] accounts, address relayer);

    /// @param vault_ the stake this verifier weighs. It is a constructor
    /// argument rather than a later call because a verifier that does not yet
    /// know where the stake is cannot answer its only question, and a
    /// deployment that has to remember a second step is a deployment that
    /// will one day forget it.
    function initialize(address admin, address upgrader, address pauser, StakeVault vault_)
        external
        initializer
    {
        __Linkis_init(admin, upgrader, pauser);
        require(address(vault_) != address(0), "zero address");
        vault = vault_;
        emit StakeVaultConfigured(address(vault_));
    }

    /// @notice Point the verifier at the stake it should weigh.
    function configureStakeVault(StakeVault vault_) external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(address(vault_) != address(0), "zero address");
        vault = vault_;
        emit StakeVaultConfigured(address(vault_));
    }

    /// @notice True when the signatures carry more than two thirds of the
    /// stake that answers for the layer one.
    /// @dev The threshold is the same expression the layer one uses --
    /// total*2/3 + 1 over observable units -- so a cashout the chain calls
    /// claimable is a cashout this contract accepts, and one it does not is
    /// one this contract refuses. Signers must be strictly increasing, which
    /// is both how two signatures are told apart and the order the chain
    /// already stores them in.
    ///
    /// Until a seat set is published the total is everything in the vault.
    /// That was the whole design once, and it made the bridge depend on who
    /// else staked: stake held for bandwidth by accounts with no seat raised
    /// the bar until the seats together could no longer clear it, and every
    /// payment stopped. With a published set, the total is the stake of the
    /// seats alone -- the same stake that holds the layer one's voting power.
    function verify(bytes32 digest, bytes[] calldata signatures) external view whenNotPaused returns (bool) {
        _verify(digest, signatures);
        return true;
    }

    /// @notice The total the threshold is taken over right now.
    function signingTotal() public view returns (uint256) {
        StakeVault held = vault;
        if (address(held) == address(0)) {
            revert StakeVaultNotConfigured();
        }
        return seatEpoch == 0 ? held.totalBandwidth() : _seatTotal(held);
    }

    /// @notice The published seat set.
    function seats() external view returns (address[] memory) {
        return seatList;
    }

    /// @notice The EIP-712 digest the seats sign to publish a set.
    function seatsDigest(uint64 epoch, address[] calldata accounts) public view returns (bytes32) {
        bytes32 domain = keccak256(
            abi.encode(
                DOMAIN_TYPEHASH,
                keccak256(bytes(SEATS_DOMAIN_NAME)),
                keccak256(bytes(SEATS_DOMAIN_VERSION)),
                block.chainid,
                address(this)
            )
        );
        bytes32 structHash = keccak256(abi.encode(SEATS_TYPEHASH, epoch, keccak256(abi.encodePacked(accounts))));
        return keccak256(abi.encodePacked("\x19\x01", domain, structHash));
    }

    /// @notice Replace the seat set, on the signatures of the set in force.
    /// @dev Anyone may carry a publication; the signatures are the authority.
    /// The first publication is weighed against the whole vault, exactly as
    /// every attestation was before, so no administrator is ever needed to
    /// seed the set. Epochs only increase: the layer one numbers them by the
    /// time of the block that fixed the set, so a late carrier of an older
    /// set is refused rather than undoing a newer one.
    function publishSeats(uint64 epoch, address[] calldata accounts, bytes[] calldata signatures)
        external
        whenNotPaused
    {
        if (epoch <= seatEpoch) {
            revert StaleSeatEpoch();
        }
        uint256 count = accounts.length;
        if (count == 0 || count > MAX_SEATS) {
            revert InvalidSeats();
        }
        address previous = address(0);
        for (uint256 i; i < count; i++) {
            if (accounts[i] <= previous) {
                revert InvalidSeats();
            }
            previous = accounts[i];
        }
        _verify(seatsDigest(epoch, accounts), signatures);
        uint256 old = seatList.length;
        for (uint256 i; i < old; i++) {
            isSeat[seatList[i]] = false;
        }
        delete seatList;
        for (uint256 i; i < count; i++) {
            isSeat[accounts[i]] = true;
            seatList.push(accounts[i]);
        }
        seatEpoch = epoch;
        emit SeatsPublished(epoch, accounts, msg.sender);
    }

    function _seatTotal(StakeVault held) internal view returns (uint256 total) {
        uint256 count = seatList.length;
        for (uint256 i; i < count; i++) {
            total += held.bandwidthOf(seatList[i]);
        }
    }

    function _verify(bytes32 digest, bytes[] calldata signatures) internal view {
        StakeVault held = vault;
        if (address(held) == address(0)) {
            revert StakeVaultNotConfigured();
        }
        bool seated = seatEpoch != 0;
        uint256 total = seated ? _seatTotal(held) : held.totalBandwidth();
        if (total == 0) {
            revert ThresholdNotReached();
        }
        address previous = address(0);
        uint256 gathered;
        for (uint256 i; i < signatures.length; i++) {
            address signer = ECDSA.recover(digest, signatures[i]);
            if (signer <= previous) {
                revert SignersNotStrictlySorted();
            }
            previous = signer;
            if (seated) {
                // A signature from outside the published set weighs nothing.
                // It is not an error: a seat the layer one has just admitted
                // signs before its admission is published here.
                if (isSeat[signer]) {
                    gathered += held.bandwidthOf(signer);
                }
                continue;
            }
            uint256 units = held.bandwidthOf(signer);
            // A signature from an account with no stake carries no weight, so
            // it is a malformed attestation rather than a harmless extra.
            if (units == 0) {
                revert InactiveSigner();
            }
            gathered += units;
        }
        if (gathered < (total * 2) / 3 + 1) {
            revert ThresholdNotReached();
        }
    }
}
