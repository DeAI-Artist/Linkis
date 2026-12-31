import { expect } from "chai";
import { network } from "hardhat";
import { CHAT, COORDINATOR, PROVIDER, rewardStack } from "./reward-stack.js";
import { trackedConnection } from "./branch-coverage.js";
import { quorumOf, sortedByAddress, stakeToken, stakeVaultWith, verifierOn } from "./stake-quorum.js";

async function context() {
  const c = trackedConnection(await network.create());
  const signers = await c.ethers.getSigners();
  return { ...c, signers };
}

async function proxy(ethers: any, name: string, args: any[], signer?: any) {
  const impl = await ethers.deployContract(name, [], signer);
  const data = impl.interface.encodeFunctionData("initialize", args);
  const p = await ethers.deployContract("LinkisERC1967Proxy", [await impl.getAddress(), data], signer);
  return { impl, proxy: await ethers.getContractAt(name, await p.getAddress(), signer), raw: p };
}

async function expectInvalidProxy(ethers: any, name: string, args: any[], initialize = "initialize") {
  const impl = await ethers.deployContract(name);
  const data = impl.interface.encodeFunctionData(initialize, args);
  await expect(ethers.deployContract("LinkisERC1967Proxy", [await impl.getAddress(), data])).to.be.revert(ethers);
}

describe("LinkisToken", function () {
  it("fixes supply and 40/60 allocation, rejects invalid genesis, and supports allowance", async function () {
    const { ethers, signers } = await context(); const [, treasury, remainder, spender] = signers;
    const supply = ethers.parseEther("1000000000");
    const token = await ethers.deployContract("LinkisToken", [supply, treasury.address, remainder.address]);
    expect(await token.name()).to.equal("Linkis"); expect(await token.symbol()).to.equal("LINKIS"); expect(await token.decimals()).to.equal(18);
    expect(await token.totalSupply()).to.equal(supply); expect(await token.balanceOf(treasury.address)).to.equal(supply * 40n / 100n);
    expect(await token.balanceOf(remainder.address)).to.equal(supply * 60n / 100n); expect(token.interface.hasFunction("mint")).to.equal(false);
    await token.connect(treasury).approve(spender.address, 7n); await token.connect(spender).transferFrom(treasury.address, spender.address, 7n);
    expect(await token.totalSupply()).to.equal(supply); expect(await token.balanceOf(spender.address)).to.equal(7n);
    await expect(ethers.deployContract("LinkisToken", [0, treasury.address, remainder.address])).to.be.revert(ethers);
    await expect(ethers.deployContract("LinkisToken", [1, ethers.ZeroAddress, remainder.address])).to.be.revert(ethers);
  });
});

describe("upgradeable contract controls", function () {
  it("locks implementations, initializes once, enforces pause/roles, and preserves storage through V2", async function () {
    const { ethers, signers } = await context(); const [admin, upgrader, pauser, outsider, coordinator] = signers;
    const impl = await ethers.deployContract("CoordinatorRegistry");
    await expect(impl.initialize(admin.address, upgrader.address, pauser.address, [])).to.be.revert(ethers);
    const invalidData = impl.interface.encodeFunctionData("initialize", [ethers.ZeroAddress, upgrader.address, pauser.address, []]);
    await expect(ethers.deployContract("LinkisERC1967Proxy", [await impl.getAddress(), invalidData])).to.be.revert(ethers);
    const fixedMembers = signers.slice(4, 9).map((signer) => signer.address);
    const deployed = await proxy(ethers, "CoordinatorRegistry", [admin.address, upgrader.address, pauser.address, fixedMembers]);
    const registry = deployed.proxy;
    await expect(registry.initialize(admin.address, upgrader.address, pauser.address, [])).to.be.revert(ethers);
    await expect(registry.connect(outsider).setCoordinator(outsider.address, true)).to.be.revert(ethers);
    await expect(registry.connect(outsider).pause()).to.be.revert(ethers);
    await registry.connect(pauser).pause(); expect(await registry.paused()).to.equal(true); await registry.connect(pauser).unpause();
    const v2 = await ethers.deployContract("CoordinatorRegistryV2");
    await expect(registry.connect(outsider).upgradeToAndCall(await v2.getAddress(), "0x")).to.be.revert(ethers);
    await registry.connect(upgrader).upgradeToAndCall(await v2.getAddress(), "0x");
    const upgraded = await ethers.getContractAt("CoordinatorRegistryV2", await registry.getAddress());
    expect(await upgraded.version()).to.equal(2n); expect(await upgraded.active(coordinator.address)).to.equal(true); expect(await upgraded.activeCount()).to.equal(5n); expect(await upgraded.threshold()).to.equal(4n);
  });
});

describe("registries and policy", function () {
  it("covers AddressRegistry, ProviderRegistry, ServiceRegistry, CoordinatorRegistry and policy boundaries", async function () {
    const { ethers, signers } = await context(); const [admin, upgrader, pauser, manager, operator, reward, outsider] = signers;
    const addressBook = (await proxy(ethers,"AddressRegistry",[admin.address,upgrader.address,pauser.address])).proxy;
    const key=ethers.id("vault"); await expect(addressBook.connect(outsider).set(key,reward.address)).to.be.revert(ethers);
    await expect(addressBook.set(key,ethers.ZeroAddress)).to.be.revert(ethers); await expect(addressBook.set(key,reward.address)).to.emit(addressBook,"AddressSet"); expect(await addressBook.addresses(key)).to.equal(reward.address);

    const services=(await proxy(ethers,"ServiceRegistry",[admin.address,upgrader.address,pauser.address,manager.address])).proxy; const sid=ethers.id("text");
    await expect(services.connect(manager).setService(sid,ethers.id("schema"),true)).to.emit(services,"ServiceSet"); expect((await services.services(sid)).active).to.equal(true);
    await expect(services.connect(outsider).setService(sid,ethers.id("x"),false)).to.be.revert(ethers);
    const policy=(await proxy(ethers,"TextGenerationPolicy",[admin.address,upgrader.address,pauser.address,1])).proxy;
    await expect(policy.connect(outsider).setBandwidthPerRequest(2)).to.be.revert(ethers); await expect(policy.setBandwidthPerRequest(0)).to.be.revert(ethers); await policy.setBandwidthPerRequest(3); expect(await policy.bandwidthPerRequest()).to.equal(3n);
    const coordinators=(await proxy(ethers,"CoordinatorRegistry",[admin.address,upgrader.address,pauser.address,signers.slice(0,5).map(x=>x.address)])).proxy;
    expect(await coordinators.threshold()).to.equal(4n); await coordinators.setCoordinator(signers[4].address,true); expect(await coordinators.activeCount()).to.equal(5n); await coordinators.setCoordinator(signers[4].address,false); expect(await coordinators.threshold()).to.equal(4n); expect(await coordinators.activeCount()).to.equal(4n); await coordinators.setCoordinator(signers[3].address,false); expect(await coordinators.quorumAvailable()).to.equal(false); await expect(coordinators.setCoordinator(outsider.address,true)).to.be.revert(ethers); await coordinators.setCoordinator(signers[3].address,true); await coordinators.setCoordinator(signers[4].address,true);
  });
});

describe("constructor and initializer boundaries", function () {
  it("rejects every zero-address and invalid fixed-topology configuration", async function () {
    const { ethers, signers } = await context();
    const [admin, upgrader, pauser, member] = signers;
    const five = signers.slice(0, 5).map((signer) => signer.address);
    await expectInvalidProxy(ethers, "CoordinatorRegistry", [admin.address, upgrader.address, pauser.address, five.slice(0, 4)]);
    await expectInvalidProxy(ethers, "CoordinatorRegistry", [admin.address, upgrader.address, pauser.address, [five[0], five[0], five[2], five[3], five[4]]]);
    await expectInvalidProxy(ethers, "CoordinatorRegistry", [admin.address, upgrader.address, pauser.address, [ethers.ZeroAddress, five[1], five[2], five[3], five[4]]]);
    await expectInvalidProxy(ethers, "ProviderRegistry", [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress]);
    await expectInvalidProxy(ethers, "ServiceRegistry", [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress]);
    await expectInvalidProxy(ethers, "TextGenerationPolicy", [admin.address, upgrader.address, pauser.address, 0]);
    await expectInvalidProxy(ethers, "StakeVault", [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress, member.address]);
    await expectInvalidProxy(ethers, "BandwidthManager", [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress, member.address]);
    await expectInvalidProxy(ethers, "AttestationVerifier", [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress]);
    await expectInvalidProxy(ethers, "VestingEscrow", [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress, member.address]);
    await expectInvalidProxy(ethers, "RewardTreasury", [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress, member.address, 1]);
    await expectInvalidProxy(ethers, "RewardDistributorV1", [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress, member.address, member.address, member.address]);
    await expectInvalidProxy(ethers, "RewardRootManager", [admin.address, upgrader.address, pauser.address, 0, member.address, member.address], "initializeWithDistributor");
    await expectInvalidProxy(ethers, "RewardAccounts", [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress, member.address]);
    await expectInvalidProxy(ethers, "RewardEscrow", [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress, member.address]);
    await expectInvalidProxy(ethers, "RewardVault", [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress, member.address]);
    await expectInvalidProxy(ethers, "EmissionController", [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress, 1, 1], "initializeWithDistributor");
    await expectInvalidProxy(ethers, "AddressRegistry", [admin.address, ethers.ZeroAddress, pauser.address]);
    await expectInvalidProxy(ethers, "AddressRegistry", [admin.address, upgrader.address, ethers.ZeroAddress]);
    await expect(ethers.deployContract("LinkisToken", [1, admin.address, ethers.ZeroAddress])).to.be.revert(ethers);
    await expectInvalidProxy(ethers, "TestFaucet", [admin.address, upgrader.address, pauser.address, member.address, 0, true]);
    await expectInvalidProxy(ethers, "TestFaucet", [admin.address, upgrader.address, pauser.address, ethers.ZeroAddress, 1, true]);
  });
});

describe("StakeVault and BandwidthManager", function () {
  it("accumulates fractional top-ups while requiring an observable initial position", async function () {
    const { ethers, signers } = await context();
    const [admin, upgrader, pauser, observer, user] = signers;
    const token = await ethers.deployContract("LinkisToken", [ethers.parseEther("100"), admin.address, user.address]);
    const vault = (await proxy(ethers, "StakeVault", [admin.address, upgrader.address, pauser.address, observer.address, await token.getAddress()])).proxy;
    await token.connect(user).approve(await vault.getAddress(), ethers.MaxUint256);

    await expect(vault.connect(user).stake(ethers.parseEther("9"), 7 * 86_400)).to.be.revertedWith("invalid stake");
    const initialStake = await vault.connect(user).stake(ethers.parseEther("15"), 7 * 86_400);
    const initialUnlock = await vault.unlockAt(user.address);
    await expect(initialStake).to.emit(vault, "Staked").withArgs(user.address, ethers.parseEther("15"), 1, initialUnlock);
    const fractionalIncrease = await vault.connect(user).stake(ethers.parseEther("4"), 7 * 86_400);
    const fractionalUnlock = await vault.unlockAt(user.address);
    await expect(fractionalIncrease).to.emit(vault, "StakeIncreased").withArgs(user.address, ethers.parseEther("4"), 0, fractionalUnlock);
    expect(fractionalUnlock).to.be.greaterThanOrEqual(initialUnlock);
    const unitIncrease = await vault.connect(user).stake(ethers.parseEther("1"), 7 * 86_400);
    const unitUnlock = await vault.unlockAt(user.address);
    await expect(unitIncrease).to.emit(vault, "StakeIncreased").withArgs(user.address, ethers.parseEther("1"), 1, unitUnlock);
    expect(unitUnlock).to.be.greaterThanOrEqual(fractionalUnlock);
    expect(await vault.staked(user.address)).to.equal(ethers.parseEther("20"));
    expect(await vault.bandwidthOf(user.address)).to.equal(2n);
  });

  it("conserves stake and non-transferable bandwidth across reservations and partial/full unstake", async function () {
    const { ethers, networkHelpers, signers }=await context(); const [admin,upgrader,pauser,observer,user,outsider]=signers;
    const token=await ethers.deployContract("LinkisToken",[ethers.parseEther("1000"),admin.address,user.address]);
    const vault=(await proxy(ethers,"StakeVault",[admin.address,upgrader.address,pauser.address,observer.address,await token.getAddress()])).proxy;
    await token.connect(user).approve(await vault.getAddress(),ethers.MaxUint256);
    await expect(vault.connect(user).stake(ethers.parseEther("9"),7*86400)).to.be.revert(ethers);
    const initialStake = await vault.connect(user).stake(ethers.parseEther("100"),7*86400); const initialUnlock = await vault.unlockAt(user.address);
    await expect(initialStake).to.emit(vault,"Staked").withArgs(user.address, ethers.parseEther("100"), 10, initialUnlock).and.to.emit(vault,"BandwidthChanged"); expect(await vault.bandwidthOf(user.address)).to.equal(10n);
    const increase = await vault.connect(user).stake(ethers.parseEther("10"),7*86400); const provenUnlock = await vault.unlockAt(user.address);
    await expect(increase).to.emit(vault,"StakeIncreased").withArgs(user.address, ethers.parseEther("10"), 1, provenUnlock); expect(provenUnlock).to.be.greaterThanOrEqual(initialUnlock); expect(await vault.bandwidthOf(user.address)).to.equal(11n);
    await expect(vault.connect(outsider).reserve(user.address,1)).to.be.revert(ethers); await expect(vault.connect(observer).reserve(user.address,7)).to.emit(vault,"BandwidthChanged").withArgs(user.address,4,7); expect(await vault.availableBandwidth(user.address)).to.equal(4n);
    await expect(vault.connect(user).unstake(ethers.parseEther("10"))).to.be.revert(ethers);
    await networkHelpers.time.increase(7*86400+1); await expect(vault.connect(user).unstake(ethers.parseEther("50"))).to.be.revert(ethers);
    await expect(vault.connect(observer).release(user.address,4)).to.emit(vault,"BandwidthChanged"); await expect(vault.connect(user).unstake(ethers.parseEther("40"))).to.emit(vault,"Unstaked").withArgs(user.address, ethers.parseEther("40"), 4, provenUnlock).and.to.emit(vault,"BandwidthChanged"); expect(await vault.staked(user.address)).to.equal(ethers.parseEther("70")); expect(await vault.bandwidthOf(user.address)).to.equal(7n);
    await vault.connect(observer).release(user.address,3); await expect(vault.connect(user).unstake(ethers.parseEther("70"))).to.emit(vault,"Unstaked").withArgs(user.address, ethers.parseEther("70"), 7, provenUnlock); expect(await vault.staked(user.address)).to.equal(0n);
    // Unstaked tokens wait out the unbonding in the vault before they can leave.
    expect(await vault.unbonding(user.address)).to.equal(ethers.parseEther("110")); expect(await token.balanceOf(await vault.getAddress())).to.equal(ethers.parseEther("110"));
    await expect(vault.connect(user).withdraw()).to.be.revertedWith("unbonding"); await networkHelpers.time.increase(7*86400);
    await expect(vault.connect(user).withdraw()).to.emit(vault,"Withdrawn").withArgs(user.address, ethers.parseEther("110")); expect(await token.balanceOf(await vault.getAddress())).to.equal(0n);

    const vault2=(await proxy(ethers,"StakeVault",[admin.address,upgrader.address,pauser.address,admin.address,await token.getAddress()])).proxy;
    const manager=(await proxy(ethers,"BandwidthManager",[admin.address,upgrader.address,pauser.address,observer.address,await vault2.getAddress()])).proxy;
    expect(await manager.authorizedObserver(observer.address)).to.equal(true); expect(await manager.authorizedObserver(outsider.address)).to.equal(false);
    await vault2.grantRole(await vault2.STAKE_OBSERVER_ROLE(),await manager.getAddress()); await token.connect(user).approve(await vault2.getAddress(),ethers.MaxUint256); await vault2.connect(user).stake(ethers.parseEther("20"),7*86400);
    await expect(manager.connect(observer).reserve(ethers.id("sentinel-account"),"0x0000000000000000000000000000000000000001",1)).to.be.revert(ethers);
    const fencedId=ethers.id("release-before-reserve");
    await expect(manager.connect(observer).release(fencedId)).to.emit(manager,"BandwidthReleased");
    await expect(manager.connect(observer).reserve(fencedId,user.address,1)).to.be.revert(ethers);
    const reservationId=ethers.id("request-1");
    await expect(manager.connect(outsider).reserve(reservationId,user.address,1)).to.be.revert(ethers);
    await expect(manager.connect(observer).reserve(reservationId,user.address,1)).to.emit(manager,"BandwidthReserved");
    expect(await manager.available(user.address)).to.equal(1n);
    await expect(manager.connect(observer).reserve(reservationId,user.address,1)).not.to.emit(manager,"BandwidthReserved");
    expect(await manager.available(user.address)).to.equal(1n);
    await expect(manager.connect(observer).reserve(reservationId,user.address,2)).to.be.revert(ethers);
    await expect(manager.connect(observer).reserve(reservationId,outsider.address,1)).to.be.revert(ethers);
    await expect(manager.connect(observer).release(reservationId)).to.emit(manager,"BandwidthReleased");
    expect(await manager.available(user.address)).to.equal(2n);
    await expect(manager.connect(observer).release(reservationId)).not.to.emit(manager,"BandwidthReleased");
    await expect(manager.connect(observer).reserve(reservationId,user.address,1)).to.be.revert(ethers);
  });

  it("binds single and cumulative stake bandwidth to the observable uint64 range before moving tokens", async function () {
    const { ethers, signers } = await context();
    const [admin, upgrader, pauser, observer, user, outsider] = signers;
    const units = 10n * 10n ** 18n;
    const maximumBandwidth = (1n << 64n) - 1n;
    const exactMaximumStake = maximumBandwidth * units;
    const overflowStake = (maximumBandwidth + 1n) * units;

    const token = await ethers.deployContract("LinkisToken", [exactMaximumStake * 2n, admin.address, user.address]);
    const vault = (await proxy(ethers, "StakeVault", [admin.address, upgrader.address, pauser.address, observer.address, await token.getAddress()])).proxy;
    await token.connect(user).approve(await vault.getAddress(), ethers.MaxUint256);
    await expect(vault.connect(user).stake(exactMaximumStake, 7 * 86_400)).to.emit(vault, "Staked");
    expect(await vault.bandwidthOf(user.address)).to.equal(maximumBandwidth);
    expect(await vault.MAX_OBSERVABLE_BANDWIDTH()).to.equal(maximumBandwidth);

    const userBalanceBefore = await token.balanceOf(user.address);
    const vaultBalanceBefore = await token.balanceOf(await vault.getAddress());
    const unlockBefore = await vault.unlockAt(user.address);
    await expect(vault.connect(user).stake(units, 8 * 86_400)).to.be.revertedWith("bandwidth overflow");
    expect(await token.balanceOf(user.address)).to.equal(userBalanceBefore);
    expect(await token.balanceOf(await vault.getAddress())).to.equal(vaultBalanceBefore);
    expect(await vault.staked(user.address)).to.equal(exactMaximumStake);
    expect(await vault.unlockAt(user.address)).to.equal(unlockBefore);

    const token2 = await ethers.deployContract("LinkisToken", [overflowStake * 2n, admin.address, outsider.address]);
    const vault2 = (await proxy(ethers, "StakeVault", [admin.address, upgrader.address, pauser.address, observer.address, await token2.getAddress()])).proxy;
    await token2.connect(outsider).approve(await vault2.getAddress(), ethers.MaxUint256);
    const outsiderBalanceBefore = await token2.balanceOf(outsider.address);
    await expect(vault2.connect(outsider).stake(overflowStake, 7 * 86_400)).to.be.revertedWith("bandwidth overflow");
    expect(await token2.balanceOf(outsider.address)).to.equal(outsiderBalanceBefore);
    expect(await token2.balanceOf(await vault2.getAddress())).to.equal(0n);
    expect(await vault2.staked(outsider.address)).to.equal(0n);
    expect(await vault2.unlockAt(outsider.address)).to.equal(0n);
  });

  it("binds the stake unlock timestamp to the observable RFC3339 range before moving tokens", async function () {
    const { ethers, networkHelpers, signers } = await context();
    const [admin, upgrader, pauser, observer, user] = signers;
    const amount = ethers.parseEther("10");
    const token = await ethers.deployContract("LinkisToken", [amount * 4n, admin.address, user.address]);
    const vault = (await proxy(ethers, "StakeVault", [
      admin.address, upgrader.address, pauser.address, observer.address, await token.getAddress(),
    ])).proxy;
    await token.connect(user).approve(await vault.getAddress(), ethers.MaxUint256);

    const maximumUnlockAt = 253_402_300_799n;
    const anchor = BigInt(await networkHelpers.time.latest()) + 10n;
    const exactDuration = maximumUnlockAt - anchor;
    await networkHelpers.time.setNextBlockTimestamp(anchor);
    await expect(vault.connect(user).stake(amount, exactDuration)).to.emit(vault, "Staked");
    expect(await vault.MAX_OBSERVABLE_UNLOCK_AT()).to.equal(maximumUnlockAt);
    expect(await vault.unlockAt(user.address)).to.equal(maximumUnlockAt);

    const userBalanceBefore = await token.balanceOf(user.address);
    const vaultBalanceBefore = await token.balanceOf(await vault.getAddress());
    const stakeBefore = await vault.staked(user.address);
    await networkHelpers.time.setNextBlockTimestamp(anchor + 1n);
    await expect(vault.connect(user).stake(1n, exactDuration)).to.be.revertedWith("unlock overflow");
    expect(await token.balanceOf(user.address)).to.equal(userBalanceBefore);
    expect(await token.balanceOf(await vault.getAddress())).to.equal(vaultBalanceBefore);
    expect(await vault.staked(user.address)).to.equal(stakeBefore);
    expect(await vault.unlockAt(user.address)).to.equal(maximumUnlockAt);
  });
});

describe("EmissionController and RewardTreasury", function () {
  it("releases 10% a year of what is out and never more than 40%", async function () {
    const { ethers, networkHelpers, signers }=await context(); const [admin,upgrader,pauser,distributor,recipient]=signers; const now=await networkHelpers.time.latest(); const supply=ethers.parseEther("1000");
    const emission=(await proxy(ethers,"EmissionController",[admin.address,upgrader.address,pauser.address,supply,now])).proxy;
    expect(await emission.maximumEmissionAt(now)).to.equal(0n); expect(await emission.maximumEmissionAt(now+365*86400)).to.equal(supply*6n/100n); expect(await emission.maximumEmissionAt(now+4*365*86400)).to.equal(supply*27846n/100_000n); expect(await emission.maximumEmissionAt(now+8*365*86400)).to.equal(supply*40n/100n); expect(await emission.maximumEmissionAt(now+80*365*86400)).to.be.lte(supply*40n/100n);
    await expect(emission.recordEmission(supply)).to.be.revert(ethers); await networkHelpers.time.increase(2*365*86400); const half=await emission.maximumEmissionAt(await networkHelpers.time.latest()); await emission.recordEmission(half); await expect(emission.recordEmission(ethers.parseEther("1"))).to.be.revert(ethers);
    const token=await ethers.deployContract("LinkisToken",[supply,admin.address,recipient.address]); const treasury=(await proxy(ethers,"RewardTreasury",[admin.address,upgrader.address,pauser.address,distributor.address,await token.getAddress(),supply*40n/100n])).proxy;
    await token.connect(admin).transfer(await treasury.getAddress(),supply*40n/100n); await expect(treasury.connect(recipient).release(recipient.address,1)).to.be.revert(ethers);
    await treasury.connect(distributor).release(recipient.address,supply*40n/100n); await expect(treasury.connect(distributor).release(recipient.address,1)).to.be.revert(ethers); expect(await treasury.released()).to.equal(supply*40n/100n);
  });
});

describe("RewardRootManager", function () {
  it("requires a sorted EIP-712 quorum of the stake while leaving the relayer permissionless", async function () {
    const connection=await context(); const f=await rewardStack(connection); const { ethers, networkHelpers, roots, wallets }=f; const relayer=f.outsider; const user=f.manager;
    const relayerRole=await roots.RELAYER_ROLE(); await roots.grantRole(relayerRole,f.pauser.address); expect(await roots.hasRole(relayerRole,f.pauser.address)).to.equal(true);
    const account=await f.join("provider-a",user,17_000_000n); const facts=f.providerFacts("provider-a",{[CHAT]:500n}); const totals=f.totalsOf({[CHAT]:500n}); const claims=f.claimsOf([[PROVIDER,user.address,facts]]); const leaf=await roots.leaf(1,PROVIDER,user.address,facts); expect(await roots.rootOf(1,claims)).to.equal(leaf);
    const root=await f.attest(1,leaf,totals); const signatures=f.sign(root,wallets);
    await expect(roots.connect(f.pauser).publish(root,signatures.slice(0,3),totals,claims)).to.be.revert(ethers);
    await expect(roots.connect(relayer).publish(root,[signatures[0],signatures[0],signatures[2],signatures[3]],totals,claims)).to.be.revert(ethers);
    // An account holding no stake carries no weight, so a quorum cannot be
    // assembled out of strangers.
    const stranger=ethers.Wallet.createRandom(); expect(await f.vault.bandwidthOf(stranger.address)).to.equal(0n);
    await expect(roots.connect(relayer).publish(root,f.sign(root,sortedByAddress([...wallets.slice(0,3),stranger])),totals,claims)).to.be.revert(ethers);
    expect(await f.vault.totalBandwidth()).to.equal(5n); expect(quorumOf(5)).to.equal(4);
    const chain=f.domain.chainId;
    for (const change of [{destinationChainId:chain+1n},{destinationContract:await f.treasury.getAddress()},{expiry:BigInt(await networkHelpers.time.latest()-1)},{sourceNetworkId:667},{protocolVersion:2},{epochId:0},{nonce:0}]) {
      const wrong={...root,...change}; await expect(roots.connect(relayer).publish(wrong,f.sign(wrong),totals,claims)).to.be.revert(ethers);
    }
    await expect(roots.connect(relayer).publish(root,f.sign(root,wallets.slice(0,4),{...f.domain,chainId:chain+1n}),totals,claims)).to.be.revert(ethers);
    await expect(roots.connect(relayer).publish(root,f.sign(root,wallets.slice(0,4),{...f.domain,verifyingContract:await f.treasury.getAddress()}),totals,claims)).to.be.revert(ethers);
    await expect(roots.connect(relayer).publish({...root,root:ethers.id("mutated")},signatures.slice(0,4),totals,claims)).to.be.revert(ethers);
    // Whoever carries the epoch cannot change the totals it is priced from.
    await expect(roots.connect(relayer).publish(root,signatures.slice(0,4),f.totalsOf({[CHAT]:1n}),claims)).to.be.revert(ethers);
    await expect(roots.connect(relayer).publish(root,signatures.slice(0,4),totals,claims)).to.emit(roots,"RootAuthorized").withArgs(leaf,1,1,relayer.address);
    expect(await roots.nonceUsed(1)).to.equal(true); expect(await roots.epochUsed(1)).to.equal(true); expect(await roots.roots(leaf)).to.equal(true);
    await expect(roots.connect(relayer).publish(root,signatures.slice(0,4),totals,claims)).to.be.revert(ethers);
    const later=f.claimsOf([[PROVIDER,user.address,f.providerFacts("provider-a",{[CHAT]:1n})]]);
    for (const [change,reason] of [[{epochId:2},"nonce replay"],[{nonce:2},"epoch replay"]] as const) {
      const replay={...root,...change,root:await roots.rootOf("epochId" in change?2:1,later)}; await expect(roots.connect(relayer).publish(replay,f.sign(replay),totals,later)).to.be.revertedWith(reason);
    }
    // The only work of the day earns all of the day, less the coordinators' 2%.
    const rate=(BigInt(await f.emission.maximumEmissionAt(root.epochEnd))-BigInt(await f.emission.maximumEmissionAt(root.epochStart)))/500n;
    expect(await f.heldBy(account)).to.equal(rate*500n*98n/100n); expect((await f.accounts.accountOf(account)).owner).to.equal(user.address);
    const paused=await f.attest(3,ethers.id("paused"),totals); await roots.connect(f.pauser).pause(); await expect(roots.connect(relayer).publish(paused,f.sign(paused),totals,claims)).to.be.revert(ethers);
  });
});

describe("AttestationVerifier and RewardVault", function () {
  it("requires the fixed source domain, a sorted quorum of the stake, and prevents destination, nonce and cashout replay", async function () {
    const { ethers, networkHelpers, signers }=await context(); const [admin,upgrader,pauser,recipient,registeredRelayer,unregisteredRelayer]=signers; const wallets=Array.from({length:5},()=>ethers.Wallet.createRandom());
    // One unit of stake each, in a token of its own because the reward token's
    // supply is fully allocated. Five units put the threshold at
    // floor(5*2/3)+1 = 4, which is the number this test used to read out of a
    // registry -- except it is now derived from the same stake the layer one
    // derives voting power from, so there is one answer to who counts.
    const stake=await stakeToken(ethers,admin);
    const stakeVault=await stakeVaultWith(ethers,networkHelpers,admin,stake,sortedByAddress(wallets).map(w=>({wallet:w,units:1})));
    expect(await stakeVault.totalBandwidth()).to.equal(5n); expect(quorumOf(5)).to.equal(4);
    const verifier=(await verifierOn(ethers,stakeVault,admin,upgrader,pauser)).proxy;
    const digest=ethers.id("attestation"); const signatureRecords=wallets.map(w=>({address:w.address,sig:w.signingKey.sign(digest).serialized})).sort((a,b)=>a.address.toLowerCase().localeCompare(b.address.toLowerCase())); const signatures=signatureRecords.map(x=>x.sig);
    await expect(verifier.verify(digest,signatures.slice(0,3))).to.be.revert(ethers); await expect(verifier.verify(digest,[signatures[0],signatures[0],signatures[2],signatures[3]])).to.be.revert(ethers); expect(await verifier.verify(digest,signatures.slice(0,4))).to.equal(true);
    // Any one holder may be absent and the rest still decide; any two absent
    // and they do not. That is what the revocation loop here used to assert
    // against a fixed list, now asserted against the stake itself.
    for(const absent of signatureRecords){const remaining=signatureRecords.filter(record=>record.address!==absent.address).map(record=>record.sig);await expect(verifier.verify(digest,remaining.slice(0,3))).to.be.revert(ethers);expect(await verifier.verify(digest,remaining)).to.equal(true);}
    // An account with no stake is refused outright: the signature recovers, it
    // just carries nothing, so a quorum cannot be padded with strangers.
    const stranger=ethers.Wallet.createRandom(); expect(await stakeVault.bandwidthOf(stranger.address)).to.equal(0n);
    await expect(verifier.verify(digest,sortedByAddress([...wallets.slice(0,3),stranger]).map(w=>w.signingKey.sign(digest).serialized))).to.be.revertedWithCustomError(verifier,"InactiveSigner");
    const token=await ethers.deployContract("LinkisToken",[ethers.parseEther("1000"),admin.address,recipient.address]);
    const treasury=(await proxy(ethers,"RewardTreasury",[admin.address,upgrader.address,pauser.address,admin.address,await token.getAddress(),ethers.parseEther("400")])).proxy;
    const genesis=BigInt(await networkHelpers.time.latest())-4n*365n*86_400n;
    const emission=(await proxy(ethers,"EmissionController",[admin.address,upgrader.address,pauser.address,ethers.parseEther("1000"),genesis])).proxy;
    const vault=(await proxy(ethers,"RewardVault",[admin.address,upgrader.address,pauser.address,await token.getAddress(),await verifier.getAddress()])).proxy;
    await vault.configureRewardSource(await treasury.getAddress(),await emission.getAddress()); await treasury.grantRole(await treasury.REWARD_ROOT_ROLE(),await vault.getAddress()); await emission.grantRole(await emission.REWARD_DISTRIBUTOR_ROLE(),await vault.getAddress()); await token.connect(admin).transfer(await treasury.getAddress(),ethers.parseEther("400")); const relayerRole=await vault.RELAYER_ROLE(); expect(relayerRole).not.to.equal(await vault.DEFAULT_ADMIN_ROLE()); expect(relayerRole).not.to.equal(await vault.UPGRADER_ROLE()); expect(relayerRole).not.to.equal(await vault.PAUSER_ROLE()); expect(await vault.getRoleAdmin(relayerRole)).to.equal(await vault.DEFAULT_ADMIN_ROLE()); await vault.grantRole(relayerRole,registeredRelayer.address); expect(await vault.hasRole(relayerRole,registeredRelayer.address)).to.equal(true); expect(await vault.hasRole(relayerRole,unregisteredRelayer.address)).to.equal(false);
    expect(await vault.PROTOCOL_VERSION()).to.equal(1n); expect(await vault.SOURCE_NETWORK_ID()).to.equal(666n); const chain=(await ethers.provider.getNetwork()).chainId; const expiry=BigInt(await networkHelpers.time.latest()+3600); const c={protocolVersion:1,sourceNetworkId:666,sourceL1Height:10,sourceAppHash:ethers.id("app"),cashoutId:ethers.id("cash"),recipient:recipient.address,amount:ethers.parseEther("10"),nonce:7,destinationChainId:chain,destinationContract:await vault.getAddress(),expiry};
    const domain={name:"Linkis RewardVault",version:"1",chainId:chain,verifyingContract:await vault.getAddress()}; const types={Cashout:[{name:"protocolVersion",type:"uint256"},{name:"sourceNetworkId",type:"uint256"},{name:"sourceL1Height",type:"uint256"},{name:"sourceAppHash",type:"bytes32"},{name:"cashoutId",type:"bytes32"},{name:"recipient",type:"address"},{name:"amount",type:"uint256"},{name:"nonce",type:"uint256"},{name:"destinationChainId",type:"uint256"},{name:"destinationContract",type:"address"},{name:"expiry",type:"uint256"}]};
    const signCashout=(cashout:typeof c)=>{const cashDigest=ethers.TypedDataEncoder.hash(domain,types,cashout);return wallets.map(w=>({address:w.address,sig:w.signingKey.sign(cashDigest).serialized})).sort((a,b)=>a.address.toLowerCase().localeCompare(b.address.toLowerCase()));}; const cashRecords=signCashout(c); const cashSigs=cashRecords.slice(0,4).map(x=>x.sig);
    const wrongProtocol={...c,protocolVersion:2,cashoutId:ethers.id("wrong-protocol"),nonce:8}; await expect(vault.execute(wrongProtocol,signCashout(wrongProtocol).slice(0,4).map(x=>x.sig))).to.be.revertedWith("wrong protocol version"); const wrongSource={...c,sourceNetworkId:667,cashoutId:ethers.id("wrong-source"),nonce:9}; await expect(vault.execute(wrongSource,signCashout(wrongSource).slice(0,4).map(x=>x.sig))).to.be.revertedWith("wrong source network");
    // Three of the five hold three units of five: below the threshold, so the
    // cashout is refused however well formed it is.
    await expect(vault.execute(c,cashRecords.slice(2).map(x=>x.sig))).to.be.revert(ethers);
    await expect(vault.connect(registeredRelayer).execute(c,cashSigs.slice(0,3))).to.be.revert(ethers); await expect(vault.execute({...c,destinationChainId:1},cashSigs)).to.be.revert(ethers); await expect(vault.connect(unregisteredRelayer).execute(c,cashSigs)).to.emit(vault,"CashoutExecuted"); await expect(vault.execute(c,cashSigs)).to.be.revert(ethers); expect(await token.balanceOf(await vault.getAddress())).to.equal(0n); expect(await token.balanceOf(await treasury.getAddress())).to.equal(ethers.parseEther("390")); expect(await treasury.released()).to.equal(ethers.parseEther("10")); expect(await emission.emitted()).to.equal(ethers.parseEther("10"));
    await verifier.connect(pauser).pause(); await expect(verifier.verify(digest,signatures.slice(0,4))).to.be.revert(ethers);
  });
});

describe("TestFaucet", function () {
  it("transfers treasury funds repeatedly under a per-claim cap and stays disabled outside test profiles", async function () {
    const { ethers, signers }=await context(); const [admin,upgrader,pauser,user]=signers; const token=await ethers.deployContract("LinkisToken",[ethers.parseEther("100"),admin.address,user.address]);
    const faucet=(await proxy(ethers,"TestFaucet",[admin.address,upgrader.address,pauser.address,await token.getAddress(),ethers.parseEther("2"),true])).proxy; await token.connect(admin).transfer(await faucet.getAddress(),ethers.parseEther("10")); await expect(faucet.claim(user.address,ethers.parseEther("2"))).to.emit(faucet,"FaucetClaimed").withArgs(user.address,ethers.parseEther("2"),admin.address); await faucet.claim(user.address,ethers.parseEther("1")); await expect(faucet.claim(user.address,ethers.parseEther("3"))).to.be.revert(ethers); await expect(faucet.claim(ethers.ZeroAddress,1)).to.be.revert(ethers); await expect(faucet.claim(user.address,0)).to.be.revert(ethers);
    const disabled=(await proxy(ethers,"TestFaucet",[admin.address,upgrader.address,pauser.address,await token.getAddress(),1,false])).proxy; await expect(disabled.claim(user.address,1)).to.be.revert(ethers);
  });
});
