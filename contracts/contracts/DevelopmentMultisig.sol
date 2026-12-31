// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

/// @notice Minimal 3-of-5 multisig used only by the local development profile.
/// Production deployments must supply independently operated multisig addresses.
contract DevelopmentMultisig {
    error InvalidConfiguration();
    error NotOwner();
    error AlreadyApproved();
    error AlreadyExecuted();
    error UnknownTransaction();
    error ThresholdNotReached();
    error CallFailed(bytes reason);

    uint256 public constant OWNER_COUNT = 5;
    uint256 public constant THRESHOLD = 3;

    mapping(address => bool) public isOwner;
    mapping(bytes32 => mapping(address => bool)) public approved;
    mapping(bytes32 => uint256) public approvals;
    mapping(bytes32 => bool) public executed;
    mapping(bytes32 => bool) public submitted;
    uint256 public nonce;

    event Submitted(bytes32 indexed transactionId, address indexed target, uint256 value, bytes data, uint256 nonce);
    event Approved(bytes32 indexed transactionId, address indexed owner, uint256 approvals);
    event Executed(bytes32 indexed transactionId, address indexed target, uint256 value);

    constructor(address[5] memory owners) {
        for (uint256 i; i < OWNER_COUNT; ++i) {
            address owner = owners[i];
            if (owner == address(0) || isOwner[owner]) { revert InvalidConfiguration(); }
            isOwner[owner] = true;
        }
    }

    modifier onlyOwner() {
        if (!isOwner[msg.sender]) { revert NotOwner(); }
        _;
    }

    function transactionId(address target, uint256 value, bytes calldata data, uint256 transactionNonce)
        public
        view
        returns (bytes32)
    {
        return keccak256(abi.encode(block.chainid, address(this), target, value, keccak256(data), transactionNonce));
    }

    function submit(address target, uint256 value, bytes calldata data)
        external
        onlyOwner
        returns (bytes32 id)
    {
        if (target == address(0)) { revert InvalidConfiguration(); }
        uint256 transactionNonce = nonce++;
        id = transactionId(target, value, data, transactionNonce);
        submitted[id] = true;
        emit Submitted(id, target, value, data, transactionNonce);
        _approve(id);
    }

    function approve(bytes32 id) external onlyOwner {
        if (!submitted[id]) { revert UnknownTransaction(); }
        _approve(id);
    }

    function execute(address target, uint256 value, bytes calldata data, uint256 transactionNonce)
        external
        onlyOwner
        returns (bytes memory result)
    {
        if (target == address(0)) { revert InvalidConfiguration(); }
        bytes32 id = transactionId(target, value, data, transactionNonce);
        if (!submitted[id]) { revert UnknownTransaction(); }
        if (executed[id]) { revert AlreadyExecuted(); }
        if (approvals[id] < THRESHOLD) { revert ThresholdNotReached(); }
        executed[id] = true;
        (bool success, bytes memory returned) = target.call{value: value}(data);
        if (!success) { revert CallFailed(returned); }
        emit Executed(id, target, value);
        return returned;
    }

    function _approve(bytes32 id) private {
        if (executed[id]) { revert AlreadyExecuted(); }
        if (approved[id][msg.sender]) { revert AlreadyApproved(); }
        approved[id][msg.sender] = true;
        uint256 count = ++approvals[id];
        emit Approved(id, msg.sender, count);
    }

    receive() external payable {}
}
