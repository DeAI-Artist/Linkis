import { expect } from "chai";
import { network } from "hardhat";
import Linkis from "../ignition/modules/Linkis.js";
import { trackedConnection } from "./branch-coverage.js";

describe("deterministic complete deployment",function(){
  // Ignition deploys the complete proxy graph twice in the idempotency case.
  // Gas instrumentation is deliberately slower than the normal test runner,
  // so this suite needs the same explicit allowance as the Stella graph tests.
  this.timeout(180_000);

  it("deploys every contract through proxies, records artifacts, and is idempotent",async function(){
    const connection=trackedConnection(await network.create());const first=await connection.ignition.deploy(Linkis,{deploymentId:"linkis-local-test"});if(!("faucet" in first))throw new Error("local deployment omitted TestFaucet");const addresses=await Promise.all(Object.values(first).map(c=>c.getAddress()));expect(new Set(addresses).size).to.equal(addresses.length);expect(await first.token.balanceOf(await first.rewardTreasury.getAddress())).to.equal((await first.token.totalSupply())*40n/100n);expect(await first.token.balanceOf(await first.faucet.getAddress())).to.equal(10n**24n);expect(await first.token.balanceOf(await first.rewardVault.getAddress())).to.equal(0n);expect(await first.rewardVault.treasury()).to.equal(await first.rewardTreasury.getAddress());expect(await first.rewardVault.emissionController()).to.equal(await first.emissionController.getAddress());expect(await first.coordinatorRegistry.activeCount()).to.equal(5n);expect(await first.bandwidthManager.stakeVault()).to.equal(await first.stakeVault.getAddress());expect(await first.rewardRootManager.sourceNetworkId()).to.equal(666n);expect(await first.rewardRootManager.verifier()).to.equal(await first.attestationVerifier.getAddress());expect(await first.rewardRootManager.distributor()).to.equal(await first.rewardDistributor.getAddress());
    const signers=await connection.ethers.getSigners();const bootstrap=signers[0];const relayer=signers[5];const supply=await first.token.totalSupply();expect(await first.token.balanceOf(bootstrap.address)).to.equal(supply*60n/100n-10n**24n);expect(await first.token.balanceOf(bootstrap.address)+await first.token.balanceOf(await first.rewardTreasury.getAddress())+await first.token.balanceOf(await first.faucet.getAddress())+await first.token.balanceOf(await first.rewardVault.getAddress())).to.equal(supply);const governed=[first.addressRegistry,first.coordinatorRegistry,first.providerRegistry,first.serviceRegistry,first.stakeVault,first.bandwidthManager,first.textGenerationPolicy,first.rewardTreasury,first.emissionController,first.rewardRootManager,first.rewardDistributor,first.rewardAccounts,first.attestationVerifier,first.rewardVault,first.faucet];for(const contract of governed){expect(await contract.hasRole(await contract.DEFAULT_ADMIN_ROLE(),bootstrap.address)).to.equal(false);expect(await contract.hasRole(await contract.UPGRADER_ROLE(),bootstrap.address)).to.equal(false);expect(await contract.hasRole(await contract.PAUSER_ROLE(),bootstrap.address)).to.equal(false);expect(await contract.hasRole(await contract.DEFAULT_ADMIN_ROLE(),await first.governanceTimelock.getAddress())).to.equal(true);expect(await contract.hasRole(await contract.UPGRADER_ROLE(),await first.governanceTimelock.getAddress())).to.equal(true);expect(await contract.hasRole(await contract.PAUSER_ROLE(),await first.emergencyPauseMultisig.getAddress())).to.equal(true);}expect(await first.governanceTimelock.hasRole(await first.governanceTimelock.DEFAULT_ADMIN_ROLE(),bootstrap.address)).to.equal(false);expect(await first.rewardTreasury.hasRole(await first.rewardTreasury.REWARD_ROOT_ROLE(),await first.rewardDistributor.getAddress())).to.equal(true);expect(await first.rewardTreasury.hasRole(await first.rewardTreasury.REWARD_ROOT_ROLE(),await first.rewardVault.getAddress())).to.equal(true);expect(await first.emissionController.hasRole(await first.emissionController.REWARD_DISTRIBUTOR_ROLE(),await first.rewardDistributor.getAddress())).to.equal(true);expect(await first.emissionController.hasRole(await first.emissionController.REWARD_DISTRIBUTOR_ROLE(),await first.rewardVault.getAddress())).to.equal(true);expect(await first.rewardDistributor.hasRole(await first.rewardDistributor.REWARD_ROOT_ROLE(),await first.rewardRootManager.getAddress())).to.equal(true);expect(await first.rewardRootManager.hasRole(await first.rewardRootManager.RELAYER_ROLE(),relayer.address)).to.equal(true);expect(await first.rewardVault.hasRole(await first.rewardVault.RELAYER_ROLE(),relayer.address)).to.equal(true);expect(await first.upgradeMultisig.getAddress()).not.to.equal(await first.executorMultisig.getAddress());expect(await first.executorMultisig.getAddress()).not.to.equal(await first.emergencyPauseMultisig.getAddress());
    const cleanConnection=trackedConnection(await network.create());const second=await cleanConnection.ignition.deploy(Linkis);const repeated=await Promise.all(Object.values(second).map(c=>c.getAddress()));expect(repeated).to.deep.equal(addresses);
  });

  it("honors the generated local bandwidth-operator and relayer parameters",async function(){
    const connection=trackedConnection(await network.create());const signers=await connection.ethers.getSigners();const fallbackObserver=signers[4];const fallbackRelayer=signers[5];const configuredObserver=signers[7];const configuredRelayer=signers[8];
    const deployed=await connection.ignition.deploy(Linkis,{deploymentId:"linkis-local-operator-override",parameters:{Linkis:{stakeObserverAddress:configuredObserver.address,relayerAddress:configuredRelayer.address}}});
    expect(await deployed.bandwidthManager.authorizedObserver(configuredObserver.address)).to.equal(true);
    expect(await deployed.bandwidthManager.authorizedObserver(fallbackObserver.address)).to.equal(false);
    expect(await deployed.rewardRootManager.hasRole(await deployed.rewardRootManager.RELAYER_ROLE(),configuredRelayer.address)).to.equal(true);
    expect(await deployed.rewardVault.hasRole(await deployed.rewardVault.RELAYER_ROLE(),configuredRelayer.address)).to.equal(true);
    expect(await deployed.rewardRootManager.hasRole(await deployed.rewardRootManager.RELAYER_ROLE(),fallbackRelayer.address)).to.equal(false);
    expect(await deployed.rewardVault.hasRole(await deployed.rewardVault.RELAYER_ROLE(),fallbackRelayer.address)).to.equal(false);
  });

  it("fails closed when an Ignition reward cap is not exactly 40 percent of supply", async function () {
    const connection = trackedConnection(await network.create());
    let failure: unknown;
    try {
      await connection.ignition.deploy(Linkis, {
        deploymentId: "linkis-local-invalid-reward-cap",
        parameters: { Linkis: { totalSupply: 101n, rewardCap: 39n, faucetFunding: 0n } },
      });
    } catch (error) {
      failure = error;
    }
    expect(failure).not.to.equal(undefined);
    expect(String(failure)).to.include("reward cap mismatch");
  });
});
