import { expect } from "chai";
import { network } from "hardhat";
import { trackedConnection } from "./branch-coverage.js";
import { CHAT, COORDINATOR, DAY, IMAGE, PROVIDER, SHARE_UNIT, VIDEO, WHOLE, kept, proxyOf, rewardStack } from "./reward-stack.js";

async function setup() {
  const connection = trackedConnection(await network.create());
  const stack = await rewardStack(connection);
  const signers = await connection.ethers.getSigners();
  return { ...stack, signers };
}

async function registrySetup() {
  const f = await setup();
  const registry = await proxyOf(f.ethers, "ProviderRegistry", "initialize", [f.admin.address, f.upgrader.address, f.pauser.address, f.manager.address]);
  await registry.connect(f.admin).configureStaking(await f.token.getAddress(), await f.services.getAddress(), f.ethers.parseEther("5000"));
  const operator = f.signers[6];
  await f.token.connect(f.outsider).transfer(operator.address, f.ethers.parseEther("100000"));
  await f.token.connect(operator).approve(await registry.getAddress(), f.ethers.MaxUint256);
  const id = f.ethers.encodeBytes32String;
  const join = (name: string, over: any = {}) => registry.connect(over.from ?? operator).register(
    over.id ?? id(name), over.reward ?? operator.address, over.key ?? f.ethers.id("key"), over.metadata ?? f.ethers.id("meta"),
    over.services ?? [id(CHAT)], over.bond ?? f.ethers.parseEther("5000"),
  );
  return { ...f, registry, operator, id, join };
}

describe("RewardEscrow", function () {
  async function escrowSetup() {
    const f = await setup();
    const [, , , , , , owner, other] = f.signers;
    const appender = f.admin;
    // Nothing new goes in, but what is in it is still held on its terms.
    const escrow = await proxyOf(f.ethers, "RewardEscrow", "initialize", [f.admin.address, f.upgrader.address, f.pauser.address, f.admin.address, await f.token.getAddress()]);
    const put = async (to: any, amount: bigint) => {
      await f.token.connect(f.outsider).transfer(await escrow.getAddress(), amount);
      return escrow.connect(appender).appendVestingEntry(to.address, amount);
    };
    return { ...f, escrow, owner, other, put };
  }

  it("holds each entry whole until its own end and then pays it whole, once", async function () {
    const { ethers, networkHelpers, escrow, token, owner, other, put } = await escrowSetup();
    expect(await escrow.duration()).to.equal(BigInt(52 * 7 * DAY));
    await put(owner, 100n);
    await networkHelpers.time.increase(DAY);
    await put(owner, 50n);
    await put(other, 7n);
    expect(await escrow.balanceOf(owner.address)).to.equal(150n);
    expect(await escrow.totalEscrowed()).to.equal(157n);
    const page = await escrow.vestingEntries(owner.address, 0, 10);
    expect(page.map((entry: any) => entry.entryId)).to.deep.equal([1n, 2n]);
    expect(page[1].endTime - page[0].endTime).to.be.gte(BigInt(DAY));

    // Nothing the second before the end: no part of it streams out early.
    await networkHelpers.time.setNextBlockTimestamp(page[0].endTime - 1n);
    await expect(escrow.connect(owner).vest([1, 2])).to.be.revert(ethers);
    expect(await escrow.claimable(owner.address, 1)).to.equal(0n);
    // All of the first at its end, and none of the second.
    await networkHelpers.time.setNextBlockTimestamp(page[0].endTime);
    await expect(escrow.connect(owner).vest([1, 2])).to.emit(escrow, "Vested").withArgs(owner.address, 100n);
    expect(await token.balanceOf(owner.address)).to.equal(100n);
    expect(await escrow.balanceOf(owner.address)).to.equal(50n);
    expect(await escrow.vestedOf(owner.address)).to.equal(100n);
    await expect(escrow.connect(owner).vest([1])).to.be.revert(ethers);
    // Nobody else's entries answer to the caller.
    await networkHelpers.time.increase(2 * DAY);
    await expect(escrow.connect(other).vest([2])).to.be.revert(ethers);
    await escrow.connect(owner).vest([2, 2]);
    expect(await token.balanceOf(owner.address)).to.equal(150n);
    expect(await escrow.totalEscrowed()).to.equal(7n);
  });

  it("fixes an entry's length when it is written", async function () {
    const { ethers, networkHelpers, escrow, admin, owner, outsider, put } = await escrowSetup();
    await put(owner, 10n);
    await expect(escrow.connect(outsider).setDuration(60)).to.be.revert(ethers);
    await expect(escrow.connect(admin).setDuration(0)).to.be.revert(ethers);
    await expect(escrow.connect(admin).setDuration(104 * 7 * DAY + 1)).to.be.revert(ethers);
    await expect(escrow.connect(admin).setDuration(60)).to.emit(escrow, "DurationSet").withArgs(52 * 7 * DAY, 60);
    await put(owner, 20n);
    await networkHelpers.time.increase(61);
    expect(await escrow.claimable(owner.address, 1)).to.equal(0n);
    expect(await escrow.claimable(owner.address, 2)).to.equal(20n);
  });

  it("never records more than it holds, and only from the distributor", async function () {
    const { ethers, escrow, admin, owner, outsider, pauser, put } = await escrowSetup();
    await expect(escrow.connect(admin).appendVestingEntry(owner.address, 1n)).to.be.revert(ethers);
    await put(owner, 5n);
    await expect(escrow.connect(admin).appendVestingEntry(owner.address, 1n)).to.be.revert(ethers);
    await expect(escrow.connect(outsider).appendVestingEntry(owner.address, 1n)).to.be.revert(ethers);
    await expect(escrow.connect(admin).appendVestingEntry(ethers.ZeroAddress, 1n)).to.be.revert(ethers);
    await expect(escrow.connect(admin).appendVestingEntry(owner.address, 0n)).to.be.revert(ethers);
    expect(await escrow.numVestingEntries(owner.address)).to.equal(1n);
    expect(await escrow.vestingEntries(owner.address, 1, 5)).to.deep.equal([]);
    await escrow.connect(pauser).pause();
    await expect(escrow.connect(owner).vest([1])).to.be.revert(ethers);
  });
});

describe("EmissionController", function () {
  const YEAR = 365 * DAY;
  const start = 1_000_000;
  async function schedule(supply = 1_000_000_000n * 10n ** 18n) {
    const f = await setup();
    const emission = await proxyOf(f.ethers, "EmissionController", "initialize", [f.admin.address, f.upgrader.address, f.pauser.address, supply, start]);
    const released = async (at: bigint | number): Promise<bigint> => emission.maximumEmissionAt(at);
    return { ...f, emission, released };
  }

  it("releases 10% a year of what is already out, evenly, until the treasury's 40% is spent", async function () {
    const { ethers, emission, released } = await schedule();
    const whole = async (at: number) => ethers.formatEther(await released(at));
    expect(await released(start)).to.equal(0n);
    // 600M are out at first: 60M the first year, 66M the second.
    expect(await whole(start + YEAR)).to.equal("60000000.0");
    expect(await whole(start + YEAR / 2)).to.equal("30000000.0");
    expect(await whole(start + 2 * YEAR)).to.equal("126000000.0");
    expect(await released(start + DAY)).to.equal(ethers.parseEther("60000000") / 365n);
    expect(await released(start + 201 * DAY) - await released(start + 200 * DAY)).to.be.closeTo(ethers.parseEther("60000000") / 365n, 1n);
    // Five years release 366.3M, and the sixth runs into the cap.
    expect(await whole(start + 5 * YEAR)).to.equal("366306000.0");
    expect(await released(start + 6 * YEAR)).to.equal(await emission.rewardCap());
    expect(await released(ethers.MaxUint256)).to.equal(await emission.rewardCap());
    let before = 0n;
    for (let at = start; at < start + 7 * YEAR; at += 13 * DAY + 7) {
      const now = await released(at);
      expect(now).to.be.gte(before);
      before = now;
    }
  });

  it("changes its rate from now on and keeps what was released", async function () {
    const f = await setup();
    await expect(f.emission.connect(f.outsider).setAnnualRate(2_000)).to.be.revert(f.ethers);
    await expect(f.emission.connect(f.admin).setAnnualRate(10_001)).to.be.revert(f.ethers);
    const at = Number(await f.networkHelpers.time.latest());
    const past = await f.emission.maximumEmissionAt(at - DAY);
    await f.emission.connect(f.admin).setAnnualRate(0);
    const changed = Number(await f.networkHelpers.time.latest());
    const kept = await f.emission.maximumEmissionAt(changed);
    expect(await f.emission.maximumEmissionAt(at - DAY)).to.equal(past);
    expect(await f.emission.maximumEmissionAt(changed + YEAR)).to.equal(kept);
    await f.emission.connect(f.admin).setAnnualRate(2_000);
    const again = Number(await f.networkHelpers.time.latest());
    const year = (await f.emission.maximumEmissionAt(again + YEAR)) - kept;
    expect(year).to.equal((f.supply * 60n / 100n + kept) * 20n / 100n);
    expect(await f.emission.annualRateBps()).to.equal(2_000n);
  });

  it("takes over a controller that ran on the halving schedule, once", async function () {
    const f = await setup();
    const { ethers, networkHelpers, emission, admin, outsider } = f;
    await emission.connect(admin).grantRole(await emission.REWARD_DISTRIBUTOR_ROLE(), admin.address);
    await emission.connect(admin).recordEmission(ethers.parseEther("149"));
    const from = await networkHelpers.time.latest();
    await expect(emission.connect(admin).startSchedule(from, 1_000)).to.be.revert(ethers);
    // A proxy from before the upgrade holds the same storage without a
    // schedule: its list's length, slot 6, is zero.
    await networkHelpers.setStorageAt(await emission.getAddress(), 6, 0);
    expect(await emission.maximumEmissionAt(from)).to.equal(0n);
    await expect(emission.connect(outsider).startSchedule(from, 1_000)).to.be.revert(ethers);
    await expect(emission.connect(admin).startSchedule(from, 1_000)).to.emit(emission, "AnnualRateSet").withArgs(1_000, from, ethers.parseEther("149"));
    expect(await emission.maximumEmissionAt(from)).to.equal(ethers.parseEther("149"));
    expect(await emission.maximumEmissionAt(from - YEAR)).to.equal(ethers.parseEther("149"));
    expect(await emission.maximumEmissionAt(from + YEAR)).to.equal(ethers.parseEther("149") + ethers.parseEther("600000149") / 10n);
    await expect(emission.connect(admin).startSchedule(from, 1_000)).to.be.revert(ethers);
  });
});

describe("RewardAccounts", function () {
  const reward = 182_000n * 10n ** 18n;
  async function accountsSetup() {
    const f = await setup();
    const [, , , , , , owner, other] = f.signers;
    const midnight = Math.ceil((await f.networkHelpers.time.latest()) / DAY) * DAY;
    await f.networkHelpers.time.increaseTo(midnight + 60);
    const account = f.ethers.id("account");
    const put = async (amount: bigint, earnedAt = midnight, to = owner.address, id = account, fund = true) => {
      if (fund) await f.token.connect(f.outsider).transfer(await f.accounts.getAddress(), amount);
      return f.accounts.connect(f.admin).credit([{ account: id, owner: to, amount }], earnedAt);
    };
    const at = async (id = account) => {
      const [holder, locked, available] = await f.accounts.accountOf(id);
      return { holder, locked: BigInt(locked), available: BigInt(available) };
    };
    return { ...f, owner, other, midnight, account, put, at };
  }

  it("lets go of 1/182 of what is still locked every day, whenever it is looked at", async function () {
    const f = await accountsSetup();
    expect(await f.accounts.releaseDays()).to.equal(182n);
    await expect(f.put(reward)).to.emit(f.accounts, "Credited").withArgs(f.account, f.owner.address, reward, 0n, f.midnight);
    expect(await f.at()).to.deep.equal({ holder: f.owner.address, locked: reward, available: 0n });
    await expect(f.accounts.connect(f.owner).withdraw([f.account])).to.be.revertedWithCustomError(f.accounts, "NothingAvailable");
    await f.networkHelpers.time.increaseTo(f.midnight + DAY - 5);
    expect((await f.at()).available).to.equal(0n);
    await f.networkHelpers.time.increaseTo(f.midnight + DAY);
    expect((await f.at()).available).to.be.closeTo(1_000n * 10n ** 18n, 1_000n);
    // The day after lets go of a 182nd of what was left, not of the whole.
    await f.networkHelpers.time.increaseTo(f.midnight + 2 * DAY);
    expect((await f.at()).available).to.be.closeTo(reward - reward * 181n * 181n / 182n / 182n, 1_000n);
    for (const [days, part] of [[30, 152n], [90, 391n], [182, 633n], [365, 866n]] as const) {
      await f.networkHelpers.time.increaseTo(f.midnight + days * DAY);
      const { locked, available } = await f.at();
      expect(locked).to.equal(reward * kept(days) / WHOLE);
      expect(locked + available).to.equal(reward);
      expect(available * 1000n / reward).to.be.closeTo(part, 1n);
    }
  });

  it("pays what is out to its owner alone, and withdrawing changes nothing about the rest", async function () {
    const f = await accountsSetup();
    await f.put(reward);
    let taken = 0n;
    for (const days of [1, 2, 9, 40, 41, 200]) {
      await f.networkHelpers.time.increaseTo(f.midnight + days * DAY);
      await expect(f.accounts.connect(f.other).withdraw([f.account])).to.be.revertedWithCustomError(f.accounts, "NotOwner").withArgs(f.account);
      const { available } = await f.at();
      await expect(f.accounts.connect(f.owner).withdraw([f.account])).to.emit(f.accounts, "Withdrawn").withArgs(f.owner.address, available);
      taken += available;
      expect(await f.token.balanceOf(f.owner.address)).to.equal(taken);
      await expect(f.accounts.connect(f.owner).withdraw([f.account, f.account])).to.be.revertedWithCustomError(f.accounts, "NothingAvailable");
    }
    // Six withdrawals later the account is where one that was left alone is.
    expect((await f.at()).locked).to.be.closeTo(reward * kept(200) / WHOLE, 1_000n);
    expect(await f.accounts.totalHeld()).to.equal(reward - taken);
    expect(await f.token.balanceOf(await f.accounts.getAddress())).to.equal(reward - taken);
    await expect(f.accounts.connect(f.other).withdraw([])).to.be.revertedWithCustomError(f.accounts, "NothingAvailable");
  });

  it("counts from the end of the epoch, so writing it down late costs its owner nothing", async function () {
    const f = await accountsSetup();
    const late = f.ethers.id("late");
    await f.put(reward);
    await f.networkHelpers.time.increaseTo(f.midnight + 20 * DAY);
    await f.put(reward, f.midnight, f.other.address, late);
    const [soon, after] = [await f.at(), await f.at(late)];
    expect(after.locked).to.equal(soon.locked);
    expect(after.available).to.equal(soon.available);
    expect(after.available).to.be.gt(reward / 10n);
    await expect(f.put(1n, f.midnight + 21 * DAY)).to.be.revertedWithCustomError(f.accounts, "InvalidCredit");
  });

  it("lists every account an address has, and moves one to whoever its next reward is for", async function () {
    const f = await accountsSetup();
    const second = f.ethers.id("second");
    await f.put(reward);
    await f.put(2n * reward, f.midnight, f.owner.address, second);
    const list = async (who: any) => (await f.accounts.accountsOf(who.address)).map((view: any) => [view.account, view.locked]);
    expect(await list(f.owner)).to.deep.equal([[f.account, reward], [second, 2n * reward]]);
    await f.put(reward, f.midnight, f.other.address);
    expect(await list(f.owner)).to.deep.equal([[second, 2n * reward]]);
    expect(await list(f.other)).to.deep.equal([[f.account, 2n * reward]]);
    await expect(f.accounts.connect(f.owner).withdraw([f.account])).to.be.revertedWithCustomError(f.accounts, "NotOwner");
    await f.put(reward, f.midnight, f.owner.address);
    expect(await list(f.owner)).to.deep.equal([[f.account, 3n * reward], [second, 2n * reward]]);
    await f.networkHelpers.time.increaseTo(f.midnight + 10 * DAY);
    await f.accounts.connect(f.owner).withdraw([f.account, second]);
    expect(await f.token.balanceOf(f.owner.address)).to.be.closeTo(5n * reward - 5n * reward * kept(10) / WHOLE, 10n);
  });

  it("releases at a new rate from the day it is set, and keeps what the old one did", async function () {
    const f = await accountsSetup();
    await f.put(reward);
    await f.networkHelpers.time.increaseTo(f.midnight + 10 * DAY);
    await expect(f.accounts.connect(f.outsider).setReleaseDays(91)).to.be.revert(f.ethers);
    for (const wrong of [0, 3_651]) await expect(f.accounts.connect(f.admin).setReleaseDays(wrong)).to.be.revertedWithCustomError(f.accounts, "InvalidReleaseDays");
    await f.accounts.connect(f.admin).setReleaseDays(30);
    await expect(f.accounts.connect(f.admin).setReleaseDays(91)).to.emit(f.accounts, "ReleaseDaysSet").withArgs(91, f.midnight / DAY + 10);
    expect(await f.accounts.releaseDays()).to.equal(91n);
    expect((await f.at()).locked).to.equal(reward * kept(10) / WHOLE);
    await f.networkHelpers.time.increaseTo(f.midnight + 25 * DAY);
    const both = reward * kept(10) / WHOLE * kept(15, 91n) / WHOLE;
    expect((await f.at()).locked).to.be.closeTo(both, 1_000n);
    // A reward from before the change, written after it, went through both.
    await f.put(reward, f.midnight, f.other.address, f.ethers.id("late"));
    expect((await f.at(f.ethers.id("late"))).locked).to.be.closeTo(both, 1_000n);
    await f.accounts.connect(f.admin).setReleaseDays(1);
    await f.networkHelpers.time.increaseTo(f.midnight + 26 * DAY);
    expect(await f.at()).to.deep.equal({ holder: f.owner.address, locked: 0n, available: reward });
  });

  it("only takes credits from the distributor and forfeits from the registry, and holds what it owes", async function () {
    const f = await accountsSetup();
    const { ethers, accounts, admin, outsider, owner, account } = f;
    await expect(accounts.connect(outsider).credit([{ account, owner: owner.address, amount: 1n }], f.midnight)).to.be.revert(ethers);
    await expect(f.put(1n, f.midnight, owner.address, account, false)).to.be.revertedWithCustomError(accounts, "Underfunded");
    for (const wrong of [{ to: ethers.ZeroAddress }, { id: ethers.ZeroHash }]) await expect(f.put(1n, f.midnight, wrong.to ?? owner.address, wrong.id ?? account)).to.be.revertedWithCustomError(accounts, "InvalidCredit");
    await expect(f.put(0n)).to.be.revertedWithCustomError(accounts, "InvalidCredit");
    await f.put(reward);
    await f.networkHelpers.time.increaseTo(f.midnight + 30 * DAY);
    await expect(accounts.connect(admin).forfeit(account, 1n)).to.be.revert(ethers);
    await accounts.connect(admin).grantRole(await accounts.FORFEIT_ROLE(), admin.address);
    const before = await f.at(), purse = await f.token.balanceOf(admin.address);
    await expect(accounts.connect(admin).forfeit(account, 100n)).to.emit(accounts, "Forfeited").withArgs(account, 100n);
    expect(await f.at()).to.deep.equal({ ...before, locked: before.locked - 100n });
    // What is out already is the owner's and cannot be taken.
    await accounts.connect(admin).forfeit(account, ethers.MaxUint256);
    expect(await f.at()).to.deep.equal({ ...before, locked: 0n });
    expect(await f.token.balanceOf(admin.address)).to.equal(purse + before.locked);
    await accounts.connect(admin).forfeit(account, 1n);
    expect(await f.accounts.totalHeld()).to.equal(before.available);
    await accounts.connect(f.pauser).pause();
    await expect(accounts.connect(owner).withdraw([account])).to.be.revert(ethers);
    await accounts.connect(f.pauser).unpause();
    await accounts.connect(owner).withdraw([account]);
    expect(await f.token.balanceOf(owner.address)).to.equal(before.available);
  });
});

describe("ServiceWeightReward", function () {
  const one = (f: any, name: string, service: string, credits = 100n) => f.providerFacts(name, { [service]: credits });
  const budgetOf = async (f: any, attestation: any): Promise<bigint> =>
    BigInt(await f.emission.maximumEmissionAt(attestation.epochEnd)) - BigInt(await f.emission.maximumEmissionAt(attestation.epochStart));
  // One percent of this is more than a day's rewards.
  const PLENTY = 17_000_000n;

  it("shares the whole day by weight, 98% to the providers and 2% to the coordinators by their power", async function () {
    const f = await setup();
    const { ethers } = f;
    const [, , , , , , chatter, painter, filmer, seatA, seatB] = f.signers;
    const accounts = [await f.join("chatter", chatter, PLENTY), await f.join("painter", painter, PLENTY), await f.join("filmer", filmer, PLENTY)];
    // Three providers did ten provisions each, of different services; the two
    // seats held 3/4 and 1/4 of the voting power while they did.
    const counts = { [CHAT]: 1000n, [IMAGE]: 1000n, [VIDEO]: 1000n };
    const share = (part: bigint) => ({ [CHAT]: 1000n * SHARE_UNIT * part / 4n, [IMAGE]: 1000n * SHARE_UNIT * part / 4n, [VIDEO]: 1000n * SHARE_UNIT * part / 4n });
    const entries: [number, string, string][] = [
      [PROVIDER, chatter.address, one(f, "chatter", CHAT, 1000n)],
      [PROVIDER, painter.address, one(f, "painter", IMAGE, 1000n)],
      [PROVIDER, filmer.address, one(f, "filmer", VIDEO, 1000n)],
      [COORDINATOR, seatA.address, f.coordinatorFacts(share(3n))],
      [COORDINATOR, seatB.address, f.coordinatorFacts(share(1n))],
    ];
    const { attestation } = await f.publish(3, entries, counts);
    const day = await budgetOf(f, attestation);
    expect(day).to.be.closeTo(ethers.parseEther("60000000") / 365n, 1n);
    const [chat, image, video] = await Promise.all(accounts.map(f.heldBy));
    expect(chat).to.be.closeTo(day * 98n / 100n / 111n, 10_000n);
    expect(image).to.be.closeTo(day * 98n / 100n * 10n / 111n, 10_000n);
    expect(video).to.be.closeTo(day * 98n / 100n * 100n / 111n, 10_000n);
    const [a, b] = await Promise.all([seatA, seatB].map((seat) => f.heldBy(f.personal(seat.address))));
    expect(a).to.be.closeTo(day * 2n / 100n * 3n / 4n, 10_000n);
    expect(b).to.be.closeTo(day * 2n / 100n / 4n, 10_000n);
    // All of the day is gone, and not a wei more than the day.
    expect(await f.emission.emitted()).to.equal(chat + image + video + a + b);
    expect(await f.emission.emitted()).to.be.closeTo(day, 10_000n);
    expect(await f.emission.emitted()).to.be.lte(day);
    expect(await f.emission.reserved()).to.equal(0n);
    expect(await f.distributor.providerReleased()).to.equal(chat + image + video);
    expect(await f.distributor.coordinatorReleased()).to.equal(a + b);
    expect(await f.token.balanceOf(await f.accounts.getAddress())).to.equal(await f.accounts.totalHeld());
  });

  it("never pays a provider more in a day than 1% of its bond and locked rewards, and leaves the rest", async function () {
    const f = await setup();
    const [, , , , , , small, large, seat] = f.signers;
    const [little, big] = [await f.join("small", small, 5_000n), await f.join("large", large, 1_000_000n)];
    const E = 10n ** 18n;
    // The small one did nearly all of the work.
    const entries: [number, string, string][] = [
      [PROVIDER, small.address, one(f, "small", CHAT, 9_900n)], [PROVIDER, large.address, one(f, "large", CHAT, 100n)],
      [COORDINATOR, seat.address, f.coordinatorFacts({ [CHAT]: 10_000n * SHARE_UNIT })],
    ];
    const first = await f.publish(3, entries, { [CHAT]: 10_000n });
    const day = await budgetOf(f, first.attestation), earned = day / 10_000n * 100n * 98n / 100n;
    expect(earned).to.be.lt(10_000n * E);
    expect(await f.heldBy(little)).to.equal(50n * E);
    expect(await f.heldBy(big)).to.be.closeTo(earned, 10_000n);
    // The seats' two percent is of what is paid, not of what was held back.
    const paid = 50n * E + await f.heldBy(big);
    expect(await f.heldBy(f.personal(seat.address))).to.be.closeTo(paid * 2n / 98n, 10n);
    expect(await f.emission.carried()).to.equal(day - await f.emission.emitted());
    // The next day the locked reward counts too, and what was held back the day
    // before is not paid out on top.
    await f.networkHelpers.time.increase(DAY);
    const [, locked] = await f.accounts.accountOf(little);
    const second = await f.publish(4, [[PROVIDER, small.address, one(f, "small", CHAT, 9_900n)]], { [CHAT]: 9_900n });
    expect(await f.heldBy(little)).to.equal(50n * E + (5_000n * E + BigInt(locked)) / 100n);
    expect(second.receipt.logs.map((log: any) => log.fragment?.name)).to.include("EpochSettled");
    // A provider nobody has registered, or that joined after the day, has
    // nothing at stake and is paid nothing.
    await f.networkHelpers.time.increase(DAY);
    const held = await f.accounts.totalHeld();
    await f.publish(5, [[PROVIDER, small.address, one(f, "nobody", CHAT)]], { [CHAT]: 100n });
    expect(await f.accounts.totalHeld()).to.equal(held);
  });

  it("pays for days nobody worked to the first provider that does, up to a day's limit", async function () {
    const f = await setup();
    const [, , , , , , , rich, poor] = f.signers;
    const [wealthy, modest] = [await f.join("rich", rich, 150_000_000n), await f.join("poor", poor, 5_000n)];
    const end = Math.floor((await f.networkHelpers.time.latest()) / DAY) * DAY;
    // Six days without work and one with a single chat in it.
    const { attestation } = await f.publish(3, [[PROVIDER, rich.address, one(f, "rich", CHAT)]], { [CHAT]: 100n }, { epochStart: end - 7 * DAY });
    const week = await budgetOf(f, attestation);
    expect(week).to.be.closeTo(7n * (f.ethers.parseEther("60000000") / 365n), 10n);
    expect(await f.heldBy(wealthy)).to.be.closeTo(week * 98n / 100n, 100n);
    // A week in one epoch is still one day of work, and half a day is half.
    await f.networkHelpers.time.increase(DAY);
    await f.publish(4, [[PROVIDER, poor.address, one(f, "poor", CHAT)]], { [CHAT]: 100n }, { epochStart: end - 6 * DAY });
    expect(await f.heldBy(modest)).to.equal(f.ethers.parseEther("50"));
    await f.publish(5, [[PROVIDER, poor.address, one(f, "poor", CHAT)]], { [CHAT]: 100n }, { epochStart: end + DAY / 2 });
    expect(await f.heldBy(modest)).to.be.closeTo(f.ethers.parseEther("75.25"), 10n ** 16n);
  });

  it("leaves what strikes cost a provider in the treasury", async function () {
    const f = await setup();
    const { ethers } = f;
    const [, , , , , , , weak, sound] = f.signers;
    const [frail, solid] = [await f.join("weak", weak, PLENTY), await f.join("sound", sound, PLENTY)];
    // Ten chats each, one provider at 60% trust.
    const entries: [number, string, string][] = [
      [PROVIDER, weak.address, one(f, "weak", CHAT, 600n)], [PROVIDER, sound.address, one(f, "sound", CHAT, 1000n)],
    ];
    const first = await f.publish(3, entries, { [CHAT]: 1600n }, { full: { [CHAT]: 2000n } });
    const day = await budgetOf(f, first.attestation);
    expect(await f.heldBy(frail)).to.be.closeTo(day * 98n / 100n * 3n / 10n, 10_000n);
    expect(await f.heldBy(solid)).to.be.closeTo(day * 98n / 100n / 2n, 10_000n);
    expect(await f.emission.carried()).to.be.closeTo(day - (day * 98n / 100n * 8n / 10n), 10_000n);
    await f.networkHelpers.time.increase(DAY);
    const before = await f.heldBy(solid);
    const second = await f.publish(4, [[PROVIDER, sound.address, one(f, "sound", CHAT)]], { [CHAT]: 100n });
    expect(await f.heldBy(solid) - before).to.be.closeTo(await budgetOf(f, second.attestation) * 98n / 100n, 10_000n);
    await expect(f.rewardFunction.rewards(0, DAY, 1n, f.totalsOf({ [CHAT]: 2n }, { [CHAT]: 1n }), [])).to.be.revertedWithCustomError(f.rewardFunction, "InvalidFacts");
  });

  it("can be replaced by any other function, which can never pay more than the epoch has", async function () {
    const f = await setup();
    const { ethers, roots, emission, admin, outsider } = f;
    const [, , , , , , , a, b] = f.signers;
    const flat = (each: bigint, forgotten = 0) => ethers.deployContract("FlatRewardFixture", [each, forgotten]);
    const seven = await flat(ethers.parseEther("7"));
    await expect(roots.connect(outsider).setRewardFunction(await seven.getAddress())).to.be.revert(ethers);
    await expect(roots.connect(admin).setRewardFunction(outsider.address)).to.be.revertedWith("no reward function");
    await expect(roots.connect(admin).setRewardFunction(await seven.getAddress())).to.emit(roots, "RewardFunctionSet");
    await expect(roots.connect(outsider).setProviders(await f.registry.getAddress())).to.be.revert(ethers);
    await expect(roots.connect(admin).setProviders(outsider.address)).to.be.revertedWith("no provider registry");
    const entries: [number, string, string][] = [a, b].map((who, i) => [PROVIDER, who.address, one(f, `flat-${i}`, IMAGE)]);
    await f.publish(3, entries, { [IMAGE]: 200n });
    expect(await f.heldBy(f.personal(a.address))).to.equal(ethers.parseEther("7"));
    expect(await emission.emitted()).to.equal(ethers.parseEther("14"));
    await f.networkHelpers.time.increase(DAY);
    const day = ethers.parseEther("60000000") / 365n;
    await roots.connect(admin).setRewardFunction(await (await flat(day / 2n + 1_000n)).getAddress());
    await expect(f.publish(4, entries, { [IMAGE]: 200n })).to.be.revertedWith("epoch budget");
    await roots.connect(admin).setRewardFunction(await (await flat(1n, 1)).getAddress());
    await expect(f.publish(4, entries, { [IMAGE]: 200n })).to.be.revertedWith("wrong rewards");
    await roots.connect(admin).setRewardFunction(await (await flat(0n)).getAddress());
    await f.publish(4, entries, { [IMAGE]: 200n });
    expect(await emission.emitted()).to.equal(ethers.parseEther("14"));
    await expect(emission.connect(admin).releaseReserved(1n)).to.be.revert(ethers);
    await expect(emission.connect(admin).reserveEpoch(1n, 2n, 1n)).to.be.revert(ethers);
  });

  it("settles an epoch with every claim under its root, exactly once, or not at all", async function () {
    const f = await setup();
    const { ethers, roots, outsider } = f;
    const seats = f.signers.slice(6, 13);
    const entries: [number, string, string][] = seats.map((seat: any, i: number) => [COORDINATOR, seat.address, f.coordinatorFacts({ [CHAT]: BigInt(i + 1) * SHARE_UNIT })]);
    for (const size of [1, 2, 3, 5, 6, 7]) {
      const claims = f.claimsOf(entries.slice(0, size)), totals = f.totalsOf({ [CHAT]: 100n });
      const root = await roots.rootOf(size, claims), attestation = await f.attest(size, root, totals, { nonce: size });
      const carry = (list: any[]) => roots.connect(outsider).publish(attestation, f.sign(attestation), totals, list);
      if (size > 1) await expect(carry(claims.slice(1))).to.be.revertedWith("wrong claims");
      await expect(carry([])).to.be.revertedWith("no claims");
      await expect(carry([{ ...claims[0], recipient: outsider.address }, ...claims.slice(1)])).to.be.revertedWith("wrong claims");
      // An odd list with its end repeated has the same root as without.
      if (size === 3 || size === 5 || size === 7) await expect(carry([...claims, claims[size - 1]])).to.be.revertedWith("repeated claim");
      if (size === 6) await expect(carry([...claims, ...claims.slice(4)])).to.be.revertedWith("repeated claim");
      await carry(claims);
      await expect(carry(claims)).to.be.revertedWith("root replay");
    }
  });

  it("needs more than two thirds of the voting power behind every epoch, and an epoch that is over", async function () {
    const f = await setup();
    const { ethers, roots, wallets } = f;
    const totals = f.totalsOf({ [CHAT]: 100n }), claims = f.claimsOf([[PROVIDER, f.signers[7].address, one(f, "chatter", CHAT)]]);
    const root = await roots.rootOf(3, claims), attestation = await f.attest(3, root, totals);
    await expect(roots.publish(attestation, f.sign(attestation, wallets.slice(0, 3)), totals, claims)).to.be.revertedWithCustomError(f.verifier, "ThresholdNotReached");
    const other = f.totalsOf({ [CHAT]: 1n });
    await expect(roots.publish(attestation, f.sign(attestation), other, claims)).to.be.revertedWith("wrong totals");
    const longer = { ...attestation, epochStart: attestation.epochStart - 30 * DAY };
    await expect(roots.publish(longer, f.sign(attestation), totals, claims)).to.be.revert(ethers);
    const early = await f.attest(3, root, totals, { epochEnd: (await f.networkHelpers.time.latest()) + 3_000 });
    await expect(roots.publish(early, f.sign(early), totals, claims)).to.be.revertedWith("epoch not over");
    await roots.publish(attestation, f.sign(attestation), totals, claims);
    expect(await roots.epochUsed(3)).to.equal(true);
  });

  it("refuses facts about services it did not price, and pays nothing for a weight of zero", async function () {
    const f = await setup();
    const { ethers, services, admin } = f;
    const to = f.signers[7], account = await f.join("chatter", to, PLENTY);
    await expect(f.publish(3, [[PROVIDER, to.address, one(f, "chatter", VIDEO)]], { [CHAT]: 100n })).to.be.revertedWithCustomError(f.rewardFunction, "InvalidFacts");
    await expect(f.publish(3, [[3, to.address, one(f, "chatter", CHAT)]], { [CHAT]: 100n })).to.be.revertedWithCustomError(f.rewardFunction, "InvalidFacts");
    await services.connect(admin).setWeight(ethers.encodeBytes32String(CHAT), 0);
    await f.publish(4, [[PROVIDER, to.address, one(f, "chatter", CHAT)]], { [CHAT]: 100n });
    // Nothing of any weight was done, so all of it stays.
    expect(await f.heldBy(account)).to.equal(0n);
    expect(await f.emission.emitted()).to.equal(0n);
    expect(await f.emission.carried()).to.be.gt(0n);
    expect(await services.serviceIds()).to.deep.equal([CHAT, IMAGE, VIDEO].map((name) => ethers.encodeBytes32String(name)));
    await expect(services.connect(admin).setWeight(ethers.id("unknown"), 1)).to.be.revert(ethers);
    await expect(services.connect(admin).registerService(ethers.encodeBytes32String("audio"), ethers.id("audio/v1"), 1_000_001)).to.be.revert(ethers);
    await expect(ethers.deployContract("ServiceWeightReward", [ethers.ZeroAddress, 100])).to.be.revert(ethers);
    await expect(ethers.deployContract("ServiceWeightReward", [await services.getAddress(), 0])).to.be.revert(ethers);
  });
});

describe("Fines out of rewards", function () {
  it("come out of what is locked first, then out of the bond, and take all of both in the end", async function () {
    const f = await setup();
    const { ethers, registry, accounts } = f;
    const [, , , , , , operator, client] = f.signers;
    const id = ethers.encodeBytes32String("liar"), E = 10n ** 18n;
    const account = await f.join("liar", operator, 5_000n);
    await f.publish(3, [[PROVIDER, operator.address, f.providerFacts("liar", { [CHAT]: 100n })]], { [CHAT]: 100n });
    expect(await f.heldBy(account)).to.equal(50n * E);
    const [, collateral] = await registry.standing(id, await f.networkHelpers.time.latest());
    expect(collateral).to.equal(5_050n * E);
    const registration = await registry.registrations();
    const penalize = async (amount: bigint, request: string) => {
      const penalty = { id, registration, amount, claimant: client.address, rewardBps: 1000n, evidence: ethers.id(request) };
      const digest = await registry.penaltyDigest(penalty);
      return registry.connect(f.outsider).penalize(penalty, f.wallets.slice(0, 4).map((w: any) => w.signingKey.sign(digest).serialized));
    };
    const treasury = await f.token.balanceOf(await f.treasury.getAddress()), changes = await registry.changeCount();
    // A fine the rewards cover leaves the bond whole, so the provider goes on
    // working, and the layer one is told to look again.
    await expect(penalize(20n * E, "one")).to.emit(registry, "ProviderPenalized").withArgs(id, ethers.id("one"), client.address, 20n * E, 2n * E, 5_000n * E)
      .and.to.emit(accounts, "Forfeited").withArgs(account, 20n * E);
    expect(await registry.changeCount()).to.equal(changes + 1n);
    expect((await registry.providers(id)).bond).to.equal(5_000n * E);
    expect(await f.heldBy(account)).to.equal(30n * E);
    await expect(penalize(100n * E, "two")).to.emit(registry, "ProviderPenalized").withArgs(id, ethers.id("two"), client.address, 100n * E, 10n * E, 4_930n * E);
    expect(await f.heldBy(account)).to.equal(0n);
    expect(await f.token.balanceOf(client.address)).to.equal(12n * E);
    expect(await f.token.balanceOf(await f.treasury.getAddress())).to.equal(treasury + 108n * E);
    expect(await registry.totalBonded()).to.equal(4_930n * E);
    expect(await f.token.balanceOf(await registry.getAddress())).to.equal(4_930n * E);
    // Put out: everything it had is gone, and nothing more can be earned on it.
    await f.networkHelpers.time.increase(DAY);
    await f.publish(4, [[PROVIDER, operator.address, f.providerFacts("liar", { [CHAT]: 100n })]], { [CHAT]: 100n });
    expect(await f.heldBy(account)).to.equal(49_300_000_000_000_000_000n);
    await penalize(ethers.MaxUint256, "three");
    expect(await f.heldBy(account)).to.equal(0n);
    expect((await registry.providers(id)).bond).to.equal(0n);
    await f.networkHelpers.time.increase(DAY);
    await f.publish(5, [[PROVIDER, operator.address, f.providerFacts("liar", { [CHAT]: 100n })]], { [CHAT]: 100n });
    expect(await f.heldBy(account)).to.equal(0n);
  });

  it("follow the registration, whatever address it is paid to and whoever takes its name", async function () {
    const f = await setup();
    const { ethers, registry, accounts, admin, outsider } = f;
    const [, , , , , , operator, other, newcomer] = f.signers;
    const id = ethers.encodeBytes32String("mover"), E = 10n ** 18n;
    const account = await f.join("mover", operator, 5_000n);
    const facts = f.providerFacts("mover", { [CHAT]: 100n });
    await f.publish(3, [[PROVIDER, operator.address, facts]], { [CHAT]: 100n });
    // Being paid somewhere else does not put the locked rewards out of reach.
    await registry.connect(operator).update(id, other.address, ethers.id("key"), ethers.id("meta"), [ethers.encodeBytes32String(CHAT)]);
    expect((await registry.standing(id, await f.networkHelpers.time.latest()))).to.deep.equal([account, 5_050n * E]);
    await f.networkHelpers.time.increase(DAY);
    await f.publish(4, [[PROVIDER, other.address, facts]], { [CHAT]: 100n });
    expect((await accounts.accountOf(account)).owner).to.equal(other.address);
    expect(await accounts.accountsOf(operator.address)).to.deep.equal([]);
    // It leaves; its rewards go on being released, and its name is taken.
    await registry.connect(operator).deregister(id);
    await f.networkHelpers.time.increase(7 * DAY);
    const worked = Math.floor((await f.networkHelpers.time.latest()) / DAY) * DAY;
    await registry.connect(operator).withdraw(id);
    expect(await registry.standing(id, worked)).to.deep.equal([ethers.ZeroHash, 0n]);
    const held = await f.heldBy(account), taker = await f.join("mover", newcomer, 5_000n);
    expect(taker).not.to.equal(account);
    // An epoch from before the newcomer joined is not the newcomer's.
    expect(await registry.standing(id, worked)).to.deep.equal([ethers.ZeroHash, 0n]);
    await f.publish(5, [[PROVIDER, other.address, facts]], { [CHAT]: 100n }, { epochStart: worked - DAY, epochEnd: worked });
    expect(await f.heldBy(taker)).to.equal(0n);
    expect(await f.heldBy(account)).to.equal(held);
    expect((await accounts.accountOf(account)).available).to.be.gt(0n);
    await accounts.connect(other).withdraw([account]);
    await expect(registry.connect(outsider).configureRewards(await accounts.getAddress())).to.be.revert(ethers);
    await expect(registry.connect(admin).configureRewards(ethers.ZeroAddress)).to.be.revertedWith("zero address");
  });
});

describe("ProviderRegistry", function () {
  it("locks at least 5000 LINKIS to join, needs nobody's permission, and checks what is offered", async function () {
    const f = await registrySetup();
    const { ethers, registry, operator, id, join, token } = f;
    await expect(join("chat-one", { bond: ethers.parseEther("5000") - 1n })).to.be.revert(ethers);
    await expect(join("chat-one", { services: [] })).to.be.revert(ethers);
    await expect(join("chat-one", { services: [id("audio")] })).to.be.revert(ethers);
    await expect(join("chat-one", { services: [id(CHAT), id(CHAT)] })).to.be.revert(ethers);
    await expect(join("chat-one", { services: [id(IMAGE), id(CHAT)] })).to.be.revert(ethers);
    await expect(join("chat-one", { key: ethers.ZeroHash })).to.be.revert(ethers);
    await expect(join("chat-one", { reward: ethers.ZeroAddress })).to.be.revert(ethers);
    for (const name of ["ab", "Chat", "chat one", "-chat", "chat/one"]) await expect(join(name)).to.be.revert(ethers);
    // A name with something after its end would read as another name elsewhere.
    await expect(join("", { id: `0x${Buffer.from("chat").toString("hex")}${"00".repeat(27)}61` })).to.be.revert(ethers);
    await expect(join("chat-one", { from: f.outsider })).to.be.revert(ethers);

    await expect(join("chat-one", { services: [id(CHAT), id(IMAGE)].sort() })).to.emit(registry, "ProviderRegistered");
    expect(await token.balanceOf(await registry.getAddress())).to.equal(ethers.parseEther("5000"));
    expect(await registry.totalBonded()).to.equal(ethers.parseEther("5000"));
    await expect(join("chat-one")).to.be.revert(ethers);
    const provider = await registry.providers(id("chat-one"));
    expect(provider.operator).to.equal(operator.address);
    expect(provider.registration).to.equal(1n);
  });

  it("holds the bond for seven days after leaving and then returns all of it", async function () {
    const f = await registrySetup();
    const { ethers, networkHelpers, registry, operator, id, join, token, outsider } = f;
    await join("chat-one");
    await registry.connect(operator).addBond(id("chat-one"), ethers.parseEther("500"));
    await expect(registry.connect(operator).withdraw(id("chat-one"))).to.be.revert(ethers);
    await expect(registry.connect(outsider).deregister(id("chat-one"))).to.be.revert(ethers);
    await registry.connect(operator).deregister(id("chat-one"));
    const { withdrawableAt } = await registry.providers(id("chat-one"));
    await expect(registry.connect(operator).deregister(id("chat-one"))).to.be.revert(ethers);
    await expect(registry.connect(operator).addBond(id("chat-one"), 1)).to.be.revert(ethers);
    await expect(registry.connect(operator).update(id("chat-one"), operator.address, ethers.id("k"), ethers.id("m"), [id(CHAT)])).to.be.revert(ethers);
    await expect(join("chat-one")).to.be.revert(ethers);
    await networkHelpers.time.setNextBlockTimestamp(withdrawableAt - 1n);
    await expect(registry.connect(operator).withdraw(id("chat-one"))).to.be.revert(ethers);
    const before = await token.balanceOf(operator.address);
    await networkHelpers.time.setNextBlockTimestamp(withdrawableAt);
    await expect(registry.connect(operator).withdraw(id("chat-one"))).to.emit(registry, "BondWithdrawn");
    expect(await token.balanceOf(operator.address)).to.equal(before + ethers.parseEther("5500"));
    expect(await registry.totalBonded()).to.equal(0n);
    await expect(registry.connect(operator).withdraw(id("chat-one"))).to.be.revert(ethers);
    // Coming back is a new registration.
    await join("chat-one");
    expect((await registry.providers(id("chat-one"))).registration).to.equal(2n);
  });

  it("tells a reader of its change list everything, whatever page it reads", async function () {
    const f = await registrySetup();
    const { ethers, networkHelpers, registry, operator, id, join } = f;
    await join("prov-a"); await join("prov-b"); await join("prov-c");
    await registry.connect(operator).update(id("prov-a"), operator.address, ethers.id("k2"), ethers.id("m2"), [id(VIDEO)]);
    await registry.connect(operator).deregister(id("prov-b"));
    expect(await registry.changeCount()).to.equal(5n);

    // Follow it the way the layer one does, in pages of every size.
    for (let size = 1; size <= 6; size++) {
      const known = new Map<string, any>();
      for (let seen = 0n; ;) {
        const [upTo, views] = await registry.changesSince(seen, size);
        for (const view of views) known.set(ethers.decodeBytes32String(view.id), view);
        if (upTo === seen) break;
        seen = upTo;
      }
      expect([...known.keys()].sort()).to.deep.equal(["prov-a", "prov-b", "prov-c"]);
      expect(known.get("prov-a").metadataHash).to.equal(ethers.id("m2"));
      expect(known.get("prov-b").leaving).to.equal(true);
      expect(known.get("prov-c").leaving).to.equal(false);
    }
    const [, all] = await registry.changesSince(0, 100);
    expect(all.map((view: any) => ethers.decodeBytes32String(view.id))).to.deep.equal(["prov-c", "prov-a", "prov-b"]);
    // A provider that took its bond back still reads as leaving.
    await networkHelpers.time.increase(7 * DAY);
    await registry.connect(operator).withdraw(id("prov-b"));
    const [, later] = await registry.changesSince(4, 100);
    expect(later[0].leaving).to.equal(true);
    expect(later[0].bond).to.equal(0n);
  });

  it("is configured once, by governance", async function () {
    const f = await registrySetup();
    const { ethers, registry, admin, outsider, token, services, pauser, join } = f;
    await expect(registry.connect(admin).configureStaking(await token.getAddress(), await services.getAddress(), 1)).to.be.revert(ethers);
    await expect(registry.connect(outsider).setMinimumBond(1)).to.be.revert(ethers);
    await registry.connect(admin).setMinimumBond(ethers.parseEther("6000"));
    await expect(join("chat-one")).to.be.revert(ethers);
    await registry.connect(pauser).pause();
    await expect(join("chat-one", { bond: ethers.parseEther("6000") })).to.be.revert(ethers);
  });
});
