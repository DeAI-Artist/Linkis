import { expect } from "chai";
import { network } from "hardhat";
import { trackedConnection } from "./branch-coverage.js";

const UNIT = 10n * 10n ** 18n; // TOKENS_PER_BANDWIDTH

async function context() {
  const c = trackedConnection(await network.create());
  const signers = await c.ethers.getSigners();
  return { ...c, signers };
}

async function proxy(ethers: any, name: string, args: any[]) {
  const impl = await ethers.deployContract(name);
  const data = impl.interface.encodeFunctionData("initialize", args);
  const p = await ethers.deployContract("LinkisERC1967Proxy", [await impl.getAddress(), data]);
  return { impl, proxy: await ethers.getContractAt(name, await p.getAddress()) };
}

async function deployed() {
  const ctx = await context();
  const { ethers, signers } = ctx;
  const [admin, upgrader, pauser, observer, user, other] = signers;
  const supply = ethers.parseEther("1000000000");
  const linkis = await ethers.deployContract("LinkisToken", [supply, admin.address, user.address]);
  const bandwidth = (await proxy(ethers, "BandwidthToken", [
    admin.address, upgrader.address, pauser.address, observer.address, await linkis.getAddress(),
  ])).proxy;
  await linkis.connect(user).approve(await bandwidth.getAddress(), ethers.MaxUint256);
  return { ...ctx, admin, upgrader, pauser, observer, user, other, linkis, bandwidth };
}

/// available + reserved == floor(balanceOf / 10 LINKIS) is the equation the L1
/// stake projection verifies before it will finalize an observation, so every
/// test asserts it rather than trusting the individual getters.
async function expectInvariant(bandwidth: any, account: string) {
  const balance: bigint = await bandwidth.balanceOf(account);
  const available: bigint = await bandwidth.availableBandwidth(account);
  const reserved: bigint = await bandwidth.reservedBandwidth(account);
  expect(available + reserved).to.equal(balance / UNIT);
  expect(await bandwidth.bandwidthOf(account)).to.equal(balance / UNIT);
}

/// Total supply must equal escrowed LINKIS at every observable point; that is
/// what makes "burn redeems exactly the same number" unconditional.
async function expectFullyBacked(bandwidth: any, linkis: any) {
  expect(await bandwidth.totalSupply()).to.equal(await linkis.balanceOf(await bandwidth.getAddress()));
}

describe("BandwidthToken", function () {
  it("mints one for one, redeems exactly the same number, and stays fully backed", async function () {
    const { ethers, bandwidth, linkis, user } = await deployed();
    const before = await linkis.balanceOf(user.address);

    await bandwidth.connect(user).lock(ethers.parseEther("250"));
    expect(await bandwidth.balanceOf(user.address)).to.equal(ethers.parseEther("250"));
    expect(await linkis.balanceOf(user.address)).to.equal(before - ethers.parseEther("250"));
    await expectFullyBacked(bandwidth, linkis);
    await expectInvariant(bandwidth, user.address);

    // Redeeming part of the position returns exactly that many LINKIS.
    await bandwidth.connect(user).unlock(ethers.parseEther("90"));
    expect(await bandwidth.balanceOf(user.address)).to.equal(ethers.parseEther("160"));
    expect(await linkis.balanceOf(user.address)).to.equal(before - ethers.parseEther("160"));
    await expectFullyBacked(bandwidth, linkis);

    // Redeeming the remainder returns the holder to exactly the starting balance.
    await bandwidth.connect(user).unlock(ethers.parseEther("160"));
    expect(await bandwidth.balanceOf(user.address)).to.equal(0n);
    expect(await bandwidth.totalSupply()).to.equal(0n);
    expect(await linkis.balanceOf(user.address)).to.equal(before);
    await expectFullyBacked(bandwidth, linkis);

    await expect(bandwidth.connect(user).lock(0)).to.be.revert(ethers);
    await expect(bandwidth.connect(user).unlock(0)).to.be.revert(ethers);
    // Nothing is left to burn, so an over-redemption cannot drain the escrow.
    await expect(bandwidth.connect(user).unlock(1n)).to.be.revert(ethers);
  });

  it("grows bandwidth monotonically with the locked amount and floors sub-unit dust", async function () {
    const { ethers, bandwidth, user } = await deployed();
    let previous = 0n;
    for (const amount of ["10", "25", "100", "1000"]) {
      await bandwidth.connect(user).lock(ethers.parseEther(amount));
      const units: bigint = await bandwidth.bandwidthOf(user.address);
      expect(units).to.be.greaterThan(previous);
      expect(units).to.equal((await bandwidth.balanceOf(user.address)) / UNIT);
      previous = units;
      await expectInvariant(bandwidth, user.address);
    }
    // A sub-unit top-up is conserved as balance and accumulates into a later unit.
    const before: bigint = await bandwidth.bandwidthOf(user.address);
    await bandwidth.connect(user).lock(ethers.parseEther("3"));
    expect(await bandwidth.bandwidthOf(user.address)).to.equal(before);
    await bandwidth.connect(user).lock(ethers.parseEther("7"));
    expect(await bandwidth.bandwidthOf(user.address)).to.equal(before + 1n);
    await expectInvariant(bandwidth, user.address);
  });

  it("moves bandwidth with the token once governance opens the gate", async function () {
    const { ethers, bandwidth, linkis, admin, user, other } = await deployed();
    await bandwidth.connect(user).lock(ethers.parseEther("100"));
    expect(await bandwidth.bandwidthOf(user.address)).to.equal(10n);
    expect(await bandwidth.bandwidthOf(other.address)).to.equal(0n);

    // Shut at genesis: the receipt is soulbound until governance says otherwise.
    await expect(bandwidth.connect(user).transfer(other.address, 1n)).to.be.revert(ethers);
    await bandwidth.connect(admin).setTransfersEnabled(true);
    await bandwidth.connect(user).transfer(other.address, ethers.parseEther("40"));
    expect(await bandwidth.bandwidthOf(user.address)).to.equal(6n);
    expect(await bandwidth.bandwidthOf(other.address)).to.equal(4n);
    await expectInvariant(bandwidth, user.address);
    await expectInvariant(bandwidth, other.address);
    await expectFullyBacked(bandwidth, linkis);

    // The receiver can redeem what it was sent, without ever having locked.
    await bandwidth.connect(other).unlock(ethers.parseEther("40"));
    expect(await linkis.balanceOf(other.address)).to.equal(ethers.parseEther("40"));
    expect(await bandwidth.balanceOf(other.address)).to.equal(0n);
    await expectFullyBacked(bandwidth, linkis);
  });

  it("freezes exactly the balance backing an active reservation", async function () {
    const { ethers, bandwidth, admin, observer, user, other } = await deployed();
    await bandwidth.connect(admin).setTransfersEnabled(true); // isolate the floor from the gate
    await bandwidth.connect(user).lock(ethers.parseEther("100")); // 10 units
    await bandwidth.connect(observer).reserve(user.address, 7);
    expect(await bandwidth.availableBandwidth(user.address)).to.equal(3n);
    expect(await bandwidth.reservedBalanceOf(user.address)).to.equal(ethers.parseEther("70"));
    await expectInvariant(bandwidth, user.address);

    // The 30 LINKIS above the reservation floor still moves freely.
    await bandwidth.connect(user).transfer(other.address, ethers.parseEther("30"));
    await expectInvariant(bandwidth, user.address);
    // One wei past the floor is rejected, by transfer and by redemption alike.
    await expect(bandwidth.connect(user).transfer(other.address, 1n)).to.be.revert(ethers);
    await expect(bandwidth.connect(user).unlock(1n)).to.be.revert(ethers);
    expect(await bandwidth.balanceOf(user.address)).to.equal(ethers.parseEther("70"));

    // Releasing the reservation unfreezes it.
    await bandwidth.connect(observer).release(user.address, 7);
    expect(await bandwidth.reservedBalanceOf(user.address)).to.equal(0n);
    await bandwidth.connect(user).unlock(ethers.parseEther("70"));
    expect(await bandwidth.balanceOf(user.address)).to.equal(0n);
    await expectInvariant(bandwidth, user.address);
  });

  it("gates reservation accounting on the observer role and its own bounds", async function () {
    const { ethers, bandwidth, observer, user, other } = await deployed();
    await bandwidth.connect(user).lock(ethers.parseEther("100"));
    await expect(bandwidth.connect(other).reserve(user.address, 1)).to.be.revert(ethers);
    await expect(bandwidth.connect(other).release(user.address, 1)).to.be.revert(ethers);
    await expect(bandwidth.connect(observer).reserve(user.address, 0)).to.be.revert(ethers);
    await expect(bandwidth.connect(observer).reserve(user.address, 11)).to.be.revert(ethers);
    await bandwidth.connect(observer).reserve(user.address, 10);
    await expect(bandwidth.connect(observer).reserve(user.address, 1)).to.be.revert(ethers);
    await expect(bandwidth.connect(observer).release(user.address, 11)).to.be.revert(ethers);
    await expect(bandwidth.connect(observer).release(user.address, 0)).to.be.revert(ethers);
    await expectInvariant(bandwidth, user.address);
  });

  it("emits the primary log before the bandwidth checkpoint the L1 requires", async function () {
    const { ethers, bandwidth, admin, user, other } = await deployed();
    await bandwidth.connect(admin).setTransfersEnabled(true);
    const self = (await bandwidth.getAddress()).toLowerCase();
    const kinds = async (tx: any) => {
      const receipt = await (await tx).wait();
      // The escrowed LINKIS emits its own Transfer in the same receipt; only
      // this contract's logs carry the ordering the L1 projection reads.
      return receipt.logs
        .filter((log: any) => log.address.toLowerCase() === self)
        .map((log: any) => bandwidth.interface.parseLog(log)?.name)
        .filter(Boolean);
    };
    // A primary StakeVault-style log only counts once a strictly later
    // BandwidthChanged proves the resulting cumulative bandwidth.
    // The name differs from StakeVault's on purpose; see the contract comment.
    expect(await kinds(bandwidth.connect(user).lock(ethers.parseEther("100"))))
      .to.deep.equal(["Transfer", "Locked", "ReceiptBandwidthChanged"]);
    expect(await kinds(bandwidth.connect(user).unlock(ethers.parseEther("10"))))
      .to.deep.equal(["Transfer", "Unlocked", "ReceiptBandwidthChanged"]);
    // A plain transfer has the ERC-20 Transfer log as its primary and
    // checkpoints both sides after it.
    expect(await kinds(bandwidth.connect(user).transfer(other.address, ethers.parseEther("20"))))
      .to.deep.equal(["Transfer", "ReceiptBandwidthChanged", "ReceiptBandwidthChanged"]);
  });

  it("keeps the receipt soulbound by default and opens exactly the door governance chooses", async function () {
    const { ethers, bandwidth, admin, user, other, observer } = await deployed();
    await bandwidth.connect(user).lock(ethers.parseEther("100"));
    expect(await bandwidth.transfersEnabled()).to.equal(false);
    expect(await bandwidth.transferAllowed(user.address, other.address)).to.equal(false);

    // Neither transfer nor the allowance path can move a soulbound balance.
    await expect(bandwidth.connect(user).transfer(other.address, 1n)).to.be.revert(ethers);
    await bandwidth.connect(user).approve(other.address, ethers.MaxUint256);
    await expect(bandwidth.connect(other).transferFrom(user.address, other.address, 1n)).to.be.revert(ethers);
    // Locking and redeeming are not transfers and are never gated.
    await bandwidth.connect(user).lock(ethers.parseEther("10"));
    await bandwidth.connect(user).unlock(ethers.parseEther("10"));

    // Only governance holds either key.
    await expect(bandwidth.connect(other).setTransfersEnabled(true)).to.be.revert(ethers);
    await expect(bandwidth.connect(observer).grantRole(await bandwidth.TRANSFER_ROLE(), other.address)).to.be.revert(ethers);

    // Narrow door: one exempt counterparty, everyone else still shut.
    await bandwidth.connect(admin).grantRole(await bandwidth.TRANSFER_ROLE(), other.address);
    expect(await bandwidth.transferAllowed(user.address, other.address)).to.equal(true);
    await bandwidth.connect(user).transfer(other.address, ethers.parseEther("10"));
    expect(await bandwidth.bandwidthOf(other.address)).to.equal(1n);
    const [, , , , , , outsider] = (await ethers.getSigners());
    await expect(bandwidth.connect(user).transfer(outsider.address, 1n)).to.be.revert(ethers);

    // Wide door, then shut again; the gate is not one-way.
    await bandwidth.connect(admin).setTransfersEnabled(true);
    await bandwidth.connect(user).transfer(outsider.address, ethers.parseEther("10"));
    await bandwidth.connect(admin).setTransfersEnabled(false);
    await expect(bandwidth.connect(user).transfer(outsider.address, 1n)).to.be.revert(ethers);
    await bandwidth.connect(admin).revokeRole(await bandwidth.TRANSFER_ROLE(), other.address);
    await expect(bandwidth.connect(user).transfer(other.address, 1n)).to.be.revert(ethers);
    // Redemption is unaffected by any of it.
    await bandwidth.connect(other).unlock(ethers.parseEther("10"));
    await expectInvariant(bandwidth, other.address);
  });

  it("pauses every balance movement and resumes cleanly", async function () {
    const { ethers, bandwidth, admin, pauser, observer, user, other } = await deployed();
    await bandwidth.connect(admin).setTransfersEnabled(true); // isolate the pause from the gate
    await bandwidth.connect(user).lock(ethers.parseEther("100"));
    await bandwidth.connect(pauser).pause();
    await expect(bandwidth.connect(user).lock(ethers.parseEther("1"))).to.be.revert(ethers);
    await expect(bandwidth.connect(user).unlock(ethers.parseEther("1"))).to.be.revert(ethers);
    await expect(bandwidth.connect(user).transfer(other.address, 1n)).to.be.revert(ethers);
    await expect(bandwidth.connect(observer).reserve(user.address, 1)).to.be.revert(ethers);
    await bandwidth.connect(pauser).unpause();
    await bandwidth.connect(user).transfer(other.address, ethers.parseEther("1"));
    await expectInvariant(bandwidth, other.address);
  });

  it("refuses a balance whose bandwidth would not fit the uint64 L1 snapshot", async function () {
    const { ethers, signers } = await context();
    const [admin, upgrader, pauser, observer, user] = signers;
    // One whole unit past uint64 max, which no LINKIS supply can reach; a
    // permissive token proves the fence itself rather than the supply cap.
    const overflow = (2n ** 64n) * UNIT;
    const huge = await ethers.deployContract("CallbackERC20", [overflow], user);
    const bandwidth = (await proxy(ethers, "BandwidthToken", [
      admin.address, upgrader.address, pauser.address, observer.address, await huge.getAddress(),
    ])).proxy;
    await huge.connect(user).approve(await bandwidth.getAddress(), ethers.MaxUint256);
    await expect(bandwidth.connect(user).lock(overflow)).to.be.revert(ethers);
    // The largest representable position is still accepted.
    await bandwidth.connect(user).lock(overflow - UNIT);
    expect(await bandwidth.bandwidthOf(user.address)).to.equal(2n ** 64n - 1n);
  });

  it("locks the implementation, validates configuration, and initializes once", async function () {
    const { ethers, signers } = await context();
    const [admin, upgrader, pauser, observer, user] = signers;
    const linkis = await ethers.deployContract("LinkisToken", [ethers.parseEther("1000"), admin.address, user.address]);
    const token = await linkis.getAddress();
    const impl = await ethers.deployContract("BandwidthToken");
    await expect(impl.initialize(admin.address, upgrader.address, pauser.address, observer.address, token)).to.be.revert(ethers);
    for (const args of [
      [ethers.ZeroAddress, upgrader.address, pauser.address, observer.address, token],
      [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress, token],
      [admin.address, upgrader.address, pauser.address, observer.address, ethers.ZeroAddress],
    ]) {
      const data = impl.interface.encodeFunctionData("initialize", args);
      await expect(ethers.deployContract("LinkisERC1967Proxy", [await impl.getAddress(), data])).to.be.revert(ethers);
    }
    const deployedProxy = (await proxy(ethers, "BandwidthToken", [
      admin.address, upgrader.address, pauser.address, observer.address, token,
    ])).proxy;
    await expect(deployedProxy.initialize(admin.address, upgrader.address, pauser.address, observer.address, token)).to.be.revert(ethers);
    expect(await deployedProxy.name()).to.equal("Linkis Bandwidth");
    expect(await deployedProxy.symbol()).to.equal("bwLINKIS");
    expect(await deployedProxy.decimals()).to.equal(18);
    expect(await deployedProxy.TOKENS_PER_BANDWIDTH()).to.equal(UNIT);
  });
});
