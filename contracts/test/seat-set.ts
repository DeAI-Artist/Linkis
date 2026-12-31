import { expect } from "chai";
import { network } from "hardhat";

import { trackedConnection } from "./branch-coverage.js";
import { addStake, quorumSet, signed, sortedByAddress, verifierOn } from "./stake-quorum.js";

// The seat set the layer one publishes to the verifier, and the frozen-stake
// release on the vault.
//
// Before a set is published the verifier weighs signatures against all of the
// vault, which made every payment depend on how much stake accounts without a
// seat held: past about half of the seats' own stake, nothing the seats signed
// could clear the bar. These tests stake exactly that much for strangers and
// show the bar goes back to the seats' stake once their set is published.
const seatTypes = { Seats: [{ name: "epoch", type: "uint64" }, { name: "accounts", type: "address[]" }] };

describe("published seat set", function () {
  async function fixture() {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin] = await ethers.getSigners();
    const set = await quorumSet(ethers, networkHelpers, admin, 4, 30);
    const { proxy: verifier } = await verifierOn(ethers, set.vault, admin, admin, admin);
    const { chainId } = await ethers.provider.getNetwork();
    const domain = {
      name: "Linkis AttestationVerifier", version: "1", chainId, verifyingContract: await verifier.getAddress(),
    };
    return { ethers, networkHelpers, admin, ...set, verifier, domain };
  }

  function accountsOf(wallets: any[]) {
    return sortedByAddress(wallets).map((wallet) => wallet.address);
  }

  it("computes the digest EIP-712 defines", async function () {
    const { ethers, wallets, verifier, domain } = await fixture();
    const accounts = accountsOf(wallets);
    const expected = ethers.TypedDataEncoder.hash(domain, seatTypes, { epoch: 7n, accounts });
    expect(await verifier.seatsDigest(7n, accounts)).to.equal(expected);
  });

  it("keeps the bridge open when non-seat stake would have closed it", async function () {
    const { ethers, networkHelpers, admin, token, vault, wallets, verifier } = await fixture();
    const accounts = accountsOf(wallets);
    const digest = ethers.id("a cashout the seats agreed to");
    // Three seats of four: 90 of 120 units.
    const three = wallets.slice(0, 3);
    expect(await verifier.verify(digest, signed(three, digest))).to.equal(true);

    // Publish the four as the set, on their own signatures (legacy rule).
    const epoch = 1_765_000_000_000n;
    await expect(verifier.publishSeats(epoch, accounts, signed(wallets, await verifier.seatsDigest(epoch, accounts))))
      .to.emit(verifier, "SeatsPublished");
    expect(await verifier.seatEpoch()).to.equal(epoch);
    expect(await verifier.seats()).to.deep.equal(accounts);

    // Strangers stake 61 units for bandwidth: the vault holds 181, so the old
    // rule's bar would be 121 -- more than all four seats hold.
    const strangers = [ethers.Wallet.createRandom(), ethers.Wallet.createRandom()];
    await addStake(ethers, networkHelpers, admin, token, vault, [
      { wallet: strangers[0], units: 31 }, { wallet: strangers[1], units: 30 },
    ]);
    expect(await vault.totalBandwidth()).to.equal(181n);
    expect(await verifier.signingTotal()).to.equal(120n);
    expect(await verifier.verify(digest, signed(three, digest))).to.equal(true);

    // A stranger's signature adds nothing, and two seats are not enough.
    const two = wallets.slice(0, 2);
    await expect(verifier.verify(digest, signed([...two, ...strangers], digest)))
      .to.be.revertedWithCustomError(verifier, "ThresholdNotReached");
  });

  it("replaces the set only on the signatures of the set in force, and never backwards", async function () {
    const { ethers, wallets, verifier } = await fixture();
    const accounts = accountsOf(wallets);
    const first = 1_765_000_000_000n;
    await verifier.publishSeats(first, accounts, signed(wallets, await verifier.seatsDigest(first, accounts)));

    // A set of strangers signed by strangers is refused.
    const strangers = sortedByAddress([ethers.Wallet.createRandom(), ethers.Wallet.createRandom()]);
    const forged = strangers.map((wallet) => wallet.address);
    await expect(verifier.publishSeats(first + 1n, forged, signed(strangers, await verifier.seatsDigest(first + 1n, forged))))
      .to.be.revertedWithCustomError(verifier, "ThresholdNotReached");

    // Three of the four may drop the fourth.
    const three = wallets.slice(0, 3);
    const smaller = accountsOf(three);
    const second = first + 1000n;
    await verifier.publishSeats(second, smaller, signed(three, await verifier.seatsDigest(second, smaller)));
    expect(await verifier.isSeat(sortedByAddress(wallets)[3].address)).to.equal(
      smaller.includes(sortedByAddress(wallets)[3].address));
    expect(await verifier.seats()).to.deep.equal(smaller);

    // An older epoch cannot be replayed over a newer one.
    await expect(verifier.publishSeats(first, accounts, signed(wallets, await verifier.seatsDigest(first, accounts))))
      .to.be.revertedWithCustomError(verifier, "StaleSeatEpoch");
    // Unsorted or empty sets are refused.
    await expect(verifier.publishSeats(second + 1n, [...smaller].reverse(), []))
      .to.be.revertedWithCustomError(verifier, "InvalidSeats");
    await expect(verifier.publishSeats(second + 1n, [], []))
      .to.be.revertedWithCustomError(verifier, "InvalidSeats");
  });
});

describe("frozen stake release", function () {
  it("lets only the admin move frozen stake out, keeps the account frozen, and keeps totals right", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, stranger, treasury] = await ethers.getSigners();
    const set = await quorumSet(ethers, networkHelpers, admin, 4, 30);
    const { proxy: verifier } = await verifierOn(ethers, set.vault, admin, admin, admin);
    await set.vault.configureVerifier(await verifier.getAddress());
    const [victim, ...others] = sortedByAddress(set.wallets);
    const evidence = ethers.id("equivocation");
    const digest = await set.vault.freezeDigest(victim.address, evidence);
    await set.vault.freeze(victim.address, evidence, signed(others, digest));
    expect(await set.vault.frozen(victim.address)).to.equal(true);
    const amount = await set.vault.frozenStake(victim.address);
    expect(amount).to.equal(300n * 10n ** 18n);

    await expect(set.vault.connect(stranger).releaseFrozen(victim.address, treasury.address))
      .to.be.revertedWithCustomError(set.vault, "AccessControlUnauthorizedAccount");
    await expect(set.vault.releaseFrozen(others[0].address, treasury.address)).to.be.revertedWith("not frozen");

    const before = await set.token.balanceOf(treasury.address);
    await expect(set.vault.releaseFrozen(victim.address, treasury.address))
      .to.emit(set.vault, "FrozenReleased").withArgs(victim.address, treasury.address, amount);
    expect(await set.token.balanceOf(treasury.address)).to.equal(before + amount);
    expect(await set.vault.frozenStake(victim.address)).to.equal(0n);
    expect(await set.vault.totalFrozen()).to.equal(0n);
    expect(await set.vault.frozen(victim.address)).to.equal(true);
    expect(await set.vault.totalBandwidth()).to.equal(90n);
    await expect(set.vault.releaseFrozen(victim.address, treasury.address)).to.be.revertedWith("nothing frozen");
  });
});
