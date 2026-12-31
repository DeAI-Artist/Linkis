import { expect } from "chai";
import { network } from "hardhat";
import { trackedConnection } from "./branch-coverage.js";
import { addStake, quorumOf, sortedByAddress, stakeToken, stakeVaultWith, verifierOn } from "./stake-quorum.js";

async function proxy(ethers: any, name: string, args: any[]) {
  const implementation = await ethers.deployContract(name);
  const data = implementation.interface.encodeFunctionData("initialize", args);
  const raw = await ethers.deployContract("LinkisERC1967Proxy", [await implementation.getAddress(), data]);
  return ethers.getContractAt(name, await raw.getAddress());
}

function assertErrorSelector(ethers: any, contractOrFactory: any, errorName: string, signature: string) {
  expect(contractOrFactory.interface.getError(errorName).selector).to.equal(ethers.id(signature).slice(0, 10));
}

function deterministicWallets(ethers: any, count = 5, from = 201) {
  return Array.from({ length: count }, (_, index) => {
    const key = `0x${BigInt(index + from).toString(16).padStart(64, "0")}`;
    return new ethers.Wallet(key);
  });
}

function sortedSignatures(wallets: any[], digest: string) {
  return wallets
    .map((wallet) => ({
      address: wallet.address.toLowerCase(),
      signature: wallet.signingKey.sign(digest).serialized,
    }))
    .sort((left, right) => left.address.localeCompare(right.address));
}

describe("production custom error selectors and arguments", function () {
  this.timeout(120_000);

  it("matches every AttestationVerifier selector and its exact failure condition", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, upgrader, pauser] = await ethers.getSigners();
    const wallets = sortedByAddress(deterministicWallets(ethers));
    // One unit each, so the stake-weighted threshold lands on the same number
    // the old registry hardcoded: five units, quorum floor(5*2/3)+1 = 4.
    const token = await stakeToken(ethers, admin);
    const held = await stakeVaultWith(ethers, networkHelpers, admin, token,
      wallets.map((wallet) => ({ wallet, units: 1 })));
    expect(await held.totalBandwidth()).to.equal(5n);
    expect(quorumOf(5)).to.equal(4);
    const verifier = (await verifierOn(ethers, held, admin, upgrader, pauser)).proxy;
    assertErrorSelector(ethers, verifier, "ThresholdNotReached", "ThresholdNotReached()");
    assertErrorSelector(ethers, verifier, "SignersNotStrictlySorted", "SignersNotStrictlySorted()");
    assertErrorSelector(ethers, verifier, "InactiveSigner", "InactiveSigner()");
    assertErrorSelector(ethers, verifier, "StakeVaultNotConfigured", "StakeVaultNotConfigured()");

    const digest = ethers.id("custom-error-attestation");
    const records = sortedSignatures(wallets, digest);
    await expect(verifier.verify(digest, records.slice(0, 3).map((record) => record.signature)))
      .to.be.revertedWithCustomError(verifier, "ThresholdNotReached");
    await expect(verifier.verify(digest, [
      records[0].signature,
      records[0].signature,
      records[2].signature,
      records[3].signature,
    ])).to.be.revertedWithCustomError(verifier, "SignersNotStrictlySorted");
    expect(await verifier.verify(digest, records.slice(0, 4).map((record) => record.signature)))
      .to.equal(true);

    // What used to be a revoked registry entry is now an account with no
    // stake: the verifier refuses it because zero units can carry no weight,
    // and that is the same question the layer one asks of a seat.
    const [stranger] = deterministicWallets(ethers, 1, 901);
    expect(await held.bandwidthOf(stranger.address)).to.equal(0n);
    const intruding = sortedSignatures([...wallets.slice(0, 3), stranger], digest);
    await expect(verifier.verify(digest, intruding.map((record) => record.signature)))
      .to.be.revertedWithCustomError(verifier, "InactiveSigner");

    // A single holder big enough to clear two thirds on its own decides alone,
    // which a headcount could never express.
    const [whale] = deterministicWallets(ethers, 1, 902);
    await addStake(ethers, networkHelpers, admin, token, held, [{ wallet: whale, units: 20 }]);
    expect(await held.totalBandwidth()).to.equal(25n);
    expect(quorumOf(25)).to.equal(17);
    expect(await verifier.verify(digest, sortedSignatures([whale], digest).map((r) => r.signature)))
      .to.equal(true);
    await expect(verifier.verify(digest, records.map((record) => record.signature)))
      .to.be.revertedWithCustomError(verifier, "ThresholdNotReached");
  });

  it("matches RewardVault.ThresholdNotReached before all cashout validation", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, upgrader, pauser, recipient, dependency] = await ethers.getSigners();
    const vault = await proxy(ethers, "RewardVault", [
      admin.address,
      upgrader.address,
      pauser.address,
      dependency.address,
      dependency.address,
    ]);
    assertErrorSelector(ethers, vault, "ThresholdNotReached", "ThresholdNotReached()");
    const chainId = (await ethers.provider.getNetwork()).chainId;
    const cashout = {
      protocolVersion: 1n,
      sourceNetworkId: 666n,
      sourceL1Height: 1n,
      sourceAppHash: ethers.id("custom-error-app-hash"),
      cashoutId: ethers.id("custom-error-cashout"),
      recipient: recipient.address,
      amount: 1n,
      nonce: 1n,
      destinationChainId: chainId,
      destinationContract: await vault.getAddress(),
      expiry: BigInt(await networkHelpers.time.latest()) + 3_600n,
    };
    await expect(vault.execute(cashout, []))
      .to.be.revertedWithCustomError(vault, "ThresholdNotReached");
  });

  it("matches all seven DevelopmentMultisig errors, including the exact nested CallFailed reason", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers } = connection;
    const signers = await ethers.getSigners();
    const owners = signers.slice(0, 5);
    const outsider = signers[7];
    const recipient = signers[8];
    const factory = await ethers.getContractFactory("DevelopmentMultisig");
    for (const errorName of [
      "InvalidConfiguration",
      "NotOwner",
      "AlreadyApproved",
      "AlreadyExecuted",
      "UnknownTransaction",
      "ThresholdNotReached",
    ]) {
      assertErrorSelector(ethers, factory, errorName, `${errorName}()`);
    }
    assertErrorSelector(ethers, factory, "CallFailed", "CallFailed(bytes)");

    const duplicateOwners: [string, string, string, string, string] = [
      owners[0].address,
      owners[0].address,
      owners[2].address,
      owners[3].address,
      owners[4].address,
    ];
    await expect(factory.deploy(duplicateOwners))
      .to.be.revertedWithCustomError(factory, "InvalidConfiguration");

    const ownerAddresses: [string, string, string, string, string] = [
      owners[0].address,
      owners[1].address,
      owners[2].address,
      owners[3].address,
      owners[4].address,
    ];
    const multisig = await factory.deploy(ownerAddresses);
    await expect(multisig.connect(outsider).submit(recipient.address, 0n, "0x"))
      .to.be.revertedWithCustomError(multisig, "NotOwner");
    await expect(multisig.connect(owners[1]).approve(ethers.id("unknown-custom-error-transaction")))
      .to.be.revertedWithCustomError(multisig, "UnknownTransaction");

    const transactionNonce = await multisig.nonce();
    const transactionId = await multisig.transactionId(recipient.address, 0n, "0x", transactionNonce);
    await multisig.connect(owners[0]).submit(recipient.address, 0n, "0x");
    await expect(multisig.connect(owners[0]).approve(transactionId))
      .to.be.revertedWithCustomError(multisig, "AlreadyApproved");
    await expect(multisig.connect(owners[0]).execute(recipient.address, 0n, "0x", transactionNonce))
      .to.be.revertedWithCustomError(multisig, "ThresholdNotReached");
    await multisig.connect(owners[1]).approve(transactionId);
    await multisig.connect(owners[2]).approve(transactionId);
    await multisig.connect(owners[0]).execute(recipient.address, 0n, "0x", transactionNonce);
    await expect(multisig.connect(owners[3]).execute(recipient.address, 0n, "0x", transactionNonce))
      .to.be.revertedWithCustomError(multisig, "AlreadyExecuted");

    const token = await ethers.deployContract("LinkisToken", [1_000n, owners[0].address, owners[1].address]);
    const failingData = token.interface.encodeFunctionData("transfer", [ethers.ZeroAddress, 0n]);
    const nestedReason = token.interface.encodeErrorResult("ERC20InvalidReceiver", [ethers.ZeroAddress]);
    const failingNonce = await multisig.nonce();
    const failingId = await multisig.transactionId(await token.getAddress(), 0n, failingData, failingNonce);
    await multisig.connect(owners[0]).submit(await token.getAddress(), 0n, failingData);
    await multisig.connect(owners[1]).approve(failingId);
    await multisig.connect(owners[2]).approve(failingId);
    await expect(multisig.connect(owners[0]).execute(await token.getAddress(), 0n, failingData, failingNonce))
      .to.be.revertedWithCustomError(multisig, "CallFailed")
      .withArgs(nestedReason);
  });

  it("matches both LinkisToken constructor error selectors", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers } = connection;
    const [treasury, remainder] = await ethers.getSigners();
    const factory = await ethers.getContractFactory("LinkisToken");
    assertErrorSelector(ethers, factory, "ZeroAddress", "ZeroAddress()");
    assertErrorSelector(ethers, factory, "ZeroSupply", "ZeroSupply()");
    await expect(factory.deploy(1n, ethers.ZeroAddress, remainder.address))
      .to.be.revertedWithCustomError(factory, "ZeroAddress");
    await expect(factory.deploy(0n, treasury.address, remainder.address))
      .to.be.revertedWithCustomError(factory, "ZeroSupply");
  });
});
