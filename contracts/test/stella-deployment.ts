import fs from "node:fs";
import path from "node:path";
import { performance } from "node:perf_hooks";
import { fileURLToPath } from "node:url";

import { expect } from "chai";
import { network } from "hardhat";

import LinkisStella from "../ignition/modules/LinkisStella.js";
import LinkisStellaWithFaucet from "../ignition/modules/LinkisStellaWithFaucet.js";
import { trackedConnection } from "./branch-coverage.js";


const TOTAL_SUPPLY = 10n ** 27n;
const FAUCET_FUNDING = 10n ** 24n;
const REPORT = fileURLToPath(new URL("../../reports/contracts/stella-modules.json", import.meta.url));

type BenchmarkRow = {
  profile: "no-faucet" | "opt-in-faucet";
  module_id: string;
  deployment_id: string;
  deployment_latency_ms: number;
  returned_contracts: number;
};

async function deployExternalGovernance(ethers: any, signers: any[]) {
  const owners = signers.slice(0, 5).map((signer) => signer.address);
  const upgrade = await ethers.deployContract("DevelopmentMultisig", [owners]);
  const executor = await ethers.deployContract("DevelopmentMultisig", [owners]);
  const emergency = await ethers.deployContract("DevelopmentMultisig", [owners]);
  await Promise.all([upgrade.waitForDeployment(), executor.waitForDeployment(), emergency.waitForDeployment()]);
  const timelock = await ethers.deployContract("LinkisTimelock", [
    3600n,
    [await upgrade.getAddress()],
    [await executor.getAddress()],
    ethers.ZeroAddress,
  ]);
  await timelock.waitForDeployment();
  return { upgrade, executor, emergency, timelock };
}

async function parameters(signers: any[], governance: any, faucet: boolean) {
  return {
    LinkisStella: {
      treasuryAdminAddress: signers[6].address,
      upgradeMultisigAddress: await governance.upgrade.getAddress(),
      governanceExecutorAddress: await governance.executor.getAddress(),
      emergencyPauseMultisigAddress: await governance.emergency.getAddress(),
      governanceTimelockAddress: await governance.timelock.getAddress(),
      coordinator0Address: signers[0].address,
      coordinator1Address: signers[1].address,
      coordinator2Address: signers[2].address,
      coordinator3Address: signers[3].address,
      coordinator4Address: signers[4].address,
      stakeObserverAddress: signers[7].address,
      relayerAddress: signers[8].address,
      sourceNetworkId: 666n,
      totalSupply: TOTAL_SUPPLY,
      remainderDistributionAddress: signers[0].address,
      rewardCap: TOTAL_SUPPLY * 40n / 100n,
      genesisTime: 1_800_000_000n,
      faucetFunding: faucet ? FAUCET_FUNDING : 0n,
      faucetMaxClaim: 10n ** 21n,
      enableFaucet: faucet,
    },
  };
}

async function assertExternalGovernanceBinding(ethers: any, deployed: any, governance: any) {
  const bindings = [
    [deployed.upgradeMultisig, governance.upgrade],
    [deployed.executorMultisig, governance.executor],
    [deployed.emergencyPauseMultisig, governance.emergency],
    [deployed.governanceTimelock, governance.timelock],
  ];
  for (const [actual, expected] of bindings) {
    const address = await expected.getAddress();
    expect(await actual.getAddress()).to.equal(address);
    expect(await ethers.provider.getCode(address)).not.to.equal("0x");
  }
}

async function assertRoleHandoff(deployed: any, bootstrap: string, timelock: string, emergency: string) {
  const governed = [
    deployed.addressRegistry,
    deployed.coordinatorRegistry,
    deployed.providerRegistry,
    deployed.serviceRegistry,
    deployed.stakeVault,
    deployed.bandwidthManager,
    deployed.textGenerationPolicy,
    deployed.rewardTreasury,
    deployed.emissionController,
    deployed.rewardRootManager,
    deployed.rewardDistributor,
    deployed.rewardAccounts,
    deployed.attestationVerifier,
    deployed.rewardVault,
    ...(deployed.faucet === undefined ? [] : [deployed.faucet]),
  ];
  for (const contract of governed) {
    const admin = await contract.DEFAULT_ADMIN_ROLE();
    const upgrader = await contract.UPGRADER_ROLE();
    const pauser = await contract.PAUSER_ROLE();
    expect(await contract.hasRole(admin, bootstrap)).to.equal(false);
    expect(await contract.hasRole(upgrader, bootstrap)).to.equal(false);
    expect(await contract.hasRole(pauser, bootstrap)).to.equal(false);
    expect(await contract.hasRole(admin, timelock)).to.equal(true);
    expect(await contract.hasRole(upgrader, timelock)).to.equal(true);
    expect(await contract.hasRole(pauser, emergency)).to.equal(true);
  }
}

async function assertFunding(deployed: any, remainder: string, expectedFaucetFunding: bigint) {
  const treasury = await deployed.token.balanceOf(await deployed.rewardTreasury.getAddress());
  const vault = await deployed.token.balanceOf(await deployed.rewardVault.getAddress());
  const faucet = deployed.faucet === undefined ? 0n : await deployed.token.balanceOf(await deployed.faucet.getAddress());
  const remainderBalance = await deployed.token.balanceOf(remainder);
  expect(await deployed.token.totalSupply()).to.equal(TOTAL_SUPPLY);
  expect(treasury).to.equal(TOTAL_SUPPLY * 40n / 100n);
  expect(vault).to.equal(0n);
  expect(faucet).to.equal(expectedFaucetFunding);
  expect(remainderBalance).to.equal(TOTAL_SUPPLY * 60n / 100n - expectedFaucetFunding);
  expect(treasury + vault + faucet + remainderBalance).to.equal(TOTAL_SUPPLY);
  expect(await deployed.rewardVault.treasury()).to.equal(await deployed.rewardTreasury.getAddress());
  expect(await deployed.rewardVault.emissionController()).to.equal(await deployed.emissionController.getAddress());
  expect(await deployed.rewardTreasury.hasRole(await deployed.rewardTreasury.REWARD_ROOT_ROLE(), await deployed.rewardVault.getAddress())).to.equal(true);
  expect(await deployed.emissionController.hasRole(await deployed.emissionController.REWARD_DISTRIBUTOR_ROLE(), await deployed.rewardVault.getAddress())).to.equal(true);
  expect(await deployed.emissionController.hasRole(await deployed.emissionController.EPOCH_BUDGET_ROLE(), await deployed.rewardRootManager.getAddress())).to.equal(true);
  expect(await deployed.emissionController.annualRateBps()).to.equal(1_000n);
  const [accounts, registry] = [deployed.rewardAccounts, deployed.providerRegistry];
  expect(await deployed.rewardDistributor.accounts()).to.equal(await accounts.getAddress());
  expect(await deployed.rewardRootManager.providers()).to.equal(await registry.getAddress());
  expect(await registry.rewardAccounts()).to.equal(await accounts.getAddress());
  expect(await registry.treasury()).to.equal(await deployed.rewardTreasury.getAddress());
  expect(await accounts.hasRole(await accounts.CREDIT_ROLE(), await deployed.rewardDistributor.getAddress())).to.equal(true);
  expect(await accounts.hasRole(await accounts.FORFEIT_ROLE(), await registry.getAddress())).to.equal(true);
  expect(await deployed.rewardFunction.dailyReturnBps()).to.equal(100n);
}

describe("Stella Ignition EDR deployment", function () {
  this.timeout(180_000);

  let connection: any;
  let ethers: any;
  let signers: any[];
  let governance: any;
  const benchmarks: BenchmarkRow[] = [];

  before(async function () {
    connection = trackedConnection(await network.create());
    ethers = connection.ethers;
    signers = await ethers.getSigners();
    governance = await deployExternalGovernance(ethers, signers);
  });

  it("deploys the production graph without a faucet and hands every role to external governance", async function () {
    const deploymentID = "linkis-stella-no-faucet-test";
    const started = performance.now();
    const deployed: any = await connection.ignition.deploy(LinkisStella, {
      deploymentId: deploymentID,
      parameters: await parameters(signers, governance, false),
    });
    const elapsed = performance.now() - started;
    expect("faucet" in deployed).to.equal(false);
    await assertExternalGovernanceBinding(ethers, deployed, governance);
    await assertRoleHandoff(deployed, signers[0].address, await governance.timelock.getAddress(), await governance.emergency.getAddress());
    await assertFunding(deployed, signers[0].address, 0n);
    benchmarks.push({ profile: "no-faucet", module_id: LinkisStella.id, deployment_id: deploymentID, deployment_latency_ms: elapsed, returned_contracts: Object.keys(deployed).length });
  });

  it("deploys the explicit faucet graph with exact funding and the same external governance handoff", async function () {
    const deploymentID = "linkis-stella-opt-in-faucet-test";
    const started = performance.now();
    const deployed: any = await connection.ignition.deploy(LinkisStellaWithFaucet, {
      deploymentId: deploymentID,
      parameters: await parameters(signers, governance, true),
    });
    const elapsed = performance.now() - started;
    expect("faucet" in deployed).to.equal(true);
    expect(await deployed.faucet.enabled()).to.equal(true);
    expect(await deployed.faucet.maxClaim()).to.equal(10n ** 21n);
    expect(await deployed.faucet.token()).to.equal(await deployed.token.getAddress());
    await assertExternalGovernanceBinding(ethers, deployed, governance);
    await assertRoleHandoff(deployed, signers[0].address, await governance.timelock.getAddress(), await governance.emergency.getAddress());
    await assertFunding(deployed, signers[0].address, FAUCET_FUNDING);
    benchmarks.push({ profile: "opt-in-faucet", module_id: LinkisStellaWithFaucet.id, deployment_id: deploymentID, deployment_latency_ms: elapsed, returned_contracts: Object.keys(deployed).length });
  });

  after(function () {
    if (process.env.LINKIS_STELLA_MODULE_BENCHMARK !== "1") return;
    if (benchmarks.length !== 2 || benchmarks.some((row) => !Number.isFinite(row.deployment_latency_ms) || row.deployment_latency_ms <= 0)) {
      throw new Error("Stella Ignition benchmark did not execute both deployment graphs");
    }
    const elapsed = benchmarks.reduce((total, row) => total + row.deployment_latency_ms, 0);
    fs.mkdirSync(path.dirname(REPORT), { recursive: true });
    fs.writeFileSync(REPORT, `${JSON.stringify({
      schema: "linkis-stella-ignition-benchmark/v1",
      benchmark: "stella-ignition-edr-deployment",
      iterations: benchmarks.length,
      elapsed_ms: elapsed,
      ns_per_op: elapsed * 1_000_000 / benchmarks.length,
      deployments: benchmarks,
    }, null, 2)}\n`, { mode: 0o600 });
  });
});
