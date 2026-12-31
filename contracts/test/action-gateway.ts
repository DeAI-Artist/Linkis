import { expect } from "chai";
import { network } from "hardhat";
import { trackedConnection } from "./branch-coverage.js";
import { addStake, quorumOf, sortedByAddress, stakeToken, stakeVaultWith, verifierOn } from "./stake-quorum.js";

const actionTypes = {
  Action: [
    { name: "protocolVersion", type: "uint256" },
    { name: "sourceNetworkId", type: "uint256" },
    { name: "sourceL1Height", type: "uint256" },
    { name: "sourceAppHash", type: "bytes32" },
    { name: "actionId", type: "bytes32" },
    { name: "payloadHash", type: "bytes32" },
    { name: "nonce", type: "uint256" },
    { name: "targetChainId", type: "uint256" },
    { name: "targetContract", type: "address" },
    { name: "expiry", type: "uint256" },
  ],
};

// The same vector as ActionVectorDigest in internal/attestation/action_test.go,
// and the same expected digest. Go encodes the struct by hand, this file goes
// through ethers, and the gateway does it in Solidity: the three have to agree,
// and when they do not the symptom is a quorum that never forms rather than an
// error that names the encoding.
const VECTOR_DIGEST = "0xa47507fe04a30322213c61a8d649236a7a83e4394b6904087564dd183ba704b8";
const VECTOR = {
  protocolVersion: 1,
  sourceNetworkId: 666,
  sourceL1Height: 9516,
  sourceAppHash: `0x${"11".repeat(32)}`,
  actionId: `0x${"22".repeat(32)}`,
  payloadHash: `0x${"33".repeat(32)}`,
  nonce: 7,
  targetChainId: 31337,
  targetContract: `0x${"44".repeat(20)}`,
  expiry: 2_000_000_000,
};
const VECTOR_GATEWAY = `0x${"55".repeat(20)}`;

async function proxy(ethers: any, name: string, args: any[]) {
  const implementation = await ethers.deployContract(name);
  const data = implementation.interface.encodeFunctionData("initialize", args);
  const raw = await ethers.deployContract("LinkisERC1967Proxy", [await implementation.getAddress(), data]);
  return ethers.getContractAt(name, await raw.getAddress());
}

function coordinatorWallets(ethers: any, count = 5, from = 9_001) {
  return Array.from({ length: count }, (_, index) => new ethers.Wallet(
    `0x${BigInt(from + index).toString(16).padStart(64, "0")}`,
  ));
}

function sortedSignatures(wallets: any[], digest: string) {
  return wallets
    .map((wallet) => ({ address: wallet.address.toLowerCase(), signature: wallet.signingKey.sign(digest).serialized }))
    .sort((left, right) => left.address.localeCompare(right.address))
    .map((record) => record.signature);
}

async function fixture() {
  const connection = trackedConnection(await network.create());
  const { ethers, networkHelpers } = connection;
  const [admin, upgrader, pauser, submitter] = await ethers.getSigners();
  const wallets = sortedByAddress(coordinatorWallets(ethers));
  // Stake, not a registry: one unit each puts the stake-weighted threshold on
  // the same number the registry used to hardcode -- five units, quorum
  // floor(5*2/3)+1 = 4 -- so every count in this file still means what it
  // says, while the number now comes from the same place the layer one reads.
  const token = await stakeToken(ethers, admin);
  const vault = await stakeVaultWith(ethers, networkHelpers, admin, token,
    wallets.map((wallet: any) => ({ wallet, units: 1 })));
  const verifier = (await verifierOn(ethers, vault, admin, upgrader, pauser)).proxy;
  const gateway = await proxy(ethers, "ActionGateway", [
    admin.address, upgrader.address, pauser.address, await verifier.getAddress(),
  ]);
  // Any address serves as the target: the gateway records an attestation for
  // it and never calls it, which is the whole point of the opaque payload.
  const target = await ethers.deployContract("CoordinatorRegistry");
  await gateway.connect(admin).setTargetAllowed(await target.getAddress(), true);

  const chainId = (await ethers.provider.getNetwork()).chainId;
  const domain = {
    name: "Linkis ActionGateway",
    version: "1",
    chainId,
    verifyingContract: await gateway.getAddress(),
  };

  const action = async (overrides: Record<string, any> = {}) => {
    const latest = await networkHelpers.time.latest();
    const value = {
      protocolVersion: 1,
      sourceNetworkId: 666,
      sourceL1Height: 9516,
      sourceAppHash: `0x${"ab".repeat(32)}`,
      actionId: ethers.id("action-1"),
      payloadHash: ethers.id("payload-1"),
      nonce: 1,
      targetChainId: chainId,
      targetContract: await target.getAddress(),
      expiry: latest + 3600,
      ...overrides,
    };
    const digest = ethers.TypedDataEncoder.hash(domain, actionTypes, value);
    return { value, digest, signatures: sortedSignatures(wallets, digest) };
  };

  return { ethers, networkHelpers, admin, pauser, submitter, wallets, token, vault, verifier, gateway, target, domain, action };
}

describe("ActionGateway", () => {
  it("derives the same digest as the Go signer and the shared vector", async () => {
    const { ethers } = await fixture();
    const domain = {
      name: "Linkis ActionGateway",
      version: "1",
      chainId: VECTOR.targetChainId,
      verifyingContract: VECTOR_GATEWAY,
    };
    expect(ethers.TypedDataEncoder.hash(domain, actionTypes, VECTOR)).to.equal(VECTOR_DIGEST);
  });

  it("records an attestation the quorum signed, without calling the target", async () => {
    const { gateway, submitter, action, target } = await fixture();
    const { value, signatures } = await action();
    await expect(gateway.connect(submitter).attest(value, signatures.slice(0, 4)))
      .to.emit(gateway, "ActionAttested")
      .withArgs(value.actionId, value.targetContract, value.payloadHash, value.nonce, value.sourceL1Height);

    expect(await gateway.attested(value.actionId)).to.equal(true);
    const [payloadHash, recorded, height] = await gateway.attestation(value.actionId);
    expect(payloadHash).to.equal(value.payloadHash);
    expect(recorded).to.equal(await target.getAddress());
    expect(height).to.equal(BigInt(value.sourceL1Height));
    expect(await gateway.nonceUsed(value.nonce)).to.equal(true);
  });

  it("refuses an attestation below the height floor and accepts one above it", async () => {
    const { gateway, admin, submitter, action } = await fixture();
    await expect(gateway.connect(admin).raiseMinSourceHeight(10_000))
      .to.emit(gateway, "MinSourceHeightRaised").withArgs(0, 10_000);

    const low = await action({ sourceL1Height: 9_999, actionId: "0x" + "01".repeat(32), nonce: 11 });
    await expect(gateway.connect(submitter).attest(low.value, low.signatures.slice(0, 4)))
      .to.be.revertedWithCustomError(gateway, "HeightBelowFloor");

    const atFloor = await action({ sourceL1Height: 10_000, actionId: "0x" + "02".repeat(32), nonce: 12 });
    await expect(gateway.connect(submitter).attest(atFloor.value, atFloor.signatures.slice(0, 4)))
      .to.emit(gateway, "ActionAttested");
  });

  it("only ever raises the height floor", async () => {
    const { gateway, admin } = await fixture();
    await gateway.connect(admin).raiseMinSourceHeight(500);
    await expect(gateway.connect(admin).raiseMinSourceHeight(499)).to.be.revertedWith("height not raised");
    await expect(gateway.connect(admin).raiseMinSourceHeight(500)).to.be.revertedWith("height not raised");
    expect(await gateway.minSourceHeight()).to.equal(500n);
  });

  it("refuses a target that is not allowed, including one withdrawn afterwards", async () => {
    const { ethers, gateway, admin, submitter, action } = await fixture();
    const stranger = await ethers.deployContract("CoordinatorRegistry");
    const unlisted = await action({
      targetContract: await stranger.getAddress(), actionId: "0x" + "03".repeat(32), nonce: 13,
    });
    await expect(gateway.connect(submitter).attest(unlisted.value, unlisted.signatures.slice(0, 4)))
      .to.be.revertedWithCustomError(gateway, "TargetNotAllowed");

    const allowed = await action({ actionId: "0x" + "04".repeat(32), nonce: 14 });
    await gateway.connect(admin).setTargetAllowed(allowed.value.targetContract, false);
    await expect(gateway.connect(submitter).attest(allowed.value, allowed.signatures.slice(0, 4)))
      .to.be.revertedWithCustomError(gateway, "TargetNotAllowed");
  });

  it("refuses a replayed action and a reused nonce separately", async () => {
    const { gateway, submitter, action } = await fixture();
    const first = await action();
    await gateway.connect(submitter).attest(first.value, first.signatures.slice(0, 4));
    await expect(gateway.connect(submitter).attest(first.value, first.signatures.slice(0, 4)))
      .to.be.revertedWith("replay");

    const sameNonce = await action({ actionId: "0x" + "05".repeat(32) });
    await expect(gateway.connect(submitter).attest(sameNonce.value, sameNonce.signatures.slice(0, 4)))
      .to.be.revertedWith("replay");
  });

  it("refuses what the signature does not cover or the chain does not match", async () => {
    const { ethers, gateway, submitter, action } = await fixture();
    const base = await action();

    const cases = [
      { reason: "wrong protocol version", overrides: { protocolVersion: 2 }, id: "30", nonce: 30 },
      { reason: "wrong source network", overrides: { sourceNetworkId: 667 }, id: "31", nonce: 31 },
      { reason: "wrong target chain", overrides: { targetChainId: 1 }, id: "32", nonce: 32 },
    ];
    for (const { reason, overrides, id, nonce } of cases) {
      const variant = await action({ ...overrides, actionId: `0x${id.repeat(32)}`, nonce });
      await expect(gateway.connect(submitter).attest(variant.value, variant.signatures.slice(0, 4)))
        .to.be.revertedWith(reason);
    }

    // A payload swapped after signing leaves four signatures over a different
    // digest. The verifier recovers addresses nobody registered and reverts
    // with its own error, which bubbles out of the gateway -- so the assertion
    // that matters is that nothing was recorded, not which error named it.
    const swapped = { ...base.value, payloadHash: `0x${"ee".repeat(32)}` };
    await expect(gateway.connect(submitter).attest(swapped, base.signatures.slice(0, 4))).to.be.revert(ethers);
    expect(await gateway.attested(base.value.actionId)).to.equal(false);
  });

  it("refuses an expired attestation", async () => {
    const { gateway, submitter, networkHelpers, action } = await fixture();
    const soon = await action({ actionId: "0x" + "06".repeat(32), nonce: 16 });
    await networkHelpers.time.increaseTo(soon.value.expiry + 1);
    await expect(gateway.connect(submitter).attest(soon.value, soon.signatures.slice(0, 4)))
      .to.be.revertedWith("expired");
  });

  it("refuses too little stake, duplicates, an unstaked signer, and a quorum diluted by new stake", async () => {
    const { ethers, networkHelpers, gateway, verifier, vault, token, admin, submitter, wallets, action } = await fixture();
    const three = await action({ actionId: "0x" + "07".repeat(32), nonce: 17 });
    await expect(gateway.connect(submitter).attest(three.value, three.signatures.slice(0, 3)))
      .to.be.revertedWithCustomError(gateway, "ThresholdNotReached");

    // Four signatures from three signers. The verifier requires strictly
    // increasing signer addresses precisely so a repeat cannot be counted
    // twice, and its revert bubbles out through the gateway.
    const duplicated = await action({ actionId: "0x" + "08".repeat(32), nonce: 18 });
    const repeated = [
      duplicated.signatures[0], duplicated.signatures[0],
      duplicated.signatures[1], duplicated.signatures[2],
    ];
    await expect(gateway.connect(submitter).attest(duplicated.value, repeated))
      .to.be.revertedWithCustomError(verifier, "SignersNotStrictlySorted");

    // An account holding no stake is what a revoked coordinator has become.
    // There is no list to strike it from: zero units carry zero weight, so
    // substituting it for a real holder loses the quorum its signature was
    // standing in for.
    const [stranger] = coordinatorWallets(ethers, 1, 9_501);
    expect(await vault.bandwidthOf(stranger.address)).to.equal(0n);
    const intruded = await action({ actionId: "0x" + "09".repeat(32), nonce: 19 });
    const substituted = sortedByAddress([...wallets.slice(0, 3), stranger])
      .map((wallet: any) => wallet.signingKey.sign(intruded.digest).serialized);
    await expect(gateway.connect(submitter).attest(intruded.value, substituted))
      .to.be.revertedWithCustomError(verifier, "InactiveSigner");

    // And the quorum is a share, not a count: staking twenty more units behind
    // one account leaves the original five holding five of twenty-five, so the
    // same four signatures that decided a moment ago now decide nothing. No
    // transaction on the gateway or the verifier was needed to move the bar.
    const [whale] = coordinatorWallets(ethers, 1, 9_601);
    await addStake(ethers, networkHelpers, admin, token, vault, [{ wallet: whale, units: 20 }]);
    expect(await vault.totalBandwidth()).to.equal(25n);
    expect(quorumOf(25)).to.equal(17);
    const diluted = await action({ actionId: "0x" + "0b".repeat(32), nonce: 20 });
    await expect(gateway.connect(submitter).attest(diluted.value, diluted.signatures.slice(0, 4)))
      .to.be.revertedWithCustomError(verifier, "ThresholdNotReached");
    // The whale alone clears it, because seventeen of twenty-five is what the
    // rule asks for and it holds twenty.
    const alone = await action({ actionId: "0x" + "0c".repeat(32), nonce: 22 });
    await expect(gateway.connect(submitter).attest(alone.value,
      [whale.signingKey.sign(alone.digest).serialized])).to.emit(gateway, "ActionAttested");
  });

  it("refuses an attestation while paused, and resumes after unpause", async () => {
    const { gateway, pauser, submitter, action } = await fixture();
    await gateway.connect(pauser).pause();
    const paused = await action({ actionId: "0x" + "0a".repeat(32), nonce: 21 });
    await expect(gateway.connect(submitter).attest(paused.value, paused.signatures.slice(0, 4)))
      .to.be.revertedWithCustomError(gateway, "EnforcedPause");
    await gateway.connect(pauser).unpause();
    await expect(gateway.connect(submitter).attest(paused.value, paused.signatures.slice(0, 4)))
      .to.emit(gateway, "ActionAttested");
  });

  it("keeps the allowlist and the height floor to the admin", async () => {
    const { gateway, submitter, target } = await fixture();
    await expect(gateway.connect(submitter).setTargetAllowed(await target.getAddress(), true))
      .to.be.revertedWithCustomError(gateway, "AccessControlUnauthorizedAccount");
    await expect(gateway.connect(submitter).raiseMinSourceHeight(1))
      .to.be.revertedWithCustomError(gateway, "AccessControlUnauthorizedAccount");
  });
});
