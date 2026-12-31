import { expect } from "chai";
import { network } from "hardhat";

import { trackedConnection } from "./branch-coverage.js";

// What is staked here is read by the layer one through the journal alone, so
// the journal has to say all of it, in order.
describe("PledgeVault", function () {
  const WEEK = 7 * 24 * 60 * 60;

  async function fixture() {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, one, two, account, other] = await ethers.getSigners();
    const token = (await ethers.deployContract("LinkisToken", [ethers.parseEther("1000"), one.address, admin.address])) as any;
    const forToken = (await ethers.deployContract("PledgeVault", [await token.getAddress(), 100n, WEEK])) as any;
    const forEther = (await ethers.deployContract("PledgeVault", [ethers.ZeroAddress, 100n, WEEK])) as any;
    await token.connect(one).transfer(two.address, 10_000n);
    for (const signer of [one, two]) await token.connect(signer).approve(await forToken.getAddress(), ethers.MaxUint256);
    const journal = async (vault: any, first = 1n, most = 100n) =>
      (await vault.journal(first, most)).map((entry: any) => [entry.account, entry.total]);
    return { ethers, networkHelpers, one, two, account, other, token, forToken, forEther, journal };
  }

  it("writes every change into its journal and gives all of it back after the lock", async function () {
    const t = await fixture();
    for (const vault of [t.forToken, t.forEther]) {
      const ether = vault === t.forEther;
      const value = (amount: bigint) => (ether ? { value: amount } : {});
      const address = await vault.getAddress();
      const inside = async () => (ether ? t.ethers.provider.getBalance(address) : t.token.balanceOf(address));

      const first = await vault.connect(t.one).stake(t.account.address, 300n, value(300n));
      const until = BigInt((await first.getBlock())!.timestamp + WEEK);
      await expect(first).to.emit(vault, "Staked").withArgs(t.one.address, t.account.address, 300n, until);
      await vault.connect(t.two).stake(t.account.address, 100n, value(100n));
      await t.networkHelpers.time.increase(WEEK - 100);
      // An addition locks all of it anew.
      await vault.connect(t.one).stake(t.account.address, 200n, value(200n));
      await t.networkHelpers.time.increase(200);
      const position = await vault.positions(t.one.address);
      expect(position.amount).to.equal(500n);
      await expect(vault.connect(t.one).withdraw()).to.be.revertedWithCustomError(vault, "Locked").withArgs(position.until);
      expect(await inside()).to.equal(600n);

      await expect(vault.connect(t.two).withdraw()).to.emit(vault, "Withdrawn").withArgs(t.two.address, t.account.address, 100n);
      await expect(vault.connect(t.two).withdraw()).to.be.revertedWithCustomError(vault, "NothingStaked");
      await t.networkHelpers.time.increase(WEEK);
      await vault.connect(t.one).withdraw();
      expect(await inside()).to.equal(0n);
      expect(await vault.totals(t.account.address)).to.equal(0n);
      // Free again, it may stake for somebody else.
      await vault.connect(t.one).stake(t.other.address, 100n, value(100n));

      const account = t.account.address;
      const all = [[account, 300n], [account, 400n], [account, 600n], [account, 500n], [account, 0n], [t.other.address, 100n]];
      expect(await vault.entries()).to.equal(6n);
      expect(await t.journal(vault)).to.deep.equal(all);
      expect(await t.journal(vault, 3n, 2n)).to.deep.equal(all.slice(2, 4));
      expect(await t.journal(vault, 6n, t.ethers.MaxUint256)).to.deep.equal(all.slice(5));
      for (const none of [0n, 7n, t.ethers.MaxUint256]) expect(await t.journal(vault, none)).to.deep.equal([]);
    }
  });

  it("refuses what would leave the journal or its own books wrong", async function () {
    const t = await fixture();
    const { forToken, forEther, account, other, ethers } = t;
    const refused = (sent: Promise<any>, vault: any, error: string) => expect(sent).to.be.revertedWithCustomError(vault, error);
    await refused(forToken.connect(t.one).stake(account.address, 99n), forToken, "TooLittle");
    await refused(forToken.connect(t.one).stake(ethers.ZeroAddress, 100n), forToken, "NoAccount");
    await refused(forToken.connect(t.one).stake(account.address, 100n, { value: 100n }), forToken, "WrongValue");
    await refused(forEther.connect(t.one).stake(account.address, 100n, { value: 99n }), forEther, "WrongValue");
    await refused(forEther.connect(t.one).stake(account.address, 100n), forEther, "WrongValue");
    await refused(forToken.connect(t.one).stake(account.address, 2n ** 96n), forToken, "TooMuch");
    // A stake that is not paid for leaves nothing behind.
    await expect(forToken.connect(other).stake(account.address, 100n)).to.be.revert(ethers);
    await expect(t.one.sendTransaction({ to: await forEther.getAddress(), value: 1n })).to.be.revert(ethers);
    expect(await forToken.entries()).to.equal(0n);

    await forToken.connect(t.one).stake(account.address, 100n);
    await refused(forToken.connect(t.one).stake(other.address, 100n), forToken, "OtherAccount");

    const make = (token: string, least: bigint, lock: number) => ethers.deployContract("PledgeVault", [token, least, lock]);
    const token = await t.token.getAddress();
    for (const [at, least, lock] of [[token, 0n, WEEK], [token, 1n, 0], [token, 1n, 91 * 86_400], [other.address, 1n, WEEK]] as const) {
      await refused(make(at, least, lock), forToken, "BadTerms");
    }
  });

  it("returns at most a page, however long the journal is", async function () {
    const t = await fixture();
    for (let count = 0; count < 258; count++) await t.forEther.connect(t.one).stake(t.account.address, 100n, { value: 100n });
    expect((await t.journal(t.forEther, 1n, 1000n)).length).to.equal(256);
    expect(await t.journal(t.forEther, 257n, 1000n)).to.deep.equal([[t.account.address, 25_700n], [t.account.address, 25_800n]]);
  });

  it("pays ether once to a contract that calls back, and never strands the rest", async function () {
    const t = await fixture();
    const vault = await t.forEther.getAddress();
    const greedy = (await t.ethers.deployContract("PledgeReentrant", [vault])) as any;
    await t.forEther.connect(t.one).stake(t.account.address, 500n, { value: 500n });
    await greedy.stake({ value: 100n });
    await t.networkHelpers.time.increase(WEEK + 1);
    await greedy.withdraw();
    expect(await greedy.again()).to.equal(false);
    expect(await t.ethers.provider.getBalance(vault)).to.equal(500n);
    await greedy.stake({ value: 100n });
    await greedy.refuse();
    await t.networkHelpers.time.increase(WEEK + 1);
    await expect(greedy.withdraw()).to.be.revertedWithCustomError(t.forEther, "Unpaid");
    expect(await t.forEther.totals(await greedy.getAddress())).to.equal(100n);
  });
});
