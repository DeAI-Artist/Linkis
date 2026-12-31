import { expect } from "chai";
import { network } from "hardhat";
import { trackedConnection } from "./branch-coverage.js";
import { CHAT, PROVIDER, rewardStack } from "./reward-stack.js";

async function context() {
  const connection = trackedConnection(await network.create());
  const signers = await connection.ethers.getSigners();
  return { ...connection, signers };
}

async function proxy(ethers: any, name: string, initializer: string, args: any[], signer?: any) {
  const implementation = await ethers.deployContract(name, [], signer);
  const data = implementation.interface.encodeFunctionData(initializer, args);
  const raw = await ethers.deployContract("LinkisERC1967Proxy", [await implementation.getAddress(), data], signer);
  return ethers.getContractAt(name, await raw.getAddress(), signer);
}

async function multisigCall(multisig: any, owners: any[], target: any, data: string, value = 0n) {
  const transactionNonce = await multisig.nonce();
  const id = await multisig.transactionId(target, value, data, transactionNonce);
  await multisig.connect(owners[0]).submit(target, value, data);
  await multisig.connect(owners[1]).approve(id);
  await multisig.connect(owners[2]).approve(id);
  return multisig.connect(owners[0]).execute(target, value, data, transactionNonce);
}

describe("development governance", function () {
  it("enforces 3-of-5 ownership, unique approvals, nonce replay protection and successful execution", async function () {
    const { ethers, signers } = await context();
    const owners = signers.slice(0, 5);
    const recipient = signers[6];
    const multisig = await ethers.deployContract("DevelopmentMultisig", [owners.map((owner) => owner.address)]);
    await owners[0].sendTransaction({ to: await multisig.getAddress(), value: 10n });
    const data = "0x";
    const nonce = await multisig.nonce();
    const id = await multisig.transactionId(recipient.address, 7n, data, nonce);

    await expect(multisig.connect(signers[7]).submit(recipient.address, 7n, data)).to.be.revert(ethers);
    await expect(multisig.connect(owners[0]).execute(ethers.ZeroAddress, 0, data, 0)).to.be.revert(ethers);
    await expect(multisig.connect(owners[0]).execute(recipient.address, 0, data, 999)).to.be.revert(ethers);
    await expect(multisig.connect(owners[1]).approve(ethers.id("unknown"))).to.be.revert(ethers);
    await expect(multisig.connect(owners[0]).submit(ethers.ZeroAddress, 0, data)).to.be.revert(ethers);
    await expect(multisig.connect(owners[0]).submit(recipient.address, 7n, data)).to.emit(multisig, "Submitted");
    await expect(multisig.connect(owners[0]).approve(id)).to.be.revert(ethers);
    await multisig.connect(owners[1]).approve(id);
    await expect(multisig.connect(owners[0]).execute(recipient.address, 7n, data, nonce)).to.be.revert(ethers);
    await multisig.connect(owners[2]).approve(id);
    const before = await ethers.provider.getBalance(recipient.address);
    await expect(multisig.connect(owners[4]).execute(recipient.address, 7n, data, nonce)).to.emit(multisig, "Executed");
    expect(await ethers.provider.getBalance(recipient.address)).to.equal(before + 7n);
    await expect(multisig.connect(owners[3]).execute(recipient.address, 7n, data, nonce)).to.be.revert(ethers);
    await expect(multisig.connect(owners[3]).approve(id)).to.be.revert(ethers);

    await expect(ethers.deployContract("DevelopmentMultisig", [[owners[0].address, owners[0].address, ...owners.slice(2, 5).map((owner) => owner.address)]])).to.be.revert(ethers);
    await expect(ethers.deployContract("DevelopmentMultisig", [[ethers.ZeroAddress, ...owners.slice(1, 5).map((owner) => owner.address)]])).to.be.revert(ethers);
  });

  it("separates timelock proposer, executor and emergency guardian and applies the configured delay", async function () {
    const { ethers, networkHelpers, signers } = await context();
    const owners = signers.slice(0, 5);
    const ownerAddresses = owners.map((owner) => owner.address);
    const proposer = await ethers.deployContract("DevelopmentMultisig", [ownerAddresses]);
    const executor = await ethers.deployContract("DevelopmentMultisig", [ownerAddresses]);
    const guardian = await ethers.deployContract("DevelopmentMultisig", [ownerAddresses]);
    const delay = 3600n;
    const timelock = await ethers.deployContract("LinkisTimelock", [delay, [await proposer.getAddress()], [await executor.getAddress()], ethers.ZeroAddress]);
    const registry = await proxy(ethers, "CoordinatorRegistry", "initialize", [await timelock.getAddress(), await timelock.getAddress(), await guardian.getAddress(), signers.slice(8, 13).map((signer) => signer.address)]);
    const v2 = await ethers.deployContract("CoordinatorRegistryV2");
    const targetData = registry.interface.encodeFunctionData("upgradeToAndCall", [await v2.getAddress(), "0x"]);
    const salt = ethers.id("proposal-1");
    const predecessor = ethers.ZeroHash;

    await expect(timelock.schedule(await registry.getAddress(), 0, targetData, predecessor, salt, delay)).to.be.revert(ethers);
    const scheduleData = timelock.interface.encodeFunctionData("schedule", [await registry.getAddress(), 0, targetData, predecessor, salt, delay]);
    await multisigCall(proposer, owners, await timelock.getAddress(), scheduleData);

    const executeData = timelock.interface.encodeFunctionData("execute", [await registry.getAddress(), 0, targetData, predecessor, salt]);
    const earlyNonce = await executor.nonce();
    const earlyId = await executor.transactionId(await timelock.getAddress(), 0, executeData, earlyNonce);
    await executor.connect(owners[0]).submit(await timelock.getAddress(), 0, executeData);
    await executor.connect(owners[1]).approve(earlyId);
    await executor.connect(owners[2]).approve(earlyId);
    await expect(executor.connect(owners[0]).execute(await timelock.getAddress(), 0, executeData, earlyNonce)).to.be.revert(ethers);

    await networkHelpers.time.increase(Number(delay) + 1);
    await executor.connect(owners[0]).execute(await timelock.getAddress(), 0, executeData, earlyNonce);
    const upgraded = await ethers.getContractAt("CoordinatorRegistryV2", await registry.getAddress());
    expect(await upgraded.version()).to.equal(2n);
    expect(await upgraded.active(signers[8].address)).to.equal(true);

    await expect(registry.connect(owners[0]).pause()).to.be.revert(ethers);
    const pauseData = registry.interface.encodeFunctionData("pause");
    await multisigCall(guardian, owners, await registry.getAddress(), pauseData);
    expect(await registry.paused()).to.equal(true);
    expect(await proposer.getAddress()).not.to.equal(await executor.getAddress());
    expect(await executor.getAddress()).not.to.equal(await guardian.getAddress());
  });
});

describe("RewardDistributorV1", function () {
  it("couples emission, treasury release and the accounts in one transaction", async function () {
    const { ethers, networkHelpers, signers } = await context();
    const [admin, upgrader, pauser, root, provider, coordinator, outsider] = signers;
    const supply = ethers.parseEther("1000");
    const now = await networkHelpers.time.latest();
    const token = await ethers.deployContract("LinkisToken", [supply, admin.address, outsider.address]);
    const treasury = await proxy(ethers, "RewardTreasury", "initialize", [admin.address, upgrader.address, pauser.address, admin.address, await token.getAddress(), supply * 40n / 100n]);
    const emission = await proxy(ethers, "EmissionController", "initializeWithDistributor", [admin.address, upgrader.address, pauser.address, admin.address, supply, now - 4 * 365 * 86400]);
    const accounts = await proxy(ethers, "RewardAccounts", "initialize", [admin.address, upgrader.address, pauser.address, admin.address, await token.getAddress()]);
    const distributor = await proxy(ethers, "RewardDistributorV1", "initialize", [admin.address, upgrader.address, pauser.address, root.address, await treasury.getAddress(), await emission.getAddress(), await accounts.getAddress()]);
    await treasury.grantRole(await treasury.REWARD_ROOT_ROLE(), await distributor.getAddress());
    await emission.grantRole(await emission.REWARD_DISTRIBUTOR_ROLE(), await distributor.getAddress());
    await accounts.grantRole(await accounts.CREDIT_ROLE(), await distributor.getAddress());
    await token.transfer(await treasury.getAddress(), supply * 40n / 100n);

    const providerAmount = ethers.parseEther("19.6");
    const coordinatorAmount = ethers.parseEther("0.4");
    const [mine, theirs] = [ethers.id("provider account"), ethers.id("coordinator account")];
    const credits = [{ account: mine, owner: provider.address, amount: providerAmount }, { account: theirs, owner: coordinator.address, amount: coordinatorAmount }];
    const total = providerAmount + coordinatorAmount;
    expect(await emission.maximumEmissionAt(ethers.MaxUint256)).to.be.lte(supply * 40n / 100n);
    await expect(distributor.connect(outsider).distribute(3, now, credits, providerAmount)).to.be.revert(ethers);
    await expect(distributor.connect(root).distribute(3, now, credits, providerAmount)).to.emit(distributor, "RewardsDistributed").withArgs(3, providerAmount, coordinatorAmount);
    expect(await emission.emitted()).to.equal(total);
    expect(await treasury.released()).to.equal(total);
    expect(await token.balanceOf(await accounts.getAddress())).to.equal(total);
    expect(await distributor.providerReleased()).to.equal(providerAmount);
    expect(await distributor.coordinatorReleased()).to.equal(coordinatorAmount);
    expect(await accounts.accountOf(mine)).to.deep.equal([provider.address, providerAmount, 0n]);

    const beforeFailed = await emission.emitted();
    const one = [{ account: mine, owner: provider.address, amount: 1n }];
    await expect(distributor.connect(root).distribute(4, now, [], 0)).to.be.revertedWith("invalid distribution");
    await expect(distributor.connect(root).distribute(4, now, one, 2)).to.be.revertedWith("invalid distribution");
    await expect(distributor.connect(root).distribute(4, now, [{ ...one[0], amount: ethers.parseEther("259") }], 0)).to.be.revert(ethers);
    expect(await emission.emitted()).to.equal(beforeFailed);

    await distributor.connect(pauser).pause();
    await expect(distributor.connect(root).distribute(4, now, one, 1)).to.be.revert(ethers);
    await distributor.connect(pauser).unpause();
    await expect(distributor.connect(outsider).setAccounts(await accounts.getAddress())).to.be.revert(ethers);
    await expect(distributor.setAccounts(ethers.ZeroAddress)).to.be.revertedWith("zero address");
    const stranger = await ethers.deployContract("LinkisToken", [supply, admin.address, outsider.address]);
    const elsewhere = await proxy(ethers, "RewardAccounts", "initialize", [admin.address, upgrader.address, pauser.address, admin.address, await stranger.getAddress()]);
    await expect(distributor.setAccounts(await elsewhere.getAddress())).to.be.revertedWith("reward token mismatch");
    const next = await proxy(ethers, "RewardAccounts", "initialize", [admin.address, upgrader.address, pauser.address, await distributor.getAddress(), await token.getAddress()]);
    await expect(distributor.setAccounts(await next.getAddress())).to.emit(distributor, "AccountsSet").withArgs(await accounts.getAddress(), await next.getAddress());
    await distributor.connect(root).distribute(4, now, one, 1);
    expect(await next.totalHeld()).to.equal(1n);
    // What the first one holds is still released there.
    await networkHelpers.time.increase(3650 * 86400);
    await accounts.connect(provider).withdraw([mine]);
    await accounts.connect(coordinator).withdraw([theirs]);
    expect(await token.balanceOf(provider.address)).to.be.closeTo(providerAmount, 10n ** 11n);
    expect(await token.balanceOf(coordinator.address)).to.be.closeTo(coordinatorAmount, 10n ** 10n);
  });

  it("initializes treasury proxies atomically and makes circular token binding admin-only and one-shot", async function () {
    const { ethers, signers } = await context();
    const [admin, upgrader, pauser, distributor, outsider] = signers;
    const treasury = await proxy(ethers, "RewardTreasury", "initializeBootstrap", [admin.address, upgrader.address, pauser.address, distributor.address, 400n]);
    const token = await ethers.deployContract("LinkisToken", [1000n, admin.address, outsider.address]);
    await expect(treasury.connect(outsider).configureToken(await token.getAddress())).to.be.revert(ethers);
    await expect(treasury.configureToken(await token.getAddress())).to.emit(treasury, "TokenConfigured");
    await expect(treasury.configureToken(await token.getAddress())).to.be.revert(ethers);
    await expect(treasury.initializeBootstrap(admin.address, upgrader.address, pauser.address, distributor.address, 400n)).to.be.revert(ethers);
  });

  it("is exercised by the permissionless settlement of an attested epoch without a treasury bypass", async function () {
    const connection = await context();
    const f = await rewardStack(connection);
    const facts = f.providerFacts("provider-a", { [CHAT]: 100n });
    const account = await f.join("provider-a", f.manager, 17_000_000n);
    const { attestation, receipt } = await f.publish(3, [[PROVIDER, f.manager.address, facts]], { [CHAT]: 100n });
    const day = BigInt(await f.emission.maximumEmissionAt(attestation.epochEnd)) - BigInt(await f.emission.maximumEmissionAt(attestation.epochStart));
    const amount = day / 100n * 100n * 98n / 100n;
    await expect(connection.ethers.provider.getTransactionReceipt(receipt.hash)).to.eventually.have.property("status", 1);
    expect(await f.emission.emitted()).to.equal(amount);
    expect(await f.treasury.released()).to.equal(amount);
    expect(await f.distributor.providerReleased()).to.equal(amount);
    expect(await f.heldBy(account)).to.equal(amount);
  });
});
