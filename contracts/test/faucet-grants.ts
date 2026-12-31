import { expect } from "chai";
import { network } from "hardhat";

import { trackedConnection } from "./branch-coverage.js";

// The faucet stakes a newcomer's first position, so that someone with neither
// LINKIS nor gas can ask for work.
describe("faucet grants", function () {
  const WEEK = 7 * 24 * 60 * 60;

  async function fixture() {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, service, newcomer, other] = await ethers.getSigners();
    const behindProxy = async (name: string, args: any[]) => {
      const implementation = await ethers.deployContract(name);
      const data = implementation.interface.encodeFunctionData("initialize", args);
      const proxy = await ethers.deployContract("LinkisERC1967Proxy", [await implementation.getAddress(), data]);
      return (await ethers.getContractAt(name, await proxy.getAddress())) as any;
    };
    const token = (await ethers.deployContract("LinkisToken", [ethers.parseEther("1000"), other.address, admin.address])) as any;
    const vault = await behindProxy("StakeVault", [admin.address, admin.address, admin.address, admin.address, await token.getAddress()]);
    const faucet = await behindProxy("TestFaucet", [admin.address, admin.address, admin.address, await token.getAddress(), ethers.parseEther("1000"), true]);
    await token.transfer(await faucet.getAddress(), ethers.parseEther("25"));
    await vault.grantRole(await vault.STAKE_GRANTER_ROLE(), await faucet.getAddress());
    await faucet.grantRole(await faucet.GRANTER_ROLE(), service.address);
    return { ethers, networkHelpers, admin, service, newcomer, other, token, vault, faucet, ten: ethers.parseEther("10") };
  }

  it("stakes one unit of bandwidth for an address that has nothing, once ever", async function () {
    const t = await fixture();
    const faucet = t.faucet.connect(t.service);
    await expect(faucet.grant(t.newcomer.address)).to.be.revertedWith("grants disabled");
    await expect(faucet.configureGrants(await t.vault.getAddress(), t.ten)).to.be.revert(t.ethers);
    await expect(t.faucet.configureGrants(t.ethers.ZeroAddress, t.ten)).to.be.revertedWith("invalid config");
    await expect(t.faucet.configureGrants(await t.vault.getAddress(), t.ten)).to.emit(t.faucet, "GrantsConfigured");

    const tx = await faucet.grant(t.newcomer.address);
    const unlock = BigInt((await tx.getBlock())!.timestamp + WEEK);
    await expect(tx).to.emit(t.vault, "Staked").withArgs(t.newcomer.address, t.ten, 1n, unlock)
      .and.to.emit(t.vault, "BandwidthChanged").withArgs(t.newcomer.address, 1n, 0n)
      .and.to.emit(t.faucet, "FaucetGranted").withArgs(t.newcomer.address, t.ten);
    expect(await t.vault.bandwidthOf(t.newcomer.address)).to.equal(1n);
    expect(await t.vault.totalStaked()).to.equal(t.ten);
    expect(await t.faucet.granted(t.newcomer.address)).to.equal(true);
    await expect(faucet.grant(t.newcomer.address)).to.be.revertedWith("already granted");

    // The stake is the newcomer's own: it can leave after the lock, and that
    // does not earn another.
    await t.networkHelpers.time.increase(WEEK + 1);
    await t.vault.connect(t.newcomer).unstake(t.ten);
    await t.networkHelpers.time.increase(WEEK + 1);
    await t.vault.connect(t.newcomer).withdraw();
    expect(await t.token.balanceOf(t.newcomer.address)).to.equal(t.ten);
    await expect(faucet.grant(t.newcomer.address)).to.be.revertedWith("already granted");
    await faucet.grant(t.other.address);
    await expect(faucet.grant(t.service.address)).to.be.revert(t.ethers); // 5 LINKIS left
  });

  it("leaves positions that exist alone and takes orders only from the service", async function () {
    const t = await fixture();
    await t.faucet.configureGrants(await t.vault.getAddress(), t.ten);
    await expect(t.faucet.connect(t.newcomer).grant(t.newcomer.address)).to.be.revert(t.ethers);
    await expect(t.vault.stakeFor(t.newcomer.address, t.ten, WEEK)).to.be.revert(t.ethers);

    await t.token.approve(await t.vault.getAddress(), t.ten * 3n);
    await t.vault.stake(t.ten, WEEK);
    const unlock = await t.vault.unlockAt(t.admin.address);
    await expect(t.faucet.connect(t.service).grant(t.admin.address)).to.be.revertedWith("already staked");
    expect(await t.vault.unlockAt(t.admin.address)).to.equal(unlock);
    expect(await t.faucet.granted(t.admin.address)).to.equal(false);

    await t.vault.grantRole(await t.vault.STAKE_GRANTER_ROLE(), t.admin.address);
    await expect(t.vault.stakeFor(t.ethers.ZeroAddress, t.ten, WEEK)).to.be.revertedWith("already staked");
    await expect(t.vault.stakeFor(t.other.address, t.ten - 1n, WEEK)).to.be.revertedWith("invalid stake");
    await expect(t.vault.stakeFor(t.other.address, t.ten, WEEK - 1)).to.be.revertedWith("invalid stake");
  });

  it("goes on granting with open claims shut, and stops when paused", async function () {
    const t = await fixture();
    await t.faucet.configureGrants(await t.vault.getAddress(), t.ten);
    await t.faucet.connect(t.other).claim(t.other.address, 1n);
    await expect(t.faucet.connect(t.other).setEnabled(false)).to.be.revert(t.ethers);
    await expect(t.faucet.setEnabled(false)).to.emit(t.faucet, "ClaimsEnabled").withArgs(false);
    await expect(t.faucet.connect(t.other).claim(t.other.address, 1n)).to.be.revertedWith("faucet disabled");
    await t.faucet.connect(t.service).grant(t.newcomer.address);
    await t.faucet.pause();
    await expect(t.faucet.connect(t.service).grant(t.other.address)).to.be.revert(t.ethers);
  });
});
