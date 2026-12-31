import { expect } from "chai";
import fc from "fast-check";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { network } from "hardhat";
import { CHAT, PROVIDER, rewardStack } from "./reward-stack.js";
import { trackedConnection } from "./branch-coverage.js";
import { addStake, quorumOf, sortedByAddress, stakeToken, stakeVaultWith, verifierOn } from "./stake-quorum.js";

const SEED = 0x1a2b3c4d;
const TOKEN_RUNS = 32;
const EMISSION_VIEW_RUNS = 128;
const EMISSION_STATE_RUNS = 24;
const STAKE_RUNS = 24;
const CASHOUT_RUNS = 24;
const MERKLE_RUNS = 24;
const VESTING_RUNS = 32;
const UNAUTHORIZED_UPGRADE_RUNS = 8;
const TREASURY_RUNS = 24;
const ETHER = 10n ** 18n;
const CYCLE = 4n * 365n * 86_400n;
const VESTING_DURATION = 30n * 86_400n;

const UUPS_PROPERTY_MATRIX = [
  ["AddressRegistry", "AddressRegistryV2"],
  ["ActionGateway", "ActionGatewayV2"],
  ["AttestationVerifier", "AttestationVerifierV2"],
  ["BandwidthManager", "BandwidthManagerV2"],
  ["BandwidthToken", "BandwidthTokenV2"],
  ["CoordinatorRegistry", "CoordinatorRegistryV2"],
  ["EmissionController", "EmissionControllerV2"],
  ["ProviderRegistry", "ProviderRegistryV2"],
  ["RewardAccounts", "RewardAccountsV2"],
  ["RewardDistributorV1", "RewardDistributorV1V2"],
  ["RewardEscrow", "RewardEscrowV2"],
  ["RewardRootManager", "RewardRootManagerV2"],
  ["RewardTreasury", "RewardTreasuryV2"],
  ["RewardVault", "RewardVaultV2"],
  ["ServiceRegistry", "ServiceRegistryV2"],
  ["StakeVault", "StakeVaultV2"],
  ["TestFaucet", "TestFaucetV2"],
  ["TextGenerationPolicy", "TextGenerationPolicyV2"],
  ["VestingEscrow", "VestingEscrowV2"],
] as const;

const EXPECTED_PROPERTY_RUNS = {
  token_total_supply: TOKEN_RUNS,
  emission_model_and_cap: EMISSION_VIEW_RUNS + EMISSION_STATE_RUNS,
  stake_bandwidth_conservation: STAKE_RUNS,
  cashout_threshold_nonce_replay: CASHOUT_RUNS,
  merkle_claim_replay: MERKLE_RUNS,
  vesting_conservation: VESTING_RUNS,
  unauthorized_upgrade_matrix: UNAUTHORIZED_UPGRADE_RUNS * UUPS_PROPERTY_MATRIX.length,
  treasury_release_cap: TREASURY_RUNS,
} as const;
type PropertyName = keyof typeof EXPECTED_PROPERTY_RUNS;
const completedRuns = Object.fromEntries(
  Object.keys(EXPECTED_PROPERTY_RUNS).map((property) => [property, 0]),
) as Record<PropertyName, number>;

function recordCompleted(property: PropertyName, amount = 1) {
  const next = completedRuns[property] + amount;
  if (!Number.isSafeInteger(amount) || amount <= 0 || !Number.isSafeInteger(next)) throw new Error(`invalid completed run count for ${property}`);
  completedRuns[property] = next;
}

async function proxy(ethers: any, name: string, args: any[], initializer = "initialize") {
  const implementation = await ethers.deployContract(name);
  const data = implementation.interface.encodeFunctionData(initializer, args);
  const raw = await ethers.deployContract("LinkisERC1967Proxy", [await implementation.getAddress(), data]);
  return ethers.getContractAt(name, await raw.getAddress());
}

function fixedWallets(ethers: any) {
  return Array.from({ length: 5 }, (_, index) => {
    const key = `0x${BigInt(index + 1).toString(16).padStart(64, "0")}`;
    return new ethers.Wallet(key);
  });
}

function sortedSignatures(wallets: any[], digest: string) {
  return wallets
    .map((wallet) => ({ address: wallet.address.toLowerCase(), signature: wallet.signingKey.sign(digest).serialized }))
    .sort((left, right) => left.address.localeCompare(right.address));
}

/// 10% a year of what is outside the treasury, 60% of the supply at first.
function emissionModel(supply: bigint, genesis: bigint, timestamp: bigint) {
  if (timestamp <= genesis) return 0n;
  const rewardCap = supply * 40n / 100n;
  const year = 365n * 86_400n;
  let elapsed = timestamp - genesis;
  let released = 0n;
  for (; elapsed >= year && released < rewardCap; elapsed -= year) {
    released += (supply - rewardCap + released) / 10n;
  }
  if (elapsed < year) released += (supply - rewardCap + released) * elapsed / (10n * year);
  return released > rewardCap ? rewardCap : released;
}

function productionUpgradeableContracts() {
  const sourceDirectory = new URL("../contracts/", import.meta.url);
  const declarations = new Map<string, { abstract: boolean; bases: string[] }>();
  for (const file of fs.readdirSync(sourceDirectory).filter((name) => name.endsWith(".sol") && name !== "TestSupport.sol")) {
    const source = fs.readFileSync(new URL(file, sourceDirectory), "utf8");
    for (const match of source.matchAll(/\b(?:(abstract)\s+)?contract\s+(\w+)(?:\s+is\s+([^\{]+))?\s*\{/g)) {
      declarations.set(match[2], {
        abstract: match[1] === "abstract",
        bases: (match[3] ?? "").split(",").map((base) => base.trim().split(/[\s(]/)[0]).filter(Boolean),
      });
    }
  }
  const memo = new Map<string, boolean>();
  function isUpgradeable(name: string, visiting = new Set<string>()): boolean {
    if (name === "LinkisUpgradeable") return true;
    if (memo.has(name)) return memo.get(name)!;
    if (visiting.has(name)) throw new Error(`inheritance cycle while scanning ${name}`);
    visiting.add(name);
    const result = (declarations.get(name)?.bases ?? []).some((base) => isUpgradeable(base, visiting));
    visiting.delete(name);
    memo.set(name, result);
    return result;
  }
  return [...declarations]
    .filter(([name, declaration]) => name !== "LinkisUpgradeable" && !declaration.abstract && isUpgradeable(name))
    .map(([name]) => name)
    .sort();
}

describe("contract invariant fuzz properties", function () {
  this.timeout(600_000);

  it("preserves fixed LINKIS supply through arbitrary transfer sequences", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const signers = await ethers.getSigners();
    const supply = 1_000_000_000n * ETHER;

    async function tokenFixture() {
      const holders = signers.slice(0, 3);
      const token = await ethers.deployContract("LinkisToken", [supply, holders[0].address, holders[1].address]);
      return { holders, token };
    }

    const operation = fc.record({
      from: fc.integer({ min: 0, max: 2 }),
      to: fc.integer({ min: 0, max: 2 }),
      portionBPS: fc.integer({ min: 0, max: 10_000 }),
    });
    await fc.assert(
      fc.asyncProperty(fc.array(operation, { minLength: 1, maxLength: 12 }), async (operations) => {
        const { holders, token } = await networkHelpers.loadFixture(tokenFixture);
        expect(token.interface.hasFunction("mint")).to.equal(false);
        for (const operationValue of operations) {
          const sender = holders[operationValue.from];
          const recipient = holders[operationValue.to];
          const balance = await token.balanceOf(sender.address);
          const amount = balance * BigInt(operationValue.portionBPS) / 10_000n;
          await token.connect(sender).transfer(recipient.address, amount);
          const conserved = await Promise.all(holders.map((holder) => token.balanceOf(holder.address)));
          expect(await token.totalSupply()).to.equal(supply);
          expect(conserved.reduce((total, value) => total + value, 0n)).to.equal(supply);
        }
		recordCompleted("token_total_supply");
      }),
      { numRuns: TOKEN_RUNS, seed: SEED },
    );
  });

  it("matches the yearly model monotonically and never exceeds the 40 percent emission cap", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, upgrader, pauser] = await ethers.getSigners();
    const supply = 1_000_000_000n * ETHER;
    const genesis = BigInt(await networkHelpers.time.latest());
    const emission = await proxy(ethers, "EmissionController", [admin.address, upgrader.address, pauser.address, supply, genesis]);
    const maximumOffset = 200n * 365n * 86_400n;

    await fc.assert(
      fc.asyncProperty(
        fc.bigInt({ min: 0n, max: maximumOffset }),
        fc.bigInt({ min: 0n, max: maximumOffset }),
        async (firstOffset, secondOffset) => {
          const low = firstOffset < secondOffset ? firstOffset : secondOffset;
          const high = firstOffset < secondOffset ? secondOffset : firstOffset;
          const lowActual = await emission.maximumEmissionAt(genesis + low);
          const highActual = await emission.maximumEmissionAt(genesis + high);
          expect(lowActual).to.equal(emissionModel(supply, genesis, genesis + low));
          expect(highActual).to.equal(emissionModel(supply, genesis, genesis + high));
          expect(lowActual).to.be.lte(highActual);
          expect(highActual).to.be.lte(supply * 40n / 100n);
		  recordCompleted("emission_model_and_cap");
        },
      ),
      { numRuns: EMISSION_VIEW_RUNS, seed: SEED + 1 },
    );

    async function emissionFixture() {
      const currentGenesis = BigInt(await networkHelpers.time.latest());
      const controller = await proxy(ethers, "EmissionController", [admin.address, upgrader.address, pauser.address, supply, currentGenesis]);
      return { controller, currentGenesis };
    }
    await fc.assert(
      fc.asyncProperty(
        fc.integer({ min: 1, max: 32 * 365 * 86_400 }),
        fc.array(fc.integer({ min: 1, max: 255 }), { minLength: 1, maxLength: 8 }),
        async (advanceSeconds, portions) => {
          const { controller } = await networkHelpers.loadFixture(emissionFixture);
          await networkHelpers.time.increase(advanceSeconds);
          for (const portion of portions) {
            const maximum = BigInt(await controller.maximumEmissionAt(await networkHelpers.time.latest()));
            const emitted = BigInt(await controller.emitted());
            const available = maximum - emitted;
            if (available === 0n) continue;
            let amount = available * BigInt(portion) / 256n;
            if (amount === 0n) amount = 1n;
            await controller.recordEmission(amount);
            expect(await controller.emitted()).to.be.lte(await controller.maximumEmissionAt(await networkHelpers.time.latest()));
            expect(await controller.emitted()).to.be.lte(await controller.rewardCap());
          }
          await expect(controller.recordEmission((await controller.rewardCap()) + 1n)).to.be.revert(ethers);
		  recordCompleted("emission_model_and_cap");
        },
      ),
      { numRuns: EMISSION_STATE_RUNS, seed: SEED + 2 },
    );
  });

  it("conserves stake, LINKIS and available plus reserved bandwidth across arbitrary sequences", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, upgrader, pauser, observer, user] = await ethers.getSigners();
    const supply = 1_000_000_000n * ETHER;

    async function stakeFixture() {
      const token = await ethers.deployContract("LinkisToken", [supply, admin.address, user.address]);
      const vault = await proxy(ethers, "StakeVault", [admin.address, upgrader.address, pauser.address, observer.address, await token.getAddress()]);
      await token.connect(user).approve(await vault.getAddress(), ethers.MaxUint256);
      return { token, vault };
    }

    const deposit = fc.record({
      units: fc.integer({ min: 0, max: 1_000 }),
      dustWei: fc.bigInt({ min: 1n, max: 10n * ETHER - 1n }),
      extraLockSeconds: fc.integer({ min: 0, max: 30 * 86_400 }),
    });
    await fc.assert(
      fc.asyncProperty(
        fc.array(deposit, { minLength: 1, maxLength: 6 }),
        fc.integer({ min: 0, max: 10_000 }),
        fc.integer({ min: 0, max: 10_000 }),
        fc.integer({ min: 0, max: 10_000 }),
        async (deposits, reserveBPS, releaseBPS, unstakeBPS) => {
          const { token, vault } = await networkHelpers.loadFixture(stakeFixture);
          let modelStake = 0n;
          for (const [index, value] of deposits.entries()) {
            const generated = BigInt(value.units) * 10n * ETHER + value.dustWei;
            const amount = index === 0 && generated < 10n * ETHER ? generated + 10n * ETHER : generated;
            await vault.connect(user).stake(amount, 7 * 86_400 + value.extraLockSeconds);
            modelStake += amount;
            expect(await vault.staked(user.address)).to.equal(modelStake);
            expect(await token.balanceOf(await vault.getAddress())).to.equal(modelStake);
            expect(await vault.bandwidthOf(user.address)).to.equal(modelStake / (10n * ETHER));
          }

          const bandwidth = modelStake / (10n * ETHER);
          let reserved = bandwidth * BigInt(reserveBPS) / 10_000n;
          if (reserveBPS !== 0 && reserved === 0n) reserved = 1n;
          if (reserved > 0n) await vault.connect(observer).reserve(user.address, reserved);
          let released = reserved * BigInt(releaseBPS) / 10_000n;
          if (released > 0n) await vault.connect(observer).release(user.address, released);
          reserved -= released;
          expect((await vault.availableBandwidth(user.address)) + (await vault.reservedBandwidth(user.address))).to.equal(await vault.bandwidthOf(user.address));

          await networkHelpers.time.increaseTo(Number(await vault.unlockAt(user.address)) + 1);
          const minimumStake = reserved * 10n * ETHER;
          const removable = modelStake - minimumStake;
          const partial = removable * BigInt(unstakeBPS) / 10_000n;
          // Unstaked tokens stay in the vault, unbonding, until withdrawn.
          let modelUnbonding = 0n;
          if (partial > 0n) {
            await vault.connect(user).unstake(partial);
            modelStake -= partial;
            modelUnbonding += partial;
          }
          expect(await vault.staked(user.address)).to.equal(modelStake);
          expect(await vault.unbonding(user.address)).to.equal(modelUnbonding);
          expect(await token.balanceOf(await vault.getAddress())).to.equal(modelStake + modelUnbonding);
          expect((await vault.availableBandwidth(user.address)) + (await vault.reservedBandwidth(user.address))).to.equal(modelStake / (10n * ETHER));
          if (reserved > 0n) await vault.connect(observer).release(user.address, reserved);
          if (modelStake > 0n) await vault.connect(user).unstake(modelStake);
          modelUnbonding += modelStake;
          expect(await vault.staked(user.address)).to.equal(0n);
          expect(await vault.unbonding(user.address)).to.equal(modelUnbonding);
          expect(await token.balanceOf(await vault.getAddress())).to.equal(modelUnbonding);
          if (modelUnbonding > 0n) {
            await networkHelpers.time.increaseTo(Number(await vault.withdrawableAt(user.address)));
            await vault.connect(user).withdraw();
          }
          expect(await vault.unbonding(user.address)).to.equal(0n);
          expect(await token.balanceOf(await vault.getAddress())).to.equal(0n);
          expect((await token.balanceOf(admin.address)) + (await token.balanceOf(user.address))).to.equal(supply);
          expect(await token.totalSupply()).to.equal(supply);
		  recordCompleted("stake_bandwidth_conservation");
        },
      ),
      { numRuns: STAKE_RUNS, seed: SEED + 3 },
    );
  });

  it("enforces cashout threshold, signer ordering, active membership, nonce and cashout replay for arbitrary messages", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, upgrader, pauser, recipient] = await ethers.getSigners();
    const wallets = fixedWallets(ethers);
    const cashoutTypes = {
      Cashout: [
        { name: "protocolVersion", type: "uint256" }, { name: "sourceNetworkId", type: "uint256" },
        { name: "sourceL1Height", type: "uint256" }, { name: "sourceAppHash", type: "bytes32" },
        { name: "cashoutId", type: "bytes32" }, { name: "recipient", type: "address" },
        { name: "amount", type: "uint256" }, { name: "nonce", type: "uint256" },
        { name: "destinationChainId", type: "uint256" }, { name: "destinationContract", type: "address" },
        { name: "expiry", type: "uint256" },
      ],
    };

    async function cashoutFixture() {
      // One unit of stake each: five units, threshold floor(5*2/3)+1 = 4, in a
      // token of its own because the reward supply below is fully allocated.
      const stakeTok = await stakeToken(ethers, admin);
      const stakeVault = await stakeVaultWith(ethers, networkHelpers, admin, stakeTok, wallets.map((wallet: any) => ({ wallet, units: 1 })));
      const verifier = (await verifierOn(ethers, stakeVault, admin, upgrader, pauser)).proxy;
      const token = await ethers.deployContract("LinkisToken", [1_000n * ETHER, admin.address, recipient.address]);
      const treasury = await proxy(ethers, "RewardTreasury", [admin.address, upgrader.address, pauser.address, admin.address, await token.getAddress(), 400n * ETHER]);
      const emission = await proxy(ethers, "EmissionController", [
        admin.address, upgrader.address, pauser.address, 1_000n * ETHER,
        BigInt(await networkHelpers.time.latest()) - CYCLE,
      ]);
      const vault = await proxy(ethers, "RewardVault", [admin.address, upgrader.address, pauser.address, await token.getAddress(), await verifier.getAddress()]);
      await vault.connect(admin).configureRewardSource(await treasury.getAddress(), await emission.getAddress());
      await treasury.connect(admin).grantRole(await treasury.REWARD_ROOT_ROLE(), await vault.getAddress());
      await emission.connect(admin).grantRole(await emission.REWARD_DISTRIBUTOR_ROLE(), await vault.getAddress());
      await token.connect(admin).transfer(await treasury.getAddress(), 400n * ETHER);
      const chainId = (await ethers.provider.getNetwork()).chainId;
      const domain = { name: "Linkis RewardVault", version: "1", chainId, verifyingContract: await vault.getAddress() };
      return { chainId, domain, emission, stakeTok, stakeVault, token, treasury, vault };
    }

    await fc.assert(
      fc.asyncProperty(
        fc.bigInt({ min: 1n, max: 50n * ETHER }),
        fc.bigInt({ min: 1n, max: 2n ** 64n - 1n }),
        fc.uint8Array({ minLength: 32, maxLength: 32 }),
        fc.shuffledSubarray([0, 1, 2, 3, 4], { minLength: 4, maxLength: 5 }),
        async (amount, nonce, salt, selectedIndexes) => {
          const { chainId, domain, emission, stakeTok, stakeVault, token, treasury, vault } = await networkHelpers.loadFixture(cashoutFixture);
          const saltHex = ethers.hexlify(salt);
          const expiry = BigInt(await networkHelpers.time.latest()) + 3_600n;
          const cashout = {
            protocolVersion: 1n, sourceNetworkId: 666n, sourceL1Height: 10n,
            sourceAppHash: ethers.keccak256(saltHex),
            cashoutId: ethers.solidityPackedKeccak256(["bytes32", "uint256", "uint256"], [ethers.keccak256(saltHex), nonce, amount]),
            recipient: recipient.address, amount, nonce, destinationChainId: chainId,
            destinationContract: await vault.getAddress(), expiry,
          };
          const digest = ethers.TypedDataEncoder.hash(domain, cashoutTypes, cashout);
          const selected = selectedIndexes.map((index) => wallets[index]);
          const validRecords = sortedSignatures(selected, digest);
          const valid = validRecords.map((record) => record.signature);
          await expect(vault.execute(cashout, valid.slice(0, 3))).to.be.revert(ethers);
          await expect(vault.execute(cashout, [valid[0], valid[0], valid[2], valid[3]])).to.be.revert(ethers);

          const permutedRecords = selected.map((wallet) => ({ address: wallet.address.toLowerCase(), signature: wallet.signingKey.sign(digest).serialized }));
          const strictlySorted = permutedRecords.every((record, index) => index === 0 || permutedRecords[index - 1].address < record.address);
          if (!strictlySorted) await expect(vault.execute(cashout, permutedRecords.map((record) => record.signature))).to.be.revert(ethers);

          // What a revoked coordinator is now: an account holding no stake.
          // Substituting one for a real holder loses the weight its signature
          // was carrying, and there is no list to put it back on.
          const stranger = new ethers.Wallet(`0x${(900n + (nonce % 90n)).toString(16).padStart(64, "0")}`);
          expect(await stakeVault.bandwidthOf(stranger.address)).to.equal(0n);
          const padded = sortedByAddress([...selected.filter((wallet: any) => wallet.address.toLowerCase() !== validRecords[0].address.toLowerCase()), stranger]);
          await expect(vault.execute(cashout, padded.map((wallet: any) => wallet.signingKey.sign(digest).serialized))).to.be.revert(ethers);

          const recipientBefore = await token.balanceOf(recipient.address);
          const treasuryBefore = await token.balanceOf(await treasury.getAddress());
          await vault.execute(cashout, valid);
          expect(await token.balanceOf(recipient.address)).to.equal(recipientBefore + amount);
          expect(await token.balanceOf(await treasury.getAddress())).to.equal(treasuryBefore - amount);
          expect(await token.balanceOf(await vault.getAddress())).to.equal(0n);
          expect(await emission.emitted()).to.equal(amount);
          expect(await treasury.released()).to.equal(amount);
          expect(await vault.executed(cashout.cashoutId)).to.equal(true);
          expect(await vault.nonceUsed(nonce)).to.equal(true);
          await expect(vault.execute(cashout, valid)).to.be.revert(ethers);

          const nonceReplay = { ...cashout, cashoutId: ethers.id(`different-cashout-${saltHex}`) };
          const nonceReplayDigest = ethers.TypedDataEncoder.hash(domain, cashoutTypes, nonceReplay);
          await expect(vault.execute(nonceReplay, sortedSignatures(wallets.slice(0, 4), nonceReplayDigest).map((record) => record.signature))).to.be.revert(ethers);
          const cashoutReplay = { ...cashout, nonce: nonce + 1n };
          const cashoutReplayDigest = ethers.TypedDataEncoder.hash(domain, cashoutTypes, cashoutReplay);
          await expect(vault.execute(cashoutReplay, sortedSignatures(wallets.slice(0, 4), cashoutReplayDigest).map((record) => record.signature))).to.be.revert(ethers);

          // The threshold is a share of the stake, not a count. Twenty fresh
          // units behind a newcomer leave the five holders with five of
          // twenty-five, so the very signature set that just executed a
          // cashout authorises nothing -- and the newcomer alone, holding
          // twenty of twenty-five, authorises on its own. Neither the vault
          // nor the verifier was touched to move the bar.
          const newcomer = new ethers.Wallet(`0x${(1_000n + (nonce % 90n)).toString(16).padStart(64, "0")}`);
          await addStake(ethers, networkHelpers, admin, stakeTok, stakeVault, [{ wallet: newcomer, units: 20 }]);
          expect(await stakeVault.totalBandwidth()).to.equal(25n);
          expect(quorumOf(25)).to.equal(17);
          const diluted = { ...cashout, cashoutId: ethers.id(`diluted-${saltHex}`), nonce: nonce + 2n };
          const dilutedDigest = ethers.TypedDataEncoder.hash(domain, cashoutTypes, diluted);
          await expect(vault.execute(diluted, sortedSignatures(wallets, dilutedDigest).map((record) => record.signature))).to.be.revert(ethers);
          await expect(vault.execute(diluted, [newcomer.signingKey.sign(dilutedDigest).serialized])).to.emit(vault, "CashoutExecuted");
		  recordCompleted("cashout_threshold_nonce_replay");
        },
      ),
      { numRuns: CASHOUT_RUNS, seed: SEED + 4 },
    );
  });

  it("settles arbitrary leaves once, each into its own account, and rejects a mutated one", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const recipients = (await ethers.getSigners()).slice(5, 9);
    const fixture = async () => {
      const f = await rewardStack(connection);
      const accounts: string[] = [];
      for (const [index, recipient] of recipients.entries()) accounts.push(await f.join(`provider-${index}`, recipient, 17_000_000n));
      return { ...f, providerAccounts: accounts };
    };

    await fc.assert(
      fc.asyncProperty(
        fc.tuple(...Array.from({ length: 4 }, () => fc.bigInt({ min: 1n, max: 10_000_000n }))),
        fc.integer({ min: 0, max: 3 }),
        async (credits, targetIndex) => {
          const f = await networkHelpers.loadFixture(fixture);
          const entries = credits.map((credit, index) => [
            PROVIDER, recipients[index].address, f.providerFacts(`provider-${index}`, { [CHAT]: credit }),
          ] as [number, string, string]);
          const total = credits.reduce((sum, credit) => sum + credit, 0n);
          const totals = f.totalsOf({ [CHAT]: total }), claims = f.claimsOf(entries);
          const attestation = await f.attest(1, await f.roots.rootOf(1, claims), totals);
          const mutated = claims.map((claim, index) => index === targetIndex ? { ...claim, facts: f.providerFacts(`provider-${index}`, { [CHAT]: credits[index] + 1n }) } : claim);
          await expect(f.roots.publish(attestation, f.sign(attestation), totals, mutated)).to.be.revertedWith("wrong claims");
          const treasuryBefore = await f.token.balanceOf(await f.treasury.getAddress());
          await f.roots.publish(attestation, f.sign(attestation), totals, claims);
          const budget = BigInt(await f.emission.maximumEmissionAt(attestation.epochEnd)) - BigInt(await f.emission.maximumEmissionAt(attestation.epochStart));
          let paid = 0n;
          for (const [index, credit] of credits.entries()) {
            const got = await f.heldBy(f.providerAccounts[index]);
            expect(got).to.equal(budget / total * credit * 98n / 100n);
            paid += got;
          }
          expect(paid <= budget).to.equal(true);
          expect(await f.token.balanceOf(await f.treasury.getAddress())).to.equal(treasuryBefore - paid);
          expect(await f.token.balanceOf(await f.accounts.getAddress())).to.equal(paid);
          await expect(f.roots.publish(attestation, f.sign(attestation), totals, claims)).to.be.revertedWith("root replay");
          recordCompleted("merkle_claim_replay");
        },
      ),
      { numRuns: MERKLE_RUNS, seed: SEED + 5 },
    );
  });

  it("keeps vested plus unvested equal to every valid allocation at arbitrary time points", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, upgrader, pauser, rootManager, beneficiary] = await ethers.getSigners();

    async function vestingFixture() {
      const token = await ethers.deployContract("LinkisToken", [1_000_000_000n * ETHER, admin.address, beneficiary.address]);
      const escrow = await proxy(ethers, "VestingEscrow", [
        admin.address,
        upgrader.address,
        pauser.address,
        rootManager.address,
        await token.getAddress(),
      ]);
      return { escrow };
    }

    const timestampOffset = fc.oneof(
      fc.constant(-VESTING_DURATION),
      fc.bigInt({ min: -VESTING_DURATION + 1n, max: -1n }),
      fc.constant(0n),
      fc.bigInt({ min: 1n, max: VESTING_DURATION - 1n }),
      fc.constant(VESTING_DURATION),
      fc.bigInt({ min: VESTING_DURATION + 1n, max: 2n * VESTING_DURATION }),
    );
    await fc.assert(
      fc.asyncProperty(
        fc.bigInt({ min: 1n, max: 2n ** 128n - 1n }),
        timestampOffset,
        fc.uint8Array({ minLength: 32, maxLength: 32 }),
        async (allocation, offset, salt) => {
          const { escrow } = await networkHelpers.loadFixture(vestingFixture);
          const id = ethers.keccak256(ethers.hexlify(salt));
          await escrow.connect(rootManager).create(id, beneficiary.address, allocation);
          const schedule = await escrow.schedules(id);
          const timestamp = BigInt(schedule.start) + offset;
          const actualVested = BigInt(await escrow.vested(id, timestamp));
          const expectedVested = offset <= 0n
            ? 0n
            : offset >= VESTING_DURATION
              ? allocation
              : allocation * offset / VESTING_DURATION;
          const actualUnvested = BigInt(schedule.amount) - actualVested;
          expect(actualVested).to.equal(expectedVested);
          expect(actualVested).to.be.lte(allocation);
          expect(actualUnvested).to.be.gte(0n);
          expect(actualVested + actualUnvested).to.equal(allocation);
		  recordCompleted("vesting_conservation");
        },
      ),
      { numRuns: VESTING_RUNS, seed: SEED + 6 },
    );
  });

  it("rejects arbitrary unauthorized upgrade callers across the complete production UUPS matrix", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const signers = await ethers.getSigners();
    const [admin, upgrader, pauser, dependency] = signers;
    const coordinators = signers.slice(4, 9).map((signer: any) => signer.address);
    expect(UUPS_PROPERTY_MATRIX.map(([name]) => name).sort()).to.deep.equal(productionUpgradeableContracts());

    async function upgradeFixture() {
      const genesis = await networkHelpers.time.latest();
      const rewardSupply = 1_000_000_000n * ETHER;
      const rewardCap = rewardSupply * 40n / 100n;
      const rewardToken = await ethers.deployContract("LinkisToken", [rewardSupply, dependency.address, admin.address]);
      const rewardTreasury = await proxy(ethers, "RewardTreasury", [
        admin.address, upgrader.address, pauser.address, dependency.address,
        await rewardToken.getAddress(), rewardCap,
      ]);
      const rewardEmission = await proxy(ethers, "EmissionController", [
        admin.address, upgrader.address, pauser.address, rewardSupply, genesis,
      ]);
      const rewardAccounts = await proxy(ethers, "RewardAccounts", [
        admin.address, upgrader.address, pauser.address, dependency.address, await rewardToken.getAddress(),
      ]);
      const initializerArguments: Record<string, any[]> = {
        AddressRegistry: [admin.address, upgrader.address, pauser.address],
        ActionGateway: [admin.address, upgrader.address, pauser.address, dependency.address],
        AttestationVerifier: [admin.address, upgrader.address, pauser.address, dependency.address],
        BandwidthManager: [admin.address, upgrader.address, pauser.address, dependency.address, dependency.address],
        BandwidthToken: [admin.address, upgrader.address, pauser.address, dependency.address, await rewardToken.getAddress()],
        CoordinatorRegistry: [admin.address, upgrader.address, pauser.address, coordinators],
        EmissionController: [admin.address, upgrader.address, pauser.address, 1_000_000_000n * ETHER, genesis],
        ProviderRegistry: [admin.address, upgrader.address, pauser.address, dependency.address],
        RewardAccounts: [admin.address, upgrader.address, pauser.address, dependency.address, await rewardToken.getAddress()],
        RewardDistributorV1: [
          admin.address, upgrader.address, pauser.address, dependency.address,
          await rewardTreasury.getAddress(), await rewardEmission.getAddress(), await rewardAccounts.getAddress(),
        ],
        RewardEscrow: [admin.address, upgrader.address, pauser.address, dependency.address, await rewardToken.getAddress()],
        RewardRootManager: [
          admin.address, upgrader.address, pauser.address, 666n, dependency.address, dependency.address,
        ],
        RewardTreasury: [admin.address, upgrader.address, pauser.address, dependency.address, dependency.address, 400n * ETHER],
        RewardVault: [admin.address, upgrader.address, pauser.address, dependency.address, dependency.address],
        ServiceRegistry: [admin.address, upgrader.address, pauser.address, dependency.address],
        StakeVault: [admin.address, upgrader.address, pauser.address, dependency.address, dependency.address],
        TestFaucet: [admin.address, upgrader.address, pauser.address, dependency.address, ETHER, true],
        TextGenerationPolicy: [admin.address, upgrader.address, pauser.address, 1n],
        VestingEscrow: [admin.address, upgrader.address, pauser.address, dependency.address, dependency.address],
      };
      const deployments = [];
      for (const [name, v2Name] of UUPS_PROPERTY_MATRIX) {
        const contract = await proxy(ethers, name, initializerArguments[name],
          name === "RewardRootManager" ? "initializeWithDistributor" : "initialize");
        const v2 = await ethers.deployContract(v2Name);
        deployments.push({ contract, v2Address: await v2.getAddress() });
      }
      return { deployments };
    }

    const addressArbitrary = fc.uint8Array({ minLength: 20, maxLength: 20 })
      .filter((bytes) => bytes.some((byte) => byte !== 0))
      .map((bytes) => `0x${Buffer.from(bytes).toString("hex")}`);
    await fc.assert(
      fc.asyncProperty(addressArbitrary, async (rawAddress) => {
        const unauthorized = ethers.getAddress(rawAddress);
        fc.pre(![admin.address, upgrader.address, pauser.address].some(
          (address) => address.toLowerCase() === unauthorized.toLowerCase(),
        ));
        const { deployments } = await networkHelpers.loadFixture(upgradeFixture);
        await networkHelpers.impersonateAccount(unauthorized);
        await networkHelpers.setBalance(unauthorized, ETHER);
        const unauthorizedSigner = await ethers.getSigner(unauthorized);
        try {
          for (const { contract, v2Address } of deployments) {
            const upgraderRole = await contract.UPGRADER_ROLE();
            expect(await contract.hasRole(upgraderRole, unauthorized)).to.equal(false);
            await expect(contract.connect(unauthorizedSigner).upgradeToAndCall(v2Address, "0x"))
              .to.be.revertedWithCustomError(contract, "AccessControlUnauthorizedAccount")
              .withArgs(unauthorized, upgraderRole);
          }
        } finally {
          await networkHelpers.stopImpersonatingAccount(unauthorized);
        }
		recordCompleted("unauthorized_upgrade_matrix", UUPS_PROPERTY_MATRIX.length);
      }),
      { numRuns: UNAUTHORIZED_UPGRADE_RUNS, seed: SEED + 7 },
    );
  });

  it("keeps arbitrary valid treasury release sequences within 40 percent and rejects the first excess wei", async function () {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, upgrader, pauser, distributor, recipient, remainder] = await ethers.getSigners();
    const supply = 1_000_000n * ETHER;
    const cap = supply * 40n / 100n;

    async function treasuryFixture() {
      const token = await ethers.deployContract("LinkisToken", [supply, admin.address, remainder.address]);
      const treasury = await proxy(ethers, "RewardTreasury", [
        admin.address,
        upgrader.address,
        pauser.address,
        distributor.address,
        await token.getAddress(),
        cap,
      ]);
      await token.connect(admin).transfer(await treasury.getAddress(), cap);
      await token.connect(remainder).transfer(await treasury.getAddress(), 1n);
      return { token, treasury };
    }

    await fc.assert(
      fc.asyncProperty(
        fc.array(fc.bigInt({ min: 1n, max: cap }), { minLength: 1, maxLength: 12 }),
        async (rawReleases) => {
          const { token, treasury } = await networkHelpers.loadFixture(treasuryFixture);
          let modelReleased = 0n;
          for (const raw of rawReleases) {
            const remaining = cap - modelReleased;
            if (remaining === 0n) break;
            const amount = (raw - 1n) % remaining + 1n;
            await treasury.connect(distributor).release(recipient.address, amount);
            modelReleased += amount;
            expect(await treasury.released()).to.equal(modelReleased);
            expect(modelReleased).to.be.lte(cap);
            expect(await token.balanceOf(recipient.address)).to.equal(modelReleased);
            expect(await token.balanceOf(await treasury.getAddress())).to.equal(cap + 1n - modelReleased);
            expect(await token.totalSupply()).to.equal(supply);
          }

          const releasedBefore = await treasury.released();
          const recipientBefore = await token.balanceOf(recipient.address);
          const treasuryBefore = await token.balanceOf(await treasury.getAddress());
          const firstExcess = cap - modelReleased + 1n;
          expect(treasuryBefore).to.be.gte(firstExcess);
          await expect(treasury.connect(distributor).release(recipient.address, firstExcess))
            .to.be.revertedWith("reward cap");
          expect(await treasury.released()).to.equal(releasedBefore);
          expect(await token.balanceOf(recipient.address)).to.equal(recipientBefore);
          expect(await token.balanceOf(await treasury.getAddress())).to.equal(treasuryBefore);
          expect(await token.totalSupply()).to.equal(supply);
		  recordCompleted("treasury_release_cap");
        },
      ),
      { numRuns: TREASURY_RUNS, seed: SEED + 8 },
    );
  });

  after(function () {
    const runID = process.env.LINKIS_BEHAVIOR_EVIDENCE_RUN_ID;
    const inputSHA256 = process.env.LINKIS_BEHAVIOR_EVIDENCE_INPUT_SHA256;
    if (runID === undefined && inputSHA256 === undefined) return;
    if (!/^[0-9a-f]{32}$/.test(runID ?? "")) throw new Error("invalid behavior evidence run id");
    if (!/^[0-9a-f]{64}$/.test(inputSHA256 ?? "")) throw new Error("invalid behavior evidence input digest");
    for (const [property, expected] of Object.entries(EXPECTED_PROPERTY_RUNS)) {
      const actual = completedRuns[property as PropertyName];
      if (actual !== expected) throw new Error(`incomplete behavior evidence for ${property}: ${actual}/${expected}`);
    }
    const evidence = {
      schema: "linkis/contracts-behavior-evidence/v2",
      run_id: runID,
      input_sha256: inputSHA256,
      seed: SEED,
      properties: completedRuns,
    };
    const coverageRoot = new URL("../coverage/", import.meta.url);
    fs.mkdirSync(coverageRoot, { recursive: true, mode: 0o700 });
    const output = new URL(`.behavior-evidence-${runID}.candidate`, coverageRoot);
    if (path.dirname(path.resolve(fileURLToPath(output))) !== path.resolve(fileURLToPath(coverageRoot))) throw new Error("behavior evidence candidate escaped coverage root");
    fs.writeFileSync(output, `${JSON.stringify(evidence, null, 2)}\n`, { encoding: "utf8", mode: 0o600, flag: "wx" });
  });
});
