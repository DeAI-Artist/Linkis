import fs from "node:fs";
import path from "node:path";
import { performance } from "node:perf_hooks";
import { fileURLToPath } from "node:url";

import { expect } from "chai";
import fc from "fast-check";
import { network } from "hardhat";

import { trackedConnection } from "./branch-coverage.js";
import { quorumOf, sortedByAddress, stakeToken, stakeVaultWith, verifierOn } from "./stake-quorum.js";

const CYCLE = 4n * 365n * 86_400n;
const REPORT = fileURLToPath(new URL("../../reports/contracts/global-reward-cap.json", import.meta.url));

const cashoutTypes = {
  Cashout: [
    { name: "protocolVersion", type: "uint256" },
    { name: "sourceNetworkId", type: "uint256" },
    { name: "sourceL1Height", type: "uint256" },
    { name: "sourceAppHash", type: "bytes32" },
    { name: "cashoutId", type: "bytes32" },
    { name: "recipient", type: "address" },
    { name: "amount", type: "uint256" },
    { name: "nonce", type: "uint256" },
    { name: "destinationChainId", type: "uint256" },
    { name: "destinationContract", type: "address" },
    { name: "expiry", type: "uint256" },
  ],
};

async function proxy(ethers: any, name: string, args: any[], initializer = "initialize") {
  const implementation = await ethers.deployContract(name);
  const data = implementation.interface.encodeFunctionData(initializer, args);
  const deployed = await ethers.deployContract("LinkisERC1967Proxy", [await implementation.getAddress(), data]);
  return ethers.getContractAt(name, await deployed.getAddress());
}

function coordinatorWallets(ethers: any) {
  return Array.from({ length: 5 }, (_, index) => new ethers.Wallet(
    `0x${BigInt(9_001 + index).toString(16).padStart(64, "0")}`,
  ));
}

function sortedSignatures(wallets: any[], digest: string) {
  return wallets
    .map((wallet) => ({ address: wallet.address.toLowerCase(), signature: wallet.signingKey.sign(digest).serialized }))
    .sort((left, right) => left.address.localeCompare(right.address))
    .slice(0, 4)
    .map((record) => record.signature);
}

async function fixture(connection?: any) {
  connection ||= trackedConnection(await network.create());
  const { ethers, networkHelpers } = connection;
  const [admin, upgrader, pauser, remainder, batchRecipient, individualRecipient, submitter] = await ethers.getSigners();
  const wallets = sortedByAddress(coordinatorWallets(ethers));
  // One unit of stake each, in a token of its own: this fixture's reward token
  // has a thousand raw units so the halving dust stays visible, far too few to
  // stake. Five units put the threshold at floor(5*2/3)+1 = 4, the number the
  // registry used to hold as a constant.
  const stakeTok = await stakeToken(ethers, admin);
  const stakeVault = await stakeVaultWith(ethers, networkHelpers, admin, stakeTok,
    wallets.map((wallet: any) => ({ wallet, units: 1 })));
  expect(await stakeVault.totalBandwidth()).to.equal(5n);
  expect(quorumOf(5)).to.equal(4);
  const verifier = (await verifierOn(ethers, stakeVault, admin, upgrader, pauser)).proxy;

  // A supply of a thousand raw units makes rounding visible. Thirty-six years
  // on the schedule has released all of the treasury's 400, so the allowance
  // cannot grow between automined transactions.
  const supply = 1_000n;
  const cap = supply * 40n / 100n;
  const token = await ethers.deployContract("LinkisToken", [supply, admin.address, remainder.address]);
  const treasury = await proxy(ethers, "RewardTreasury", [
    admin.address, upgrader.address, pauser.address, admin.address, await token.getAddress(), cap,
  ]);
  await token.connect(admin).transfer(await treasury.getAddress(), cap);
  const now = BigInt(await networkHelpers.time.latest());
  const emission = await proxy(ethers, "EmissionController", [
    admin.address, upgrader.address, pauser.address, supply, now - 9n * CYCLE,
  ]);
  const accounts = await proxy(ethers, "RewardAccounts", [
    admin.address, upgrader.address, pauser.address, admin.address, await token.getAddress(),
  ]);
  const distributor = await proxy(ethers, "RewardDistributorV1", [
    admin.address,
    upgrader.address,
    pauser.address,
    admin.address,
    await treasury.getAddress(),
    await emission.getAddress(),
    await accounts.getAddress(),
  ]);
  const vault = await proxy(ethers, "RewardVault", [
    admin.address, upgrader.address, pauser.address, await token.getAddress(), await verifier.getAddress(),
  ]);
  await vault.connect(admin).configureRewardSource(await treasury.getAddress(), await emission.getAddress());

  await treasury.connect(admin).grantRole(await treasury.REWARD_ROOT_ROLE(), await distributor.getAddress());
  await treasury.connect(admin).grantRole(await treasury.REWARD_ROOT_ROLE(), await vault.getAddress());
  await emission.connect(admin).grantRole(await emission.REWARD_DISTRIBUTOR_ROLE(), await distributor.getAddress());
  await emission.connect(admin).grantRole(await emission.REWARD_DISTRIBUTOR_ROLE(), await vault.getAddress());
  await accounts.connect(admin).grantRole(await accounts.CREDIT_ROLE(), await distributor.getAddress());

  const chainId = (await ethers.provider.getNetwork()).chainId;
  const signCashout = async (nonce: bigint, amount: bigint) => {
    const value = {
      protocolVersion: 1n,
      sourceNetworkId: 666n,
      sourceL1Height: 100n + nonce,
      sourceAppHash: ethers.solidityPackedKeccak256(["uint256"], [nonce]),
      cashoutId: ethers.solidityPackedKeccak256(["string", "uint256"], ["global-cap-cashout", nonce]),
      recipient: individualRecipient.address,
      amount,
      nonce,
      destinationChainId: chainId,
      destinationContract: await vault.getAddress(),
      expiry: BigInt(await networkHelpers.time.latest()) + 86_400n,
    };
    const domain = { name: "Linkis RewardVault", version: "1", chainId, verifyingContract: await vault.getAddress() };
    const digest = ethers.TypedDataEncoder.hash(domain, cashoutTypes, value);
    return { value, signatures: sortedSignatures(wallets, digest) };
  };
  return {
    ethers, networkHelpers, admin, upgrader, pauser, remainder, batchRecipient, individualRecipient, submitter,
    token, treasury, emission, accounts, distributor, vault, cap, signCashout,
  };
}

describe("global batch plus individual reward cap", function () {
  // Branch instrumentation executes every cross-path property transaction
  // through traced marker contracts and is intentionally much slower than the
  // normal runner. Match the main property matrix's bounded allowance.
  this.timeout(600_000);

  const benchmarkRows: Array<{ path: string; gas: string; latency_ms: number }> = [];
  const arithmeticBenchmarkRows: Array<{ supply: string; operation: string; gas: string; latency_ms: number }> = [];

  it("fails closed before one-shot shared source wiring and rejects incompatible or repeated wiring", async function () {
    const f = await fixture();
    await expect(f.vault.connect(f.admin).configureRewardSource(await f.treasury.getAddress(), await f.emission.getAddress()))
      .to.be.revertedWith("reward source configured");

    const implementation = await f.ethers.deployContract("RewardVault");
    const data = implementation.interface.encodeFunctionData("initialize", [
      f.admin.address,
      f.admin.address,
      f.admin.address,
      await f.token.getAddress(),
      f.admin.address,
    ]);
    const proxyContract = await f.ethers.deployContract("LinkisERC1967Proxy", [await implementation.getAddress(), data]);
    const unconfigured = await f.ethers.getContractAt("RewardVault", await proxyContract.getAddress());
    const pending = {
      protocolVersion: 1n, sourceNetworkId: 666n, sourceL1Height: 1n,
      sourceAppHash: f.ethers.id("unconfigured-source"), cashoutId: f.ethers.id("unconfigured-cashout"),
      recipient: f.individualRecipient.address, amount: 1n, nonce: 1n,
      destinationChainId: (await f.ethers.provider.getNetwork()).chainId,
      destinationContract: await unconfigured.getAddress(),
      expiry: BigInt(await f.networkHelpers.time.latest()) + 3_600n,
    };
    await expect(unconfigured.execute(pending, ["0x", "0x", "0x", "0x"]))
      .to.be.revertedWith("reward source not configured");

    await expect(unconfigured.connect(f.admin).configureRewardSource(f.ethers.ZeroAddress, await f.emission.getAddress()))
      .to.be.revertedWith("zero address");
    await expect(unconfigured.connect(f.admin).configureRewardSource(await f.treasury.getAddress(), f.ethers.ZeroAddress))
      .to.be.revertedWith("zero address");

    const otherToken = await f.ethers.deployContract("LinkisToken", [1_000n, f.admin.address, f.remainder.address]);
    const wrongTokenTreasury = await proxy(f.ethers, "RewardTreasury", [
      f.admin.address, f.upgrader.address, f.pauser.address, f.admin.address, await otherToken.getAddress(), 400n,
    ]);
    await expect(unconfigured.connect(f.admin).configureRewardSource(await wrongTokenTreasury.getAddress(), await f.emission.getAddress()))
      .to.be.revertedWith("reward token mismatch");
    const wrongSupplyEmission = await proxy(f.ethers, "EmissionController", [
      f.admin.address, f.upgrader.address, f.pauser.address, 2_000n,
      BigInt(await f.networkHelpers.time.latest()) - CYCLE,
    ]);
    await expect(unconfigured.connect(f.admin).configureRewardSource(await f.treasury.getAddress(), await wrongSupplyEmission.getAddress()))
      .to.be.revertedWith("reward supply mismatch");
    const excessiveTreasury = await proxy(f.ethers, "RewardTreasury", [
      f.admin.address, f.upgrader.address, f.pauser.address, f.admin.address, await f.token.getAddress(), 401n,
    ]);
    await expect(unconfigured.connect(f.admin).configureRewardSource(await excessiveTreasury.getAddress(), await f.emission.getAddress()))
      .to.be.revertedWith("reward cap mismatch");
    const lesserTreasury = await proxy(f.ethers, "RewardTreasury", [
      f.admin.address, f.upgrader.address, f.pauser.address, f.admin.address, await f.token.getAddress(), 399n,
    ]);
    await expect(unconfigured.connect(f.admin).configureRewardSource(await lesserTreasury.getAddress(), await f.emission.getAddress()))
      .to.be.revertedWith("reward cap mismatch");

    const legacyBalance = 10n;
    await f.token.connect(f.remainder).transfer(await unconfigured.getAddress(), legacyBalance);
    await expect(unconfigured.connect(f.submitter).migrateRewardSource(
      await f.treasury.getAddress(), await f.emission.getAddress(), f.remainder.address,
    )).to.be.revert(f.ethers);
    const remainderBefore = await f.token.balanceOf(f.remainder.address);
    await expect(unconfigured.connect(f.admin).migrateRewardSource(
      await f.treasury.getAddress(), await f.emission.getAddress(), f.remainder.address,
    )).to.emit(unconfigured, "LegacyInventoryRecovered").withArgs(f.remainder.address, legacyBalance);
    expect(await unconfigured.treasury()).to.equal(await f.treasury.getAddress());
    expect(await unconfigured.emissionController()).to.equal(await f.emission.getAddress());
    expect(await f.token.balanceOf(await unconfigured.getAddress())).to.equal(0n);
    expect(await f.token.balanceOf(f.remainder.address)).to.equal(remainderBefore + legacyBalance);
    await expect(unconfigured.connect(f.admin).migrateRewardSource(
      await f.treasury.getAddress(), await f.emission.getAddress(), f.remainder.address,
    )).to.be.revert(f.ethers);
  });

  it("fails closed on every invalid batch reward source combination", async function () {
    const f = await fixture();
    const rejectDistributor = async (treasury: any, emission: any, accounts: any, reason: string) => {
      const implementation = await f.ethers.deployContract("RewardDistributorV1");
      const data = implementation.interface.encodeFunctionData("initialize", [
        f.admin.address, f.upgrader.address, f.pauser.address, f.admin.address,
        await treasury.getAddress(), await emission.getAddress(), await accounts.getAddress(),
      ]);
      await expect(f.ethers.deployContract("LinkisERC1967Proxy", [await implementation.getAddress(), data]))
        .to.be.revertedWith(reason);
    };

    const unconfiguredTreasury = await proxy(f.ethers, "RewardTreasury", [
      f.admin.address, f.upgrader.address, f.pauser.address, f.admin.address, 400n,
    ], "initializeBootstrap");
    await rejectDistributor(unconfiguredTreasury, f.emission, f.accounts, "reward token not configured");

    const otherToken = await f.ethers.deployContract("LinkisToken", [1_000n, f.admin.address, f.remainder.address]);
    const otherTreasury = await proxy(f.ethers, "RewardTreasury", [
      f.admin.address, f.upgrader.address, f.pauser.address, f.admin.address, await otherToken.getAddress(), 400n,
    ]);
    await rejectDistributor(otherTreasury, f.emission, f.accounts, "reward token mismatch");

    const wrongSupplyEmission = await proxy(f.ethers, "EmissionController", [
      f.admin.address, f.upgrader.address, f.pauser.address, 2_000n, 1n,
    ]);
    await rejectDistributor(f.treasury, wrongSupplyEmission, f.accounts, "reward supply mismatch");

    for (const cap of [399n, 401n]) {
      const mismatchedTreasury = await proxy(f.ethers, "RewardTreasury", [
        f.admin.address, f.upgrader.address, f.pauser.address, f.admin.address, await f.token.getAddress(), cap,
      ]);
      await rejectDistributor(mismatchedTreasury, f.emission, f.accounts, "reward cap mismatch");
    }
  });

  it("keeps floor-40-percent allocation and conservation over the complete uint256 supply domain", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, upgrader, pauser, remainder] = await ethers.getSigners();
    let maximumDistributor: any;
    for (const supply of [101n, ethers.MaxUint256]) {
      const rewardCap = supply * 40n / 100n;
      let started = performance.now();
      const token = await ethers.deployContract("LinkisToken", [supply, admin.address, remainder.address]);
      const tokenReceipt = await token.deploymentTransaction()!.wait();
      arithmeticBenchmarkRows.push({
        supply: supply.toString(), operation: "token-genesis", gas: tokenReceipt!.gasUsed.toString(), latency_ms: performance.now() - started,
      });
      expect(await token.totalSupply()).to.equal(supply);
      expect(await token.balanceOf(admin.address)).to.equal(rewardCap);
      expect(await token.balanceOf(remainder.address)).to.equal(supply - rewardCap);
      expect(await token.balanceOf(admin.address) + await token.balanceOf(remainder.address)).to.equal(supply);

      const implementation = await ethers.deployContract("EmissionController");
      const initialization = implementation.interface.encodeFunctionData("initialize", [
        admin.address, upgrader.address, pauser.address, supply, 1n,
      ]);
      started = performance.now();
      const emissionProxy = await ethers.deployContract("LinkisERC1967Proxy", [await implementation.getAddress(), initialization]);
      const proxyReceipt = await emissionProxy.deploymentTransaction()!.wait();
      arithmeticBenchmarkRows.push({
        supply: supply.toString(), operation: "emission-initialize", gas: proxyReceipt!.gasUsed.toString(), latency_ms: performance.now() - started,
      });
      const emission = await ethers.getContractAt("EmissionController", await emissionProxy.getAddress());
      expect(await emission.totalSupply()).to.equal(supply);
      expect(await emission.rewardCap()).to.equal(rewardCap);
      expect(await emission.maximumEmissionAt(await networkHelpers.time.latest())).to.be.lte(rewardCap);
      if (supply === ethers.MaxUint256) {
        const treasury = await proxy(ethers, "RewardTreasury", [
          admin.address, upgrader.address, pauser.address, admin.address, await token.getAddress(), rewardCap,
        ]);
        const accounts = await proxy(ethers, "RewardAccounts", [
          admin.address, upgrader.address, pauser.address, admin.address, await token.getAddress(),
        ]);
        const distributorImplementation = await ethers.deployContract("RewardDistributorV1");
        const distributorInitialization = distributorImplementation.interface.encodeFunctionData("initialize", [
          admin.address, upgrader.address, pauser.address, admin.address,
          await treasury.getAddress(), await emission.getAddress(), await accounts.getAddress(),
        ]);
        started = performance.now();
        const distributorProxy = await ethers.deployContract("LinkisERC1967Proxy", [
          await distributorImplementation.getAddress(), distributorInitialization,
        ]);
        const distributorReceipt = await distributorProxy.deploymentTransaction()!.wait();
        arithmeticBenchmarkRows.push({
          supply: supply.toString(), operation: "distributor-initialize", gas: distributorReceipt!.gasUsed.toString(), latency_ms: performance.now() - started,
        });
        maximumDistributor = await ethers.getContractAt("RewardDistributorV1", await distributorProxy.getAddress());
        expect(await maximumDistributor.treasury()).to.equal(await treasury.getAddress());
        expect(await maximumDistributor.emissionController()).to.equal(await emission.getAddress());
        expect(await maximumDistributor.accounts()).to.equal(await accounts.getAddress());
      }
    }
  });

  it("conserves one permanent allowance across alternating batch and individual releases", async function () {
    const f = await fixture();
    const allowance = await f.emission.maximumEmissionAt(await f.networkHelpers.time.latest());
    expect(allowance).to.equal(400n);

    // A deterministic irregular partition exercises both paths repeatedly and
    // reaches the exact permanent schedule allowance without assuming that
    // either path owns a separate pool.
    const parts = [1n, 2n, 3n, 5n, 8n, 13n, 21n, allowance - 53n];
    let released = 0n;
    let batchReleased = 0n;
    let individualReleased = 0n;
    for (let index = 0; index < parts.length; index++) {
      const amount = parts[index];
      const started = performance.now();
      let transaction: any;
      if (index % 2 === 0) {
        transaction = await f.distributor.connect(f.admin).distribute(
          index + 1, 1, [{ account: f.ethers.id("batch"), owner: f.batchRecipient.address, amount }], amount,
        );
        batchReleased += amount;
      } else {
        const cashout = await f.signCashout(BigInt(index + 1), amount);
        transaction = await f.vault.connect(f.submitter).execute(cashout.value, cashout.signatures);
        individualReleased += amount;
      }
      const receipt = await transaction.wait();
      released += amount;
      benchmarkRows.push({ path: index % 2 === 0 ? "batch" : "individual", gas: receipt!.gasUsed.toString(), latency_ms: performance.now() - started });
      expect(await f.emission.emitted()).to.equal(released);
      expect(await f.treasury.released()).to.equal(released);
      expect(released <= f.cap).to.equal(true);
    }
    expect(released).to.equal(allowance);
    expect(await f.token.balanceOf(await f.accounts.getAddress())).to.equal(batchReleased);
    expect(await f.token.balanceOf(f.individualRecipient.address)).to.equal(individualReleased);
    expect(await f.token.balanceOf(await f.vault.getAddress())).to.equal(0n);
    expect(await f.token.balanceOf(await f.treasury.getAddress())).to.equal(f.cap - allowance);

    const overCashout = await f.signCashout(100n, 1n);
    await expect(f.vault.connect(f.submitter).execute(overCashout.value, overCashout.signatures)).to.be.revertedWith("emission cap");
    expect(await f.vault.executed(overCashout.value.cashoutId)).to.equal(false);
    expect(await f.vault.nonceUsed(overCashout.value.nonce)).to.equal(false);
    await expect(f.distributor.connect(f.admin).distribute(100, 1, [{ account: f.ethers.id("batch"), owner: f.batchRecipient.address, amount: 1n }], 1n))
      .to.be.revertedWith("emission cap");
    expect(await f.emission.emitted()).to.equal(allowance);
    expect(await f.treasury.released()).to.equal(allowance);
  });

  it("matches a randomized shared-cap and conservation model across both release paths", async function () {
    const connection = trackedConnection(await network.create());
    const deploy = () => fixture(connection);
    await fc.assert(fc.asyncProperty(
      fc.array(fc.record({
        amount: fc.integer({ min: 1, max: 100 }),
        individual: fc.boolean(),
      }), { minLength: 1, maxLength: 10 }),
      async (actions) => {
        const f = await connection.networkHelpers.loadFixture(deploy);
        const allowance = await f.emission.maximumEmissionAt(await f.networkHelpers.time.latest());
        let modelReleased = 0n;
        let batchReleased = 0n;
        let individualReleased = 0n;
        for (let index = 0; index < actions.length; index++) {
          const action = actions[index];
          const amount = BigInt(action.amount);
          const beforeEmission = await f.emission.emitted();
          const beforeTreasury = await f.treasury.released();
          let operation: Promise<any>;
          if (action.individual) {
            const cashout = await f.signCashout(BigInt(index + 1), amount);
            operation = f.vault.connect(f.submitter).execute(cashout.value, cashout.signatures);
          } else {
            operation = f.distributor.connect(f.admin).distribute(
              index + 1, 1, [{ account: f.ethers.id("batch"), owner: f.batchRecipient.address, amount }], amount,
            );
          }
          if (modelReleased + amount > allowance) {
            await expect(operation).to.be.revertedWith("emission cap");
            expect(await f.emission.emitted()).to.equal(beforeEmission);
            expect(await f.treasury.released()).to.equal(beforeTreasury);
          } else {
            await operation;
            modelReleased += amount;
            if (action.individual) individualReleased += amount;
            else batchReleased += amount;
          }
          expect(await f.emission.emitted()).to.equal(modelReleased);
          expect(await f.treasury.released()).to.equal(modelReleased);
          expect(modelReleased <= f.cap).to.equal(true);
        }
        expect(await f.token.balanceOf(await f.treasury.getAddress())).to.equal(f.cap - modelReleased);
        expect(await f.token.balanceOf(await f.accounts.getAddress())).to.equal(batchReleased);
        expect(await f.token.balanceOf(f.individualRecipient.address)).to.equal(individualReleased);
        expect(await f.token.balanceOf(await f.vault.getAddress())).to.equal(0n);
      },
    ), { numRuns: 16, seed: 0x40cafe });
  });

  after(function () {
    if (process.env.LINKIS_GLOBAL_REWARD_CAP_BENCHMARK !== "1") return;
    if (benchmarkRows.length !== 8 || benchmarkRows.some((row) => !Number.isFinite(row.latency_ms) || row.latency_ms <= 0)) {
      throw new Error("global reward cap benchmark did not execute both release paths");
    }
    if (arithmeticBenchmarkRows.length !== 5 || arithmeticBenchmarkRows.some((row) => !Number.isFinite(row.latency_ms) || row.latency_ms <= 0)) {
      throw new Error("global reward cap benchmark did not execute uint256 arithmetic boundaries");
    }
    fs.mkdirSync(path.dirname(REPORT), { recursive: true });
    fs.writeFileSync(REPORT, `${JSON.stringify({
      schema: "linkis-global-reward-cap-benchmark/v1",
      benchmark: "shared-batch-individual-emission-cap",
      operations: benchmarkRows.length,
      gas_total: benchmarkRows.reduce((sum, row) => sum + BigInt(row.gas), 0n).toString(),
      rows: benchmarkRows,
      arithmetic_boundaries: arithmeticBenchmarkRows,
    }, null, 2)}\n`, { mode: 0o600 });
  });
});
