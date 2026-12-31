import { expect } from "chai";
import { network } from "hardhat";

import { trackedConnection } from "./branch-coverage.js";
import { MIN_LOCK, UNIT, quorumSet, signed, sortedByAddress, verifierOn } from "./stake-quorum.js";

// Unbonding. Past its lock, stake leaves an account at once, so it stops
// weighing on both chains, but it stays in the vault, freezable, for
// UNBONDING_PERIOD before it can be withdrawn. Before this, unstake paid out
// in the same transaction: a seat past its lock could sign two conflicting
// votes and take its stake out before the seats' freeze reached the vault.
const UNBONDING = 7 * 24 * 60 * 60;

describe("unbonding", function () {
  // Four holders of 30 units each, every lock already run out, and the
  // verifier wired in so a freeze can be attested.
  async function fixture() {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, treasury] = await ethers.getSigners();
    const set = await quorumSet(ethers, networkHelpers, admin, 4, 30);
    const { proxy: verifier } = await verifierOn(ethers, set.vault, admin, admin, admin);
    await set.vault.configureVerifier(await verifier.getAddress());
    const wallets = sortedByAddress(set.wallets).map((wallet: any) => wallet.connect(ethers.provider));
    await networkHelpers.time.increase(MIN_LOCK + 1);
    const vaultAddress = await set.vault.getAddress();
    // Every token the vault holds is someone's stake, on its way out, or frozen.
    const accounted = async () => {
      const held = await set.token.balanceOf(vaultAddress);
      const parts = (await set.vault.totalStaked()) + (await set.vault.totalUnbonding()) + (await set.vault.totalFrozen());
      expect(held).to.equal(parts);
    };
    return { ethers, networkHelpers, admin, treasury, ...set, wallets, verifier, vaultAddress, accounted };
  }

  async function freezeWith(t: any, victim: any, others: any[]) {
    const evidence = t.ethers.id(`equivocation by ${victim.address}`);
    const digest = await t.vault.freezeDigest(victim.address, evidence);
    return t.vault.freeze(victim.address, evidence, signed(others, digest));
  }

  it("takes the stake out of every weight at once and keeps the tokens in the vault", async function () {
    const t = await fixture();
    const holder = t.wallets[0];
    expect(await t.vault.UNBONDING_PERIOD()).to.equal(BigInt(UNBONDING));
    const unlock = await t.vault.unlockAt(holder.address);
    const held = await t.token.balanceOf(t.vaultAddress);

    const tx = await t.vault.connect(holder).unstake(UNIT * 10n);
    const at = BigInt((await tx.getBlock())!.timestamp);
    // The layer one reads Unstaked and BandwidthChanged and nothing else, so
    // they carry exactly what the immediate unstake used to.
    await expect(tx).to.emit(t.vault, "Unstaked").withArgs(holder.address, UNIT * 10n, 10n, unlock)
      .and.to.emit(t.vault, "BandwidthChanged").withArgs(holder.address, 20n, 0n)
      .and.to.emit(t.vault, "UnbondingStarted").withArgs(holder.address, UNIT * 10n, UNIT * 10n, at + BigInt(UNBONDING));

    expect(await t.vault.staked(holder.address)).to.equal(UNIT * 20n);
    expect(await t.vault.bandwidthOf(holder.address)).to.equal(20n);
    expect(await t.vault.totalBandwidth()).to.equal(110n);
    expect(await t.verifier.signingTotal()).to.equal(110n);
    expect(await t.vault.unbonding(holder.address)).to.equal(UNIT * 10n);
    expect(await t.vault.withdrawableAt(holder.address)).to.equal(at + BigInt(UNBONDING));
    expect(await t.vault.totalUnbonding()).to.equal(UNIT * 10n);
    expect(await t.token.balanceOf(t.vaultAddress)).to.equal(held);
    expect(await t.token.balanceOf(holder.address)).to.equal(0n);
    await t.accounted();
  });

  it("pays out only when the wait is over, and only once", async function () {
    const t = await fixture();
    const holder = t.wallets[1];
    await t.vault.connect(holder).unstake(UNIT * 10n);
    const ready = await t.vault.withdrawableAt(holder.address);

    await expect(t.vault.connect(holder).withdraw()).to.be.revertedWith("unbonding");
    await t.networkHelpers.time.setNextBlockTimestamp(ready - 1n);
    await expect(t.vault.connect(holder).withdraw()).to.be.revertedWith("unbonding");

    await t.networkHelpers.time.setNextBlockTimestamp(ready);
    await expect(t.vault.connect(holder).withdraw()).to.emit(t.vault, "Withdrawn").withArgs(holder.address, UNIT * 10n);
    expect(await t.token.balanceOf(holder.address)).to.equal(UNIT * 10n);
    expect(await t.vault.unbonding(holder.address)).to.equal(0n);
    expect(await t.vault.withdrawableAt(holder.address)).to.equal(0n);
    expect(await t.vault.totalUnbonding()).to.equal(0n);
    await t.accounted();
    await expect(t.vault.connect(holder).withdraw()).to.be.revertedWith("nothing unbonding");
    await expect(t.vault.connect(t.wallets[2]).withdraw()).to.be.revertedWith("nothing unbonding");
  });

  it("restarts the wait for everything unbonding when more is asked for", async function () {
    const t = await fixture();
    const holder = t.wallets[2];
    await t.vault.connect(holder).unstake(UNIT * 5n);
    const first = await t.vault.withdrawableAt(holder.address);
    await t.networkHelpers.time.increase(3 * 24 * 60 * 60);
    const tx = await t.vault.connect(holder).unstake(UNIT * 5n);
    const second = BigInt((await tx.getBlock())!.timestamp) + BigInt(UNBONDING);
    await expect(tx).to.emit(t.vault, "UnbondingStarted").withArgs(holder.address, UNIT * 5n, UNIT * 10n, second);
    expect(await t.vault.withdrawableAt(holder.address)).to.equal(second);

    await t.networkHelpers.time.setNextBlockTimestamp(first);
    await expect(t.vault.connect(holder).withdraw()).to.be.revertedWith("unbonding");
    await t.networkHelpers.time.setNextBlockTimestamp(second);
    await expect(t.vault.connect(holder).withdraw()).to.emit(t.vault, "Withdrawn").withArgs(holder.address, UNIT * 10n);
    await t.accounted();
  });

  it("lets a freeze take what is still unbonding with the rest", async function () {
    const t = await fixture();
    const [victim, ...others] = t.wallets;
    await t.vault.connect(victim).unstake(UNIT * 10n);
    const unlock = await t.vault.unlockAt(victim.address);

    await expect(freezeWith(t, victim, others))
      .to.emit(t.vault, "Frozen").withArgs(victim.address, UNIT * 30n, 20n, unlock);
    expect(await t.vault.frozenStake(victim.address)).to.equal(UNIT * 30n);
    expect(await t.vault.totalFrozen()).to.equal(UNIT * 30n);
    expect(await t.vault.unbonding(victim.address)).to.equal(0n);
    expect(await t.vault.withdrawableAt(victim.address)).to.equal(0n);
    expect(await t.vault.totalUnbonding()).to.equal(0n);
    expect(await t.vault.totalBandwidth()).to.equal(90n);
    await t.accounted();

    await t.networkHelpers.time.increase(UNBONDING + 1);
    await expect(t.vault.connect(victim).withdraw()).to.be.revertedWith("frozen");
    await expect(t.vault.connect(victim).unstake(UNIT)).to.be.revertedWith("frozen");

    await t.vault.releaseFrozen(victim.address, t.treasury.address);
    expect(await t.token.balanceOf(t.treasury.address)).to.equal(UNIT * 30n);
    expect(await t.token.balanceOf(t.vaultAddress)).to.equal(UNIT * 90n);
    await t.accounted();
  });

  it("freezes an account that has already asked for all of its stake back", async function () {
    // The race this closes: an offender takes everything out of stake, then
    // signs two conflicting votes. Its weight is gone, but its tokens are not.
    const t = await fixture();
    const [victim, ...others] = t.wallets;
    await t.vault.connect(victim).unstake(UNIT * 30n);
    expect(await t.vault.staked(victim.address)).to.equal(0n);
    expect(await t.verifier.signingTotal()).to.equal(90n);
    const unlock = await t.vault.unlockAt(victim.address);

    await expect(freezeWith(t, victim, others))
      .to.emit(t.vault, "Frozen").withArgs(victim.address, UNIT * 30n, 0n, unlock);
    expect(await t.vault.frozenStake(victim.address)).to.equal(UNIT * 30n);
    expect(await t.vault.totalUnbonding()).to.equal(0n);
    expect(await t.vault.totalBandwidth()).to.equal(90n);
    await t.accounted();
    await t.networkHelpers.time.increase(UNBONDING + 1);
    await expect(t.vault.connect(victim).withdraw()).to.be.revertedWith("frozen");
  });

  it("leaves a freeze of an account with nothing unbonding as it was", async function () {
    const t = await fixture();
    const [victim, ...others] = t.wallets;
    await t.vault.connect(others[0]).unstake(UNIT * 10n);
    await expect(freezeWith(t, victim, others))
      .to.emit(t.vault, "Frozen").withArgs(victim.address, UNIT * 30n, 30n, await t.vault.unlockAt(victim.address));
    // Another holder's unbonding is untouched by it.
    expect(await t.vault.totalUnbonding()).to.equal(UNIT * 10n);
    expect(await t.vault.unbonding(others[0].address)).to.equal(UNIT * 10n);
    await t.accounted();
  });

  it("holds withdrawals while the vault is paused", async function () {
    const t = await fixture();
    const holder = t.wallets[3];
    await t.vault.connect(holder).unstake(UNIT * 10n);
    await t.networkHelpers.time.increase(UNBONDING + 1);
    await t.vault.connect(t.admin).pause();
    await expect(t.vault.connect(holder).withdraw()).to.be.revertedWithCustomError(t.vault, "EnforcedPause");
    await t.vault.connect(t.admin).unpause();
    await expect(t.vault.connect(holder).withdraw()).to.emit(t.vault, "Withdrawn").withArgs(holder.address, UNIT * 10n);
  });
});
