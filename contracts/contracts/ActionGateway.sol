// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;
import {EIP712Upgradeable} from "@openzeppelin/contracts-upgradeable/utils/cryptography/EIP712Upgradeable.sol";
import {LinkisUpgradeable} from "./LinkisUpgradeable.sol";
import {AttestationVerifier} from "./AttestationVerifier.sol";

/// @title ActionGateway
/// @notice Records what a Coordinator quorum attests about the Linkis chain,
/// for anything that is not a payment.
///
/// The gateway never calls the target. It verifies the quorum, checks the
/// attestation is fresh and in range, and stores the fact that at Linkis
/// height H -- whose app hash the chain itself can reproduce -- payload P was
/// authorised for target T. What P means is entirely T's business.
///
/// That restraint is the design. A quorum that could present calldata for the
/// gateway to execute would be a general execution capability over every
/// contract that trusts this one, held by four keys. A quorum that can only
/// state a fact is bounded by what each target chooses to do with it, and the
/// allowlist bounds which targets can be named at all.
contract ActionGateway is LinkisUpgradeable, EIP712Upgradeable {
    error ThresholdNotReached();
    error TargetNotAllowed();
    error HeightBelowFloor();

    uint256 public constant PROTOCOL_VERSION = 1;
    uint256 public constant SOURCE_NETWORK_ID = 666;

    /// @dev Byte-identical to actionTypeHash in internal/attestation/action.go.
    /// The two encodings are checked against a shared vector in
    /// contracts/test/action-gateway.ts, because a reordered field here yields
    /// a digest every Coordinator computes the same way and this contract
    /// refuses -- indistinguishable, from the outside, from a quorum that will
    /// not form.
    bytes32 private constant ACTION_TYPEHASH =
        keccak256(
            "Action(uint256 protocolVersion,uint256 sourceNetworkId,uint256 sourceL1Height,bytes32 sourceAppHash,bytes32 actionId,bytes32 payloadHash,uint256 nonce,uint256 targetChainId,address targetContract,uint256 expiry)"
        );

    struct Action {
        uint256 protocolVersion;
        uint256 sourceNetworkId;
        uint256 sourceL1Height;
        bytes32 sourceAppHash;
        bytes32 actionId;
        bytes32 payloadHash;
        uint256 nonce;
        uint256 targetChainId;
        address targetContract;
        uint256 expiry;
    }

    struct Attestation {
        bytes32 payloadHash;
        address targetContract;
        uint256 sourceL1Height;
    }

    AttestationVerifier public verifier;
    mapping(bytes32 => Attestation) private attestations;
    mapping(uint256 => bool) public nonceUsed;
    mapping(address => bool) public allowedTarget;

    /// @notice No attestation below this Linkis height is accepted. It only
    /// ever rises: a lowered floor would re-admit attestations signed against
    /// heights an operator had already decided to stop honouring.
    uint256 public minSourceHeight;

    event ActionAttested(
        bytes32 indexed actionId,
        address indexed targetContract,
        bytes32 payloadHash,
        uint256 nonce,
        uint256 sourceL1Height
    );
    event TargetAllowed(address indexed target, bool allowed);
    event MinSourceHeightRaised(uint256 previous, uint256 current);

    function initialize(address admin, address upgrader, address pauser, AttestationVerifier verifier_)
        external
        initializer
    {
        __Linkis_init(admin, upgrader, pauser);
        __EIP712_init("Linkis ActionGateway", "1");
        require(address(verifier_) != address(0), "zero address");
        verifier = verifier_;
    }

    /// @notice Submit a quorum-signed attestation. Anyone may call this: the
    /// signatures are the authorisation, so gating the caller would add an
    /// operational dependency without adding a guarantee.
    /// @dev How much consent is enough is the verifier's question and only the
    /// verifier's: it weighs the stake behind each signer, so a count here
    /// could only contradict it. One holder of two thirds of the stake decides
    /// with one signature, and five holders of a tenth each decide with none.
    /// An empty array is refused because there is nothing in it to weigh.
    function attest(Action calldata a, bytes[] calldata signatures) external whenNotPaused {
        if (signatures.length == 0) {
            revert ThresholdNotReached();
        }
        require(a.protocolVersion == PROTOCOL_VERSION, "wrong protocol version");
        require(a.sourceNetworkId == SOURCE_NETWORK_ID, "wrong source network");
        require(a.targetChainId == block.chainid, "wrong target chain");
        require(a.expiry > block.timestamp, "expired");
        require(a.actionId != bytes32(0) && a.payloadHash != bytes32(0) && a.nonce != 0, "invalid action");
        if (!allowedTarget[a.targetContract]) {
            revert TargetNotAllowed();
        }
        if (a.sourceL1Height < minSourceHeight) {
            revert HeightBelowFloor();
        }
        require(attestations[a.actionId].payloadHash == bytes32(0) && !nonceUsed[a.nonce], "replay");

        bytes32 structHash = keccak256(
            abi.encode(
                ACTION_TYPEHASH,
                a.protocolVersion,
                a.sourceNetworkId,
                a.sourceL1Height,
                a.sourceAppHash,
                a.actionId,
                a.payloadHash,
                a.nonce,
                a.targetChainId,
                a.targetContract,
                a.expiry
            )
        );
        require(verifier.verify(_hashTypedDataV4(structHash), signatures), "invalid quorum");

        attestations[a.actionId] =
            Attestation({payloadHash: a.payloadHash, targetContract: a.targetContract, sourceL1Height: a.sourceL1Height});
        nonceUsed[a.nonce] = true;
        emit ActionAttested(a.actionId, a.targetContract, a.payloadHash, a.nonce, a.sourceL1Height);
    }

    /// @notice What the quorum attested under this action ID. A target reads
    /// this to decide whether to honour a payload, and must check that it is
    /// itself the recorded target: an attestation names one contract, and
    /// nothing stops another from reading it.
    function attestation(bytes32 actionId)
        external
        view
        returns (bytes32 payloadHash, address targetContract, uint256 sourceL1Height)
    {
        Attestation storage record = attestations[actionId];
        return (record.payloadHash, record.targetContract, record.sourceL1Height);
    }

    function attested(bytes32 actionId) external view returns (bool) {
        return attestations[actionId].payloadHash != bytes32(0);
    }

    function setTargetAllowed(address target, bool allowed) external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(target != address(0), "zero address");
        allowedTarget[target] = allowed;
        emit TargetAllowed(target, allowed);
    }

    function raiseMinSourceHeight(uint256 height) external onlyRole(DEFAULT_ADMIN_ROLE) {
        require(height > minSourceHeight, "height not raised");
        emit MinSourceHeightRaised(minSourceHeight, height);
        minSourceHeight = height;
    }
}
