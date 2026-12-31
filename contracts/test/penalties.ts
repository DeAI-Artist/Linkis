import { expect } from "chai";
import { network } from "hardhat";

import { trackedConnection } from "./branch-coverage.js";
import { proxyOf } from "./reward-stack.js";
import { MIN_LOCK, UNIT, quorumSet, signed, sortedByAddress, verifierOn } from "./stake-quorum.js";

// What a challenge to a provider's token count can cost, on the signatures of
// the layer one's seats: part of the provider's bond, or the client's deposit.
describe("penalties and forfeits", function () {
  async function fixture() {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, operator, client, treasury, stranger] = await ethers.getSigners();
    const set = await quorumSet(ethers, networkHelpers, admin, 4, 30);
    const { proxy: verifier } = await verifierOn(ethers, set.vault, admin, admin, admin);
    await set.vault.configureVerifier(await verifier.getAddress());
    const seats = sortedByAddress(set.wallets);
    await verifier.publishSeats(1n, seats.map((w: any) => w.address), signed(seats, await verifier.seatsDigest(1n, seats.map((w: any) => w.address))));

    const chat = ethers.encodeBytes32String("chat"), id = ethers.encodeBytes32String("liar");
    const services = await proxyOf(ethers, "ServiceRegistry", "initialize", [admin.address, admin.address, admin.address, admin.address]);
    await services.registerService(chat, ethers.id("chat"), 1);
    const registry = await proxyOf(ethers, "ProviderRegistry", "initialize", [admin.address, admin.address, admin.address, admin.address]);
    const bond = UNIT * 500n;
    await registry.configureStaking(await set.token.getAddress(), await services.getAddress(), bond);
    await set.token.transfer(operator.address, bond * 3n);
    await set.token.connect(operator).approve(await registry.getAddress(), ethers.MaxUint256);
    const join = () => registry.connect(operator).register(id, operator.address, ethers.id("key"), ethers.id("meta"), [chat], bond);
    await join();
    const penalty = (over: any = {}) => ({ id, registration: 1n, amount: UNIT * 10n, claimant: client.address, rewardBps: 1000n, evidence: ethers.id("request 1"), ...over });
    const penalize = async (p: any, by: any[] = seats.slice(0, 3)) => registry.connect(stranger).penalize(p, signed(by, await registry.penaltyDigest(p)));
    return { ethers, networkHelpers, admin, operator, client, treasury, stranger, ...set, verifier, seats, services, registry, bond, id, join, penalty, penalize };
  }

  it("takes a judged part of the bond, once, and shares it between the client and the treasury", async function () {
    const t = await fixture();
    await expect(t.penalize(t.penalty())).to.be.revertedWithCustomError(t.registry, "NotConfigured");
    await expect(t.registry.connect(t.stranger).configurePenalties(await t.verifier.getAddress(), t.treasury.address)).to.be.revert(t.ethers);
    await expect(t.registry.configurePenalties(t.ethers.ZeroAddress, t.treasury.address)).to.be.revertedWith("zero address");
    await expect(t.registry.configurePenalties(await t.verifier.getAddress(), t.treasury.address)).to.emit(t.registry, "PenaltiesConfigured");

    const changes = await t.registry.changeCount(), took = UNIT * 10n;
    await expect(t.penalize(t.penalty())).to.emit(t.registry, "ProviderPenalized")
      .withArgs(t.id, t.ethers.id("request 1"), t.client.address, took, UNIT, t.bond - took);
    expect(await t.token.balanceOf(t.client.address)).to.equal(UNIT);
    expect(await t.token.balanceOf(t.treasury.address)).to.equal(took - UNIT);
    expect((await t.registry.providers(t.id)).bond).to.equal(t.bond - took);
    expect(await t.registry.totalBonded()).to.equal(t.bond - took);
    expect(await t.token.balanceOf(await t.registry.getAddress())).to.equal(t.bond - took);
    // The layer one reads the new bond as it does any other change.
    expect(await t.registry.changeCount()).to.equal(changes + 1n);
    const [, views] = await t.registry.changesSince(changes, 10);
    expect(views[0].bond).to.equal(t.bond - took);
    await expect(t.penalize(t.penalty())).to.be.revertedWithCustomError(t.registry, "AlreadyPenalized");
    await expect(t.penalize(t.penalty({ amount: UNIT }))).to.be.revertedWithCustomError(t.registry, "AlreadyPenalized");
  });

  it("does nothing the seats did not sign, or for anyone but the registration that did it", async function () {
    const t = await fixture();
    await t.registry.configurePenalties(await t.verifier.getAddress(), t.treasury.address);
    for (const wrong of [{ evidence: t.ethers.ZeroHash }, { amount: 0n }, { claimant: t.ethers.ZeroAddress }, { rewardBps: 1001n }])
      await expect(t.penalize(t.penalty(wrong))).to.be.revertedWithCustomError(t.registry, "InvalidPenalty");
    await expect(t.penalize(t.penalty(), t.seats.slice(0, 2))).to.be.revertedWithCustomError(t.verifier, "ThresholdNotReached");
    // The digest is plain EIP-712, which is what the layer one computes it by.
    const { chainId } = await t.ethers.provider.getNetwork();
    expect(await t.registry.penaltyDigest(t.penalty())).to.equal(t.ethers.TypedDataEncoder.hash(
      { name: "Linkis ProviderRegistry", version: "1", chainId, verifyingContract: await t.registry.getAddress() },
      { Penalty: [["bytes32", "id"], ["uint64", "registration"], ["uint256", "amount"], ["address", "claimant"], ["uint16", "rewardBps"], ["bytes32", "evidence"]].map(([type, name]) => ({ type, name })) },
      t.penalty()));
    expect(await t.vault.forfeitDigest(t.client.address, 7n, t.ethers.id("request 1"))).to.equal(t.ethers.TypedDataEncoder.hash(
      { name: "Linkis StakeVault", version: "1", chainId, verifyingContract: await t.vault.getAddress() },
      { Forfeit: [["address", "account"], ["uint256", "amount"], ["bytes32", "evidence"]].map(([type, name]) => ({ type, name })) },
      { account: t.client.address, amount: 7n, evidence: t.ethers.id("request 1") }));
    const signatures = signed(t.seats, await t.registry.penaltyDigest(t.penalty()));
    for (const changed of [{ amount: UNIT * 11n }, { claimant: t.stranger.address }, { rewardBps: 0n }, { evidence: t.ethers.id("request 2") }])
      await expect(t.registry.penalize(t.penalty(changed), signatures)).to.be.revert(t.ethers);
    await expect(t.penalize(t.penalty({ registration: 2n }))).to.be.revertedWithCustomError(t.registry, "InvalidProvider");
    await expect(t.penalize(t.penalty({ id: t.ethers.encodeBytes32String("nobody") }))).to.be.revertedWithCustomError(t.registry, "InvalidProvider");
    expect((await t.registry.providers(t.id)).bond).to.equal(t.bond);
  });

  it("still reaches the bond of a provider that is leaving, and never more than there is", async function () {
    const t = await fixture();
    await t.registry.configurePenalties(await t.verifier.getAddress(), t.treasury.address);
    await t.registry.connect(t.operator).deregister(t.id);
    await expect(t.penalize(t.penalty({ amount: t.ethers.MaxUint256 }))).to.emit(t.registry, "ProviderPenalized")
      .withArgs(t.id, t.ethers.id("request 1"), t.client.address, t.bond, t.bond / 10n, 0n);
    await t.networkHelpers.time.increase(7 * 24 * 60 * 60 + 1);
    await expect(t.registry.connect(t.operator).withdraw(t.id)).to.emit(t.registry, "BondWithdrawn").withArgs(t.id, t.operator.address, 0n);
    // Whoever takes the name next does not answer for the one before.
    await t.join();
    await expect(t.penalize(t.penalty({ evidence: t.ethers.id("request 2") }))).to.be.revertedWithCustomError(t.registry, "InvalidProvider");
    expect(await t.registry.totalBonded()).to.equal(t.bond);
  });

  it("takes a lost deposit out of the stake, then out of what is unbonding, and tells the layer one", async function () {
    const t = await fixture();
    const account = t.seats[3].connect(t.ethers.provider), first = t.ethers.id("request 1"), deposit = 10n ** 18n;
    const forfeit = async (amount: bigint, evidence: string, who = account.address) =>
      t.vault.connect(t.stranger).forfeit(who, amount, evidence, signed(t.seats.slice(0, 3), await t.vault.forfeitDigest(who, amount, evidence)));
    await expect(forfeit(deposit, first)).to.be.revertedWith("not configured");
    await expect(t.vault.connect(t.stranger).configureTreasury(t.treasury.address)).to.be.revert(t.ethers);
    await expect(t.vault.configureTreasury(await t.vault.getAddress())).to.be.revertedWith("invalid treasury");
    await t.vault.configureTreasury(t.treasury.address);

    const unlock = await t.vault.unlockAt(account.address), before = await t.vault.totalStaked();
    const tx = await forfeit(deposit, first);
    await expect(tx).to.emit(t.vault, "Unstaked").withArgs(account.address, deposit, 1n, unlock)
      .and.to.emit(t.vault, "BandwidthChanged").withArgs(account.address, 29n, 0n)
      .and.to.emit(t.vault, "Forfeited").withArgs(account.address, first, deposit);
    expect(await t.vault.staked(account.address)).to.equal(UNIT * 30n - deposit);
    expect(await t.vault.totalStaked()).to.equal(before - deposit);
    expect(await t.token.balanceOf(t.treasury.address)).to.equal(deposit);
    await expect(forfeit(deposit, first)).to.be.revertedWith("already forfeited");
    await expect(forfeit(UNIT + 1n, t.ethers.id("too much"))).to.be.revertedWith("invalid forfeit");
    await expect(t.vault.forfeit(account.address, deposit, t.ethers.id("unsigned"), signed(t.seats.slice(0, 2), await t.vault.forfeitDigest(account.address, deposit, t.ethers.id("unsigned")))))
      .to.be.revertedWithCustomError(t.verifier, "ThresholdNotReached");

    // Asking for the stake back does not save the deposit.
    await t.networkHelpers.time.increase(MIN_LOCK + 1);
    const all = await t.vault.staked(account.address);
    await t.vault.connect(account).unstake(all);
    await expect(forfeit(deposit, t.ethers.id("request 2"))).to.emit(t.vault, "Forfeited").withArgs(account.address, t.ethers.id("request 2"), deposit)
      .and.not.to.emit(t.vault, "Unstaked");
    expect(await t.vault.unbonding(account.address)).to.equal(all - deposit);
    // And an account with nothing left loses nothing, and holds up nobody.
    await expect(forfeit(deposit, t.ethers.id("request 3"), t.stranger.address)).to.emit(t.vault, "Forfeited").withArgs(t.stranger.address, t.ethers.id("request 3"), 0n);
    const held = await t.token.balanceOf(await t.vault.getAddress());
    expect(held).to.equal((await t.vault.totalStaked()) + (await t.vault.totalUnbonding()) + (await t.vault.totalFrozen()));
  });
});
