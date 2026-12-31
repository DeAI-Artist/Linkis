import { expect } from "chai";
import { network } from "hardhat";
import { trackedConnection } from "./branch-coverage.js";
import { quorumOf, sortedByAddress, stakeToken, stakeVaultWith, verifierOn } from "./stake-quorum.js";

async function context() {
  const connection = trackedConnection(await network.create());
  const signers = await connection.ethers.getSigners();
  return { ...connection, signers };
}

async function proxy(ethers: any, name: string, args: any[], initializer = "initialize") {
  const implementation = await ethers.deployContract(name);
  const data = implementation.interface.encodeFunctionData(initializer, args);
  const raw = await ethers.deployContract("LinkisERC1967Proxy", [await implementation.getAddress(), data]);
  return { implementation, contract: await ethers.getContractAt(name, await raw.getAddress()), raw };
}

async function expectCommonRoles(contract: any, admin: any, upgrader: any, pauser: any, outsider: any) {
  expect(await contract.hasRole(await contract.DEFAULT_ADMIN_ROLE(), admin.address)).to.equal(true);
  expect(await contract.hasRole(await contract.UPGRADER_ROLE(), upgrader.address)).to.equal(true);
  expect(await contract.hasRole(await contract.PAUSER_ROLE(), pauser.address)).to.equal(true);
  expect(await contract.hasRole(await contract.DEFAULT_ADMIN_ROLE(), outsider.address)).to.equal(false);
  expect(await contract.hasRole(await contract.UPGRADER_ROLE(), outsider.address)).to.equal(false);
  expect(await contract.hasRole(await contract.PAUSER_ROLE(), outsider.address)).to.equal(false);
}

function fixedWallets(ethers: any) {
  return Array.from({ length: 5 }, (_, index) => {
    const key = `0x${BigInt(index + 301).toString(16).padStart(64, "0")}`;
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

describe("changed UUPS business-contract controls", function () {
  it("fences registry and policy mutations while paused and restores each eventful operation after unpause", async function () {
    const { ethers, signers } = await context();
    const [admin, upgrader, pauser, outsider, firstValue, secondValue] = signers;

    const addressRegistry = (await proxy(ethers, "AddressRegistry", [admin.address, upgrader.address, pauser.address])).contract;
    await expectCommonRoles(addressRegistry, admin, upgrader, pauser, outsider);
    const key = ethers.id("security-completeness-address");
    await expect(addressRegistry.connect(admin).set(key, firstValue.address))
      .to.emit(addressRegistry, "AddressSet").withArgs(key, firstValue.address);
    await expect(addressRegistry.connect(outsider).set(key, secondValue.address)).to.be.revert(ethers);
    await expect(addressRegistry.connect(admin).set(key, ethers.ZeroAddress)).to.be.revert(ethers);
    await addressRegistry.connect(pauser).pause();
    await expect(addressRegistry.connect(admin).set(key, secondValue.address)).to.be.revert(ethers);
    expect(await addressRegistry.addresses(key)).to.equal(firstValue.address);
    await addressRegistry.connect(pauser).unpause();
    await expect(addressRegistry.connect(admin).set(key, secondValue.address))
      .to.emit(addressRegistry, "AddressSet").withArgs(key, secondValue.address);

    const members = signers.slice(5, 10);
    const coordinatorRegistry = (await proxy(ethers, "CoordinatorRegistry", [
      admin.address, upgrader.address, pauser.address, members.map((member) => member.address),
    ])).contract;
    await expectCommonRoles(coordinatorRegistry, admin, upgrader, pauser, outsider);
    await expect(coordinatorRegistry.connect(outsider).setCoordinator(members[4].address, false)).to.be.revert(ethers);
    await expect(coordinatorRegistry.connect(admin).setCoordinator(ethers.ZeroAddress, false)).to.be.revert(ethers);
    await coordinatorRegistry.connect(pauser).pause();
    await expect(coordinatorRegistry.connect(admin).setCoordinator(members[4].address, false)).to.be.revert(ethers);
    expect(await coordinatorRegistry.activeCount()).to.equal(5n);
    expect(await coordinatorRegistry.active(members[4].address)).to.equal(true);
    await coordinatorRegistry.connect(pauser).unpause();
    await expect(coordinatorRegistry.connect(admin).setCoordinator(members[4].address, false))
      .to.emit(coordinatorRegistry, "CoordinatorStatus").withArgs(members[4].address, false);
    expect(await coordinatorRegistry.activeCount()).to.equal(4n);

    const policy = (await proxy(ethers, "TextGenerationPolicy", [admin.address, upgrader.address, pauser.address, 1])).contract;
    await expectCommonRoles(policy, admin, upgrader, pauser, outsider);
    await expect(policy.connect(outsider).setBandwidthPerRequest(2)).to.be.revert(ethers);
    await expect(policy.connect(admin).setBandwidthPerRequest(0)).to.be.revert(ethers);
    await policy.connect(pauser).pause();
    await expect(policy.connect(admin).setBandwidthPerRequest(2)).to.be.revert(ethers);
    expect(await policy.bandwidthPerRequest()).to.equal(1n);
    await policy.connect(pauser).unpause();
    await expect(policy.connect(admin).setBandwidthPerRequest(2))
      .to.emit(policy, "BandwidthPerRequestSet").withArgs(1, 2);
  });

  it("fences one-shot treasury configuration and governed Faucet claims while preserving boundaries", async function () {
    const { ethers, signers } = await context();
    const [admin, upgrader, pauser, distributor, outsider, recipient] = signers;
    const token = await ethers.deployContract("LinkisToken", [ethers.parseEther("1000"), admin.address, outsider.address]);

    const treasury = (await proxy(
      ethers,
      "RewardTreasury",
      [admin.address, upgrader.address, pauser.address, distributor.address, ethers.parseEther("400")],
      "initializeBootstrap",
    )).contract;
    await expectCommonRoles(treasury, admin, upgrader, pauser, outsider);
    await treasury.connect(pauser).pause();
    await expect(treasury.connect(admin).configureToken(await token.getAddress())).to.be.revert(ethers);
    expect(await treasury.token()).to.equal(ethers.ZeroAddress);
    await treasury.connect(pauser).unpause();
    await expect(treasury.connect(admin).configureToken(ethers.ZeroAddress)).to.be.revert(ethers);
    await expect(treasury.connect(admin).configureToken(await token.getAddress()))
      .to.emit(treasury, "TokenConfigured").withArgs(await token.getAddress());
    await expect(treasury.connect(admin).configureToken(await token.getAddress())).to.be.revert(ethers);

    const faucetArgs = [
      admin.address,
      upgrader.address,
      pauser.address,
      await token.getAddress(),
      ethers.parseEther("2"),
      true,
    ];
    const faucetDeployment = await proxy(ethers, "TestFaucet", faucetArgs);
    const faucet = faucetDeployment.contract;
    await expect(faucetDeployment.implementation.initialize(...faucetArgs)).to.be.revert(ethers);
    await expect(faucet.initialize(...faucetArgs)).to.be.revert(ethers);
    await expectCommonRoles(faucet, admin, upgrader, pauser, outsider);
    await expect(faucet.connect(outsider).pause()).to.be.revert(ethers);
    await token.connect(admin).transfer(await faucet.getAddress(), ethers.parseEther("10"));
    await expect(faucet.connect(outsider).claim(recipient.address, ethers.parseEther("2")))
      .to.emit(faucet, "FaucetClaimed").withArgs(recipient.address, ethers.parseEther("2"), outsider.address);
    await expect(faucet.claim(ethers.ZeroAddress, 1)).to.be.revert(ethers);
    await expect(faucet.claim(recipient.address, 0)).to.be.revert(ethers);
    await expect(faucet.claim(recipient.address, ethers.parseEther("2") + 1n)).to.be.revert(ethers);
    const beforePausedClaim = await token.balanceOf(recipient.address);
    await faucet.connect(pauser).pause();
    await expect(faucet.connect(outsider).claim(recipient.address, 1)).to.be.revert(ethers);
    expect(await token.balanceOf(recipient.address)).to.equal(beforePausedClaim);
    await faucet.connect(pauser).unpause();
    await expect(faucet.connect(outsider).claim(recipient.address, 1)).to.emit(faucet, "FaucetClaimed");

    const disabled = (await proxy(ethers, "TestFaucet", [
      admin.address, upgrader.address, pauser.address, await token.getAddress(), 1, false,
    ])).contract;
    await expect(disabled.claim(recipient.address, 1)).to.be.revert(ethers);
  });

  it("blocks new vesting schedules while paused but preserves beneficiary withdrawal of already-vested funds", async function () {
    const { ethers, networkHelpers, signers } = await context();
    const [admin, upgrader, pauser, beneficiary] = signers;
    const token = await ethers.deployContract("LinkisToken", [ethers.parseEther("1000"), admin.address, beneficiary.address]);
    const escrow = (await proxy(ethers, "VestingEscrow", [
      admin.address, upgrader.address, pauser.address, admin.address, await token.getAddress(),
    ])).contract;
    const scheduleId = ethers.id("pause-withdraw-policy");
    const blockedId = ethers.id("pause-blocks-new-schedule");
    const amount = ethers.parseEther("30");
    await token.connect(admin).transfer(await escrow.getAddress(), amount);
    await escrow.connect(admin).create(scheduleId, beneficiary.address, amount);
    await escrow.connect(pauser).pause();
    await expect(escrow.connect(admin).create(blockedId, beneficiary.address, 1)).to.be.revert(ethers);
    await networkHelpers.time.increase(15 * 86_400);
    const before = await token.balanceOf(beneficiary.address);
    await escrow.connect(beneficiary).withdraw(scheduleId);
    expect(await token.balanceOf(beneficiary.address)).to.be.greaterThan(before);
    expect((await escrow.schedules(scheduleId)).released).to.be.greaterThan(0n);
  });
});

describe("signature and token-callback hardening", function () {
  it("exercises ERC20Permit deadline, nonce replay and EIP-712 domain separation", async function () {
    const { ethers, networkHelpers, signers } = await context();
    const [owner, remainder, spender] = signers;
    const token = await ethers.deployContract("LinkisToken", [ethers.parseEther("1000"), owner.address, remainder.address]);
    const chainId = (await ethers.provider.getNetwork()).chainId;
    const domain = { name: "Linkis", version: "1", chainId, verifyingContract: await token.getAddress() };
    const types = { Permit: [
      { name: "owner", type: "address" }, { name: "spender", type: "address" },
      { name: "value", type: "uint256" }, { name: "nonce", type: "uint256" },
      { name: "deadline", type: "uint256" },
    ] };
    const deadline = BigInt(await networkHelpers.time.latest()) + 3_600n;
    const permit = { owner: owner.address, spender: spender.address, value: 17n, nonce: 0n, deadline };
    const signature = ethers.Signature.from(await owner.signTypedData(domain, types, permit));
    await token.permit(owner.address, spender.address, permit.value, deadline, signature.v, signature.r, signature.s);
    expect(await token.allowance(owner.address, spender.address)).to.equal(permit.value);
    expect(await token.nonces(owner.address)).to.equal(1n);
    await expect(token.permit(owner.address, spender.address, permit.value, deadline, signature.v, signature.r, signature.s)).to.be.revert(ethers);

    const expiredDeadline = BigInt(await networkHelpers.time.latest()) - 1n;
    const expiredPermit = { ...permit, value: 18n, nonce: 1n, deadline: expiredDeadline };
    const expired = ethers.Signature.from(await owner.signTypedData(domain, types, expiredPermit));
    await expect(token.permit(owner.address, spender.address, expiredPermit.value, expiredDeadline, expired.v, expired.r, expired.s)).to.be.revert(ethers);

    const wrongDomainPermit = { ...permit, value: 19n, nonce: 1n };
    const wrongDomain = { ...domain, chainId: chainId + 1n };
    const crossDomain = ethers.Signature.from(await owner.signTypedData(wrongDomain, types, wrongDomainPermit));
    await expect(token.permit(owner.address, spender.address, wrongDomainPermit.value, deadline, crossDomain.v, crossDomain.r, crossDomain.s)).to.be.revert(ethers);
    expect(await token.nonces(owner.address)).to.equal(1n);
  });

  it("rejects a mathematically equivalent high-s Coordinator signature", async function () {
    const { ethers, networkHelpers, signers } = await context();
    const [admin, upgrader, pauser] = signers;
    const wallets = sortedByAddress(fixedWallets(ethers));
    const stakeTok = await stakeToken(ethers, admin);
    const stakeVault = await stakeVaultWith(ethers, networkHelpers, admin, stakeTok,
      wallets.map((wallet: any) => ({ wallet, units: 1 })));
    expect(quorumOf(5)).to.equal(4);
    const verifier = (await verifierOn(ethers, stakeVault, admin, upgrader, pauser)).proxy;
    const digest = ethers.id("high-s-malleability");
    const records = sortedSignatures(wallets, digest).slice(0, 4);
    expect(await verifier.verify(digest, records.map((record) => record.signature))).to.equal(true);

    const original = ethers.Signature.from(records[0].signature);
    const curveOrder = BigInt("0xfffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141");
    const highS = curveOrder - BigInt(original.s);
    const highV = original.v === 27 ? 28 : 27;
    const malleable = ethers.concat([original.r, ethers.toBeHex(highS, 32), ethers.toBeHex(highV, 1)]);
    const signatures = records.map((record, index) => index === 0 ? malleable : record.signature);
    await expect(verifier.verify(digest, signatures)).to.be.revert(ethers);
  });

  it("rejects same-cashout token callback reentry and conserves Vault balances", async function () {
    const { ethers, networkHelpers, signers } = await context();
    const [admin, upgrader, pauser, recipient, submitter] = signers;
    const wallets = sortedByAddress(fixedWallets(ethers));
    // The reward token here is a CallbackERC20 built for the reentry probe, so
    // the stake sits in a plain LinkisToken of its own.
    const stakeTok = await stakeToken(ethers, admin);
    const stakeVault = await stakeVaultWith(ethers, networkHelpers, admin, stakeTok,
      wallets.map((wallet: any) => ({ wallet, units: 1 })));
    expect(quorumOf(5)).to.equal(4);
    const verifier = (await verifierOn(ethers, stakeVault, admin, upgrader, pauser)).proxy;
    const token = await ethers.deployContract("CallbackERC20", [ethers.parseEther("1000")]);
    const treasury = (await proxy(ethers, "RewardTreasury", [
      admin.address, upgrader.address, pauser.address, admin.address, await token.getAddress(), ethers.parseEther("400"),
    ])).contract;
    const emission = (await proxy(ethers, "EmissionController", [
      admin.address, upgrader.address, pauser.address, ethers.parseEther("1000"),
      BigInt(await networkHelpers.time.latest()) - 4n * 365n * 86_400n,
    ])).contract;
    const vault = (await proxy(ethers, "RewardVault", [
      admin.address, upgrader.address, pauser.address, await token.getAddress(), await verifier.getAddress(),
    ])).contract;
    await vault.connect(admin).configureRewardSource(await treasury.getAddress(), await emission.getAddress());
    await treasury.connect(admin).grantRole(await treasury.REWARD_ROOT_ROLE(), await vault.getAddress());
    await emission.connect(admin).grantRole(await emission.REWARD_DISTRIBUTOR_ROLE(), await vault.getAddress());
    await token.transfer(await treasury.getAddress(), ethers.parseEther("400"));

    const chainId = (await ethers.provider.getNetwork()).chainId;
    const cashout = {
      protocolVersion: 1n,
      sourceNetworkId: 666n,
      sourceL1Height: 100n,
      sourceAppHash: ethers.id("callback-app-hash"),
      cashoutId: ethers.id("callback-cashout"),
      recipient: recipient.address,
      amount: ethers.parseEther("10"),
      nonce: 71n,
      destinationChainId: chainId,
      destinationContract: await vault.getAddress(),
      expiry: BigInt(await networkHelpers.time.latest()) + 3_600n,
    };
    const domain = { name: "Linkis RewardVault", version: "1", chainId, verifyingContract: await vault.getAddress() };
    const types = { Cashout: [
      { name: "protocolVersion", type: "uint256" }, { name: "sourceNetworkId", type: "uint256" },
      { name: "sourceL1Height", type: "uint256" }, { name: "sourceAppHash", type: "bytes32" },
      { name: "cashoutId", type: "bytes32" }, { name: "recipient", type: "address" },
      { name: "amount", type: "uint256" }, { name: "nonce", type: "uint256" },
      { name: "destinationChainId", type: "uint256" }, { name: "destinationContract", type: "address" },
      { name: "expiry", type: "uint256" },
    ] };
    const digest = ethers.TypedDataEncoder.hash(domain, types, cashout);
    const signatures = sortedSignatures(wallets, digest).slice(0, 4).map((record) => record.signature);
    const callback = vault.interface.encodeFunctionData("execute", [cashout, signatures]);
    await token.arm(await vault.getAddress(), callback);

    const recipientBefore = await token.balanceOf(recipient.address);
    const treasuryBefore = await token.balanceOf(await treasury.getAddress());
    await expect(vault.connect(submitter).execute(cashout, signatures)).to.emit(vault, "CashoutExecuted");
    expect(await token.callbackAttempted()).to.equal(true);
    expect(await token.callbackSucceeded()).to.equal(false);
    expect(await token.balanceOf(recipient.address)).to.equal(recipientBefore + cashout.amount);
    expect(await token.balanceOf(await treasury.getAddress())).to.equal(treasuryBefore - cashout.amount);
    expect(await token.balanceOf(await vault.getAddress())).to.equal(0n);
    expect(await emission.emitted()).to.equal(cashout.amount);
    expect(await treasury.released()).to.equal(cashout.amount);
    expect(await vault.executed(cashout.cashoutId)).to.equal(true);
    expect(await vault.nonceUsed(cashout.nonce)).to.equal(true);
  });
});
