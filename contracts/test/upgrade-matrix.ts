import { expect } from "chai";
import fs from "node:fs";
import path from "node:path";
import { performance } from "node:perf_hooks";
import { fileURLToPath } from "node:url";
import { network } from "hardhat";
import { trackedConnection } from "./branch-coverage.js";
import { addStake, quorumOf, sortedByAddress, stakeToken, stakeVaultWith } from "./stake-quorum.js";

const UPGRADEABLE_CONTRACTS = [
  "ActionGateway",
  "AddressRegistry",
  "AttestationVerifier",
  "BandwidthManager",
  "BandwidthToken",
  "CoordinatorRegistry",
  "EmissionController",
  "ProviderRegistry",
  "RewardAccounts",
  "RewardDistributorV1",
  "RewardEscrow",
  "RewardRootManager",
  "RewardTreasury",
  "RewardVault",
  "ServiceRegistry",
  "StakeVault",
  "TestFaucet",
  "TextGenerationPolicy",
  "VestingEscrow",
] as const;
const PACKAGE_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

type UpgradeableContractName = typeof UPGRADEABLE_CONTRACTS[number];

type MatrixEntry = {
  contractName: UpgradeableContractName;
  v2Name: string;
  initializer: string;
  args: () => Promise<any[]> | any[];
  prepare: (contract: any) => Promise<void>;
  dangerousOperation: (contract: any) => Promise<any>;
  state: (contract: any) => Promise<unknown>;
};

type UpgradeBenchmark = {
  contract: UpgradeableContractName;
  governanceExecuteGas: string;
  executionLatencyMs: number;
};

function productionUpgradeableContracts() {
  const sourceDirectory = path.join(PACKAGE_ROOT, "contracts");
  const contracts = new Map<string, { abstract: boolean; bases: string[] }>();
  for (const file of fs.readdirSync(sourceDirectory).filter((name) => name.endsWith(".sol"))) {
    if (file === "TestSupport.sol") continue;
    const source = fs.readFileSync(path.join(sourceDirectory, file), "utf8");
    for (const match of source.matchAll(/\b(?:(abstract)\s+)?contract\s+(\w+)(?:\s+is\s+([^\{]+))?\s*\{/g)) {
      contracts.set(match[2], {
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
    const upgradeable = (contracts.get(name)?.bases ?? []).some((base) => isUpgradeable(base, visiting));
    visiting.delete(name);
    memo.set(name, upgradeable);
    return upgradeable;
  }
  return [...contracts]
    .filter(([name, declaration]) => name !== "LinkisUpgradeable" && !declaration.abstract && isUpgradeable(name))
    .map(([name]) => name)
    .sort();
}

function fixedWallets(ethers: any) {
  return Array.from({ length: 5 }, (_, index) => {
    const key = `0x${BigInt(index + 101).toString(16).padStart(64, "0")}`;
    return new ethers.Wallet(key);
  });
}

function sortedSignatures(wallets: any[], digest: string) {
  return wallets
    .map((wallet) => ({
      address: wallet.address.toLowerCase(),
      signature: wallet.signingKey.sign(digest).serialized,
    }))
    .sort((left, right) => left.address.localeCompare(right.address))
    .map((record) => record.signature);
}

async function deployProxy(ethers: any, name: string, initializer: string, args: any[]) {
  const implementation = await ethers.deployContract(name);
  const data = implementation.interface.encodeFunctionData(initializer, args);
  const proxy = await ethers.deployContract("LinkisERC1967Proxy", [await implementation.getAddress(), data]);
  return { implementation, proxy: await ethers.getContractAt(name, await proxy.getAddress()) };
}

async function commonState(contract: any, principals: any) {
  const adminRole = await contract.DEFAULT_ADMIN_ROLE();
  const upgraderRole = await contract.UPGRADER_ROLE();
  const pauserRole = await contract.PAUSER_ROLE();
  return {
    paused: await contract.paused(),
    adminRoleAdmin: await contract.getRoleAdmin(adminRole),
    upgraderRoleAdmin: await contract.getRoleAdmin(upgraderRole),
    pauserRoleAdmin: await contract.getRoleAdmin(pauserRole),
    admin: await contract.hasRole(adminRole, principals.admin.address),
    upgrader: await contract.hasRole(upgraderRole, await principals.timelock.getAddress()),
    pauser: await contract.hasRole(pauserRole, principals.pauser.address),
    outsiderAdmin: await contract.hasRole(adminRole, principals.outsider.address),
    outsiderUpgrader: await contract.hasRole(upgraderRole, principals.outsider.address),
    outsiderPauser: await contract.hasRole(pauserRole, principals.outsider.address),
  };
}

describe("complete UUPS upgrade matrix", function () {
  this.timeout(180_000);

  let ethers: any;
  let networkHelpers: any;
  let principals: any;
  let matrix: Map<UpgradeableContractName, MatrixEntry>;
  let rewardMigrationDependencies: any;
  let rewardVaultMigrationBenchmark: UpgradeBenchmark | undefined;
  const benchmarks: UpgradeBenchmark[] = [];

  it("fails closed when a production UUPS contract is absent from the matrix", function () {
    expect([...UPGRADEABLE_CONTRACTS].sort()).to.deep.equal(productionUpgradeableContracts());
  });

  before(async function () {
    const connection = trackedConnection(await network.create());
    ethers = connection.ethers;
    networkHelpers = connection.networkHelpers;
    const signers = await ethers.getSigners();
    const [admin, proposer, executor, pauser, manager, user, recipient, outsider] = signers;
    const wallets = fixedWallets(ethers);
    const timelock = await ethers.deployContract("LinkisTimelock", [
      1,
      [proposer.address],
      [executor.address],
      ethers.ZeroAddress,
    ]);
    principals = { admin, proposer, executor, pauser, manager, user, recipient, outsider, timelock, wallets };

    const helperRegistry = (await deployProxy(
      ethers,
      "CoordinatorRegistry",
      "initialize",
      [admin.address, admin.address, pauser.address, wallets.map((wallet) => wallet.address)],
    )).proxy;
    // The verifier weighs stake, so the wallets that sign for it have to hold
    // some. This vault is the verifier's denominator and nothing else: the
    // StakeVault the matrix upgrades is helperStake below, whose own state the
    // matrix asserts, and mixing the two would make each one's assertions
    // depend on the other's.
    const quorumToken = await stakeToken(ethers, admin);
    const quorumStake = await stakeVaultWith(ethers, networkHelpers, admin, quorumToken,
      sortedByAddress(wallets).map((wallet: any) => ({ wallet, units: 1 })));
    expect(await quorumStake.totalBandwidth()).to.equal(5n);
    expect(quorumOf(5)).to.equal(4);
    const helperVerifier = (await deployProxy(
      ethers,
      "AttestationVerifier",
      "initialize",
      [admin.address, admin.address, pauser.address, await quorumStake.getAddress()],
    )).proxy;
    const supply = ethers.parseEther("1000000");
    const token = await ethers.deployContract("LinkisToken", [supply, admin.address, user.address]);
    const helperStake = (await deployProxy(
      ethers,
      "StakeVault",
      "initialize",
      [admin.address, admin.address, pauser.address, admin.address, await token.getAddress()],
    )).proxy;
    await token.connect(user).approve(await helperStake.getAddress(), ethers.MaxUint256);
    await helperStake.connect(user).stake(ethers.parseEther("100"), 7 * 86_400);

    const helperTreasury = (await deployProxy(
      ethers,
      "RewardTreasury",
      "initialize",
      [admin.address, admin.address, pauser.address, admin.address, await token.getAddress(), supply * 40n / 100n],
    )).proxy;
    await token.connect(admin).transfer(await helperTreasury.getAddress(), ethers.parseEther("1000"));
    const genesis = BigInt(await networkHelpers.time.latest()) - 4n * 365n * 86_400n;
    const helperEmission = (await deployProxy(
      ethers,
      "EmissionController",
      "initializeWithDistributor",
      [admin.address, admin.address, pauser.address, admin.address, supply, genesis],
    )).proxy;
    const helperAccounts = (await deployProxy(
      ethers,
      "RewardAccounts",
      "initialize",
      [admin.address, admin.address, pauser.address, admin.address, await token.getAddress()],
    )).proxy;
    const helperDistributor = (await deployProxy(
      ethers,
      "RewardDistributorV1",
      "initialize",
      [admin.address, admin.address, pauser.address, admin.address, await helperTreasury.getAddress(),
        await helperEmission.getAddress(), await helperAccounts.getAddress()],
    )).proxy;

    const rootTypes = {
      RewardRoot: [
        { name: "protocolVersion", type: "uint256" },
        { name: "sourceNetworkId", type: "uint256" },
        { name: "epochId", type: "uint256" },
        { name: "epochStart", type: "uint64" },
        { name: "epochEnd", type: "uint64" },
        { name: "batchId", type: "bytes32" },
        { name: "root", type: "bytes32" },
        { name: "nonce", type: "uint256" },
        { name: "destinationChainId", type: "uint256" },
        { name: "destinationContract", type: "address" },
        { name: "expiry", type: "uint256" },
      ],
    };
    const actionTypes = {
      Action: [
        { name: "protocolVersion", type: "uint256" },
        { name: "sourceNetworkId", type: "uint256" },
        { name: "sourceL1Height", type: "uint256" },
        { name: "sourceAppHash", type: "bytes32" },
        { name: "actionId", type: "bytes32" },
        { name: "payloadHash", type: "bytes32" },
        { name: "nonce", type: "uint256" },
        { name: "targetChainId", type: "uint256" },
        { name: "targetContract", type: "address" },
        { name: "expiry", type: "uint256" },
      ],
    };
    const signedAction = async (contract: any, overrides: Record<string, any>) => {
      const value = {
        protocolVersion: 1,
        sourceNetworkId: 666,
        sourceL1Height: 1_000,
        sourceAppHash: ethers.id("upgrade-matrix-action-app-hash"),
        actionId: ethers.id("upgrade-matrix-action"),
        payloadHash: ethers.id("upgrade-matrix-payload"),
        nonce: 71,
        targetChainId: chainId,
        targetContract: recipient.address,
        expiry: BigInt(await networkHelpers.time.latest()) + 3_600n,
        ...overrides,
      };
      const domain = {
        name: "Linkis ActionGateway",
        version: "1",
        chainId,
        verifyingContract: await contract.getAddress(),
      };
      const digest = ethers.TypedDataEncoder.hash(domain, actionTypes, value);
      return { value, signatures: sortedSignatures(wallets, digest).slice(0, 4) };
    };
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
    const chainId = (await ethers.provider.getNetwork()).chainId;
    rewardMigrationDependencies = { token, helperVerifier, helperTreasury, helperEmission, chainId };
    const addressKey = ethers.id("upgrade-matrix-address");
    const chatTotals = ethers.AbiCoder.defaultAbiCoder().encode(["bytes32[]", "uint256[]", "uint256[]"],
      [[ethers.encodeBytes32String("chat")], [100n], [100n]]);
    const providerId = ethers.encodeBytes32String("upgrade-provider");
    // A seat's part of an epoch in which no provider was paid: settled, with
    // nothing to hand out.
    const seatClaim = [{ kind: 2, recipient: outsider.address, facts: ethers.AbiCoder.defaultAbiCoder().encode(["bytes32[]", "uint256[]"],
      [[ethers.encodeBytes32String("chat")], [10n ** 18n]]) }];
    const helperServices = (await deployProxy(
      ethers, "ServiceRegistry", "initialize", [admin.address, await timelock.getAddress(), pauser.address, manager.address],
    )).proxy;
    await helperServices.connect(admin).registerService(ethers.encodeBytes32String("chat"), ethers.id("chat/v1"), 1);
    const serviceId = ethers.id("upgrade-matrix-service");
    const reservationId = ethers.id("upgrade-matrix-reservation");
    const scheduleId = ethers.id("upgrade-matrix-schedule");

    const entries: MatrixEntry[] = [
      {
        contractName: "AddressRegistry",
        v2Name: "AddressRegistryV2",
        initializer: "initialize",
        args: () => [admin.address, awaitAddress(timelock), pauser.address],
        prepare: async (contract) => { await contract.connect(admin).set(addressKey, recipient.address); },
        dangerousOperation: (contract) => contract.connect(admin).set(addressKey, user.address),
        state: async (contract) => ({ address: await contract.addresses(addressKey) }),
      },
      {
        contractName: "ActionGateway",
        v2Name: "ActionGatewayV2",
        initializer: "initialize",
        args: () => [admin.address, awaitAddress(timelock), pauser.address, awaitAddress(helperVerifier)],
        prepare: async (contract) => {
          await contract.connect(admin).setTargetAllowed(recipient.address, true);
          await contract.connect(admin).raiseMinSourceHeight(900);
          const attested = await signedAction(contract, {});
          await contract.connect(outsider).attest(attested.value, attested.signatures);
        },
        dangerousOperation: async (contract) => {
          const next = await signedAction(contract, {
            actionId: ethers.id("upgrade-matrix-action-after-unpause"),
            payloadHash: ethers.id("upgrade-matrix-payload-after-unpause"),
            nonce: 72,
            sourceL1Height: 1_001,
          });
          return contract.connect(outsider).attest(next.value, next.signatures);
        },
        state: async (contract) => {
          const [payloadHash, target, height] = await contract.attestation(ethers.id("upgrade-matrix-action"));
          return {
            payloadHash,
            target,
            height: height.toString(),
            floor: (await contract.minSourceHeight()).toString(),
            allowed: await contract.allowedTarget(recipient.address),
          };
        },
      },
      {
        contractName: "AttestationVerifier",
        v2Name: "AttestationVerifierV2",
        initializer: "initialize",
        args: () => [admin.address, awaitAddress(timelock), pauser.address, awaitAddress(quorumStake)],
        prepare: async (contract) => {
          const digest = ethers.id("upgrade-matrix-attestation");
          const signatures = sortedSignatures(wallets, digest);
          expect(await contract.verify(digest, signatures.slice(0, 4))).to.equal(true);
        },
        dangerousOperation: async (contract) => {
          const digest = ethers.id("upgrade-matrix-paused-attestation");
          return contract.verify(digest, sortedSignatures(wallets, digest).slice(0, 4));
        },
        // The vault pointer is the whole of this contract's configuration now,
        // so it is what has to survive an upgrade. The registry slot is kept
        // only so the deployed proxy's layout does not shift under it.
        state: async (contract) => ({
          vault: await contract.vault(),
          registry: await contract.registry(),
        }),
      },
      {
        contractName: "BandwidthManager",
        v2Name: "BandwidthManagerV2",
        initializer: "initialize",
        args: () => [admin.address, awaitAddress(timelock), pauser.address, manager.address, awaitAddress(helperStake)],
        prepare: async (contract) => {
          await helperStake.connect(admin).grantRole(await helperStake.STAKE_OBSERVER_ROLE(), await contract.getAddress());
          await contract.connect(manager).reserve(reservationId, user.address, 2);
        },
        dangerousOperation: (contract) => contract.connect(manager).release(reservationId),
        state: async (contract) => {
          const reservation = await contract.reservations(reservationId);
          return {
            stakeVault: await contract.stakeVault(),
            observer: await contract.hasRole(await contract.STAKE_OBSERVER_ROLE(), manager.address),
            reservation: [reservation.account, reservation.units, reservation.active],
          };
        },
      },
      {
        contractName: "CoordinatorRegistry",
        v2Name: "CoordinatorRegistryV2",
        initializer: "initialize",
        args: () => [admin.address, awaitAddress(timelock), pauser.address, wallets.map((wallet) => wallet.address)],
        prepare: async (contract) => { await contract.connect(admin).setCoordinator(wallets[4].address, false); },
        dangerousOperation: (contract) => contract.connect(admin).setCoordinator(wallets[4].address, true),
        state: async (contract) => ({
          member: await contract.member(wallets[4].address),
          active: await contract.active(wallets[4].address),
          activeCount: await contract.activeCount(),
        }),
      },
      {
        contractName: "EmissionController",
        v2Name: "EmissionControllerV2",
        initializer: "initializeWithDistributor",
        args: () => [admin.address, awaitAddress(timelock), pauser.address, manager.address, supply, genesis],
        prepare: async (contract) => {
          await contract.connect(manager).recordEmission(ethers.parseEther("1"));
          await contract.connect(admin).grantRole(await contract.EPOCH_BUDGET_ROLE(), manager.address);
          await contract.connect(manager).reserveEpoch(genesis, genesis + 86_400n, ethers.parseEther("2"));
        },
        dangerousOperation: (contract) => contract.connect(manager).recordEmission(ethers.parseEther("1")),
        state: async (contract) => ({
          totalSupply: await contract.totalSupply(),
          rewardCap: await contract.rewardCap(),
          genesisTime: await contract.genesisTime(),
          emitted: await contract.emitted(),
          reserved: await contract.reserved(),
          carried: await contract.carried(),
          rate: await contract.annualRateBps(),
          released: await contract.maximumEmissionAt(genesis + 10_000_000n),
          distributor: await contract.hasRole(await contract.REWARD_DISTRIBUTOR_ROLE(), manager.address),
        }),
      },
      {
        contractName: "ProviderRegistry",
        v2Name: "ProviderRegistryV2",
        initializer: "initialize",
        args: () => [admin.address, awaitAddress(timelock), pauser.address, manager.address],
        prepare: async (contract) => {
          await contract.connect(admin).configureStaking(await token.getAddress(), await helperServices.getAddress(), ethers.parseEther("5"));
          await token.connect(user).approve(await contract.getAddress(), ethers.MaxUint256);
          await contract.connect(user).register(providerId, recipient.address, ethers.id("service-key"), ethers.id("provider-metadata"),
            [ethers.encodeBytes32String("chat")], ethers.parseEther("5"));
        },
        dangerousOperation: (contract) => contract.connect(user).register(
          ethers.encodeBytes32String("provider-after-unpause"), recipient.address, ethers.id("service-key"),
          ethers.id("provider-metadata-after-unpause"), [ethers.encodeBytes32String("chat")], ethers.parseEther("5"),
        ),
        state: async (contract) => ({
          manager: await contract.hasRole(await contract.SERVICE_MANAGER_ROLE(), manager.address),
          provider: (await contract.providers(providerId)).toString(),
          bonded: await contract.totalBonded(),
          minimum: await contract.minimumBond(),
          changes: await contract.changesSince(0, 10),
        }),
      },
      {
        contractName: "RewardDistributorV1",
        v2Name: "RewardDistributorV1V2",
        initializer: "initialize",
        args: () => [
          admin.address,
          awaitAddress(timelock),
          pauser.address,
          manager.address,
          awaitAddress(helperTreasury),
          awaitAddress(helperEmission),
          awaitAddress(helperAccounts),
        ],
        prepare: async (contract) => {
          await helperTreasury.connect(admin).grantRole(await helperTreasury.REWARD_ROOT_ROLE(), await contract.getAddress());
          await helperEmission.connect(admin).grantRole(await helperEmission.REWARD_DISTRIBUTOR_ROLE(), await contract.getAddress());
          await helperAccounts.connect(admin).grantRole(await helperAccounts.CREDIT_ROLE(), await contract.getAddress());
          await contract.connect(manager).distribute(1, genesis, [{ account: scheduleId, owner: recipient.address, amount: ethers.parseEther("5") }], ethers.parseEther("5"));
        },
        dangerousOperation: (contract) => contract.connect(manager).distribute(
          2, genesis, [{ account: scheduleId, owner: recipient.address, amount: ethers.parseEther("1") }], 0,
        ),
        state: async (contract) => ({
          treasury: await contract.treasury(),
          emissionController: await contract.emissionController(),
          accounts: await contract.accounts(),
          providerReleased: await contract.providerReleased(),
          coordinatorReleased: await contract.coordinatorReleased(),
          rootManager: await contract.hasRole(await contract.REWARD_ROOT_ROLE(), manager.address),
        }),
      },
      {
        contractName: "RewardAccounts",
        v2Name: "RewardAccountsV2",
        initializer: "initialize",
        args: () => [admin.address, awaitAddress(timelock), pauser.address, manager.address, awaitAddress(token)],
        prepare: async (contract) => {
          await token.connect(admin).transfer(await contract.getAddress(), ethers.parseEther("12"));
          await contract.connect(manager).credit([{ account: scheduleId, owner: recipient.address, amount: ethers.parseEther("11") }], genesis);
          await contract.connect(admin).setReleaseDays(91);
          await contract.connect(admin).grantRole(await contract.FORFEIT_ROLE(), manager.address);
        },
        dangerousOperation: (contract) => contract.connect(recipient).withdraw([scheduleId]),
        state: async (contract) => ({
          token: await contract.token(),
          releaseDays: await contract.releaseDays(),
          held: await contract.totalHeld(),
          account: await contract.accountOf(scheduleId),
          accounts: await contract.accountsOf(recipient.address),
          distributor: await contract.hasRole(await contract.CREDIT_ROLE(), manager.address),
          registry: await contract.hasRole(await contract.FORFEIT_ROLE(), manager.address),
        }),
      },
      {
        contractName: "RewardEscrow",
        v2Name: "RewardEscrowV2",
        initializer: "initialize",
        args: () => [admin.address, awaitAddress(timelock), pauser.address, manager.address, awaitAddress(token)],
        prepare: async (contract) => {
          await token.connect(admin).transfer(await contract.getAddress(), ethers.parseEther("12"));
          await contract.connect(manager).appendVestingEntry(recipient.address, ethers.parseEther("11"));
        },
        dangerousOperation: (contract) => contract.connect(manager).appendVestingEntry(recipient.address, ethers.parseEther("1")),
        state: async (contract) => ({
          token: await contract.token(),
          duration: await contract.duration(),
          next: await contract.nextEntryId(),
          entries: await contract.vestingEntries(recipient.address, 0, 10),
          escrowed: [await contract.totalEscrowed(), await contract.escrowedOf(recipient.address)],
          distributor: await contract.hasRole(await contract.REWARD_DISTRIBUTOR_ROLE(), manager.address),
        }),
      },
      {
        contractName: "RewardRootManager",
        v2Name: "RewardRootManagerV2",
        initializer: "initializeWithDistributor",
        args: () => [
          admin.address,
          awaitAddress(timelock),
          pauser.address,
          666,
          awaitAddress(helperVerifier),
          awaitAddress(helperDistributor),
        ],
        prepare: async (contract) => {
          await contract.connect(admin).grantRole(await contract.RELAYER_ROLE(), manager.address);
          const priced = await ethers.deployContract("ServiceWeightReward", [
            await helperServices.getAddress(), 100,
          ]);
          await helperEmission.connect(admin).grantRole(await helperEmission.EPOCH_BUDGET_ROLE(), await contract.getAddress());
          await contract.connect(admin).setRewardFunction(await priced.getAddress());
          await contract.connect(admin).setProviders(await helperServices.getAddress());
          const root = await contract.rootOf(41, seatClaim);
          const attestation = {
            protocolVersion: 1,
            sourceNetworkId: 666,
            epochId: 41,
            epochStart: genesis + 100n,
            epochEnd: genesis + 200n,
            batchId: ethers.keccak256(chatTotals),
            root,
            nonce: 51,
            destinationChainId: chainId,
            destinationContract: await contract.getAddress(),
            expiry: BigInt(await networkHelpers.time.latest()) + 3_600n,
          };
          const domain = {
            name: "Linkis RewardRootManager",
            version: "1",
            chainId,
            verifyingContract: await contract.getAddress(),
          };
          const digest = ethers.TypedDataEncoder.hash(domain, rootTypes, attestation);
          await contract.connect(outsider).publish(attestation, sortedSignatures(wallets, digest).slice(0, 4), chatTotals, seatClaim);
        },
        dangerousOperation: async (contract) => {
          const root = await contract.rootOf(42, seatClaim);
          const attestation = {
            protocolVersion: 1,
            sourceNetworkId: 666,
            epochId: 42,
            epochStart: genesis + 200n,
            epochEnd: genesis + 300n,
            batchId: ethers.keccak256(chatTotals),
            root,
            nonce: 52,
            destinationChainId: chainId,
            destinationContract: await contract.getAddress(),
            expiry: BigInt(await networkHelpers.time.latest()) + 3_600n,
          };
          const domain = {
            name: "Linkis RewardRootManager",
            version: "1",
            chainId,
            verifyingContract: await contract.getAddress(),
          };
          const digest = ethers.TypedDataEncoder.hash(domain, rootTypes, attestation);
          return contract.connect(outsider).publish(attestation, sortedSignatures(wallets, digest).slice(0, 4), chatTotals, seatClaim);
        },
        state: async (contract) => {
          const root = await contract.rootOf(41, seatClaim);
          return {
            sourceNetworkId: await contract.sourceNetworkId(),
            verifier: await contract.verifier(),
            rewardFunction: await contract.rewardFunction(),
            providers: await contract.providers(),
            distributor: await contract.distributor(),
            domain: await contract.eip712Domain(),
            root: await contract.roots(root),
            nonce: await contract.nonceUsed(51),
            epoch: await contract.epochUsed(41),
            registeredRelayer: await contract.hasRole(await contract.RELAYER_ROLE(), manager.address),
            unregisteredRelayer: await contract.hasRole(await contract.RELAYER_ROLE(), outsider.address),
          };
        },
      },
      {
        contractName: "RewardTreasury",
        v2Name: "RewardTreasuryV2",
        initializer: "initialize",
        args: () => [
          admin.address,
          awaitAddress(timelock),
          pauser.address,
          manager.address,
          awaitAddress(token),
          ethers.parseEther("1000"),
        ],
        prepare: async (contract) => {
          await token.connect(admin).transfer(await contract.getAddress(), ethers.parseEther("100"));
          await contract.connect(manager).release(recipient.address, ethers.parseEther("10"));
        },
        dangerousOperation: (contract) => contract.connect(manager).release(recipient.address, ethers.parseEther("1")),
        state: async (contract) => ({
          token: await contract.token(),
          cap: await contract.immutableReleaseCap(),
          released: await contract.released(),
          distributor: await contract.hasRole(await contract.REWARD_ROOT_ROLE(), manager.address),
          balance: await token.balanceOf(await contract.getAddress()),
        }),
      },
      {
        contractName: "RewardVault",
        v2Name: "RewardVaultV2",
        initializer: "initialize",
        args: () => [
          admin.address,
          awaitAddress(timelock),
          pauser.address,
          awaitAddress(token),
          awaitAddress(helperVerifier),
        ],
        prepare: async (contract) => {
          await contract.connect(admin).grantRole(await contract.RELAYER_ROLE(), manager.address);
          await contract.connect(admin).configureRewardSource(await helperTreasury.getAddress(), await helperEmission.getAddress());
          await helperTreasury.connect(admin).grantRole(await helperTreasury.REWARD_ROOT_ROLE(), await contract.getAddress());
          await helperEmission.connect(admin).grantRole(await helperEmission.REWARD_DISTRIBUTOR_ROLE(), await contract.getAddress());
          const cashout = {
            protocolVersion: 1,
            sourceNetworkId: 666,
            sourceL1Height: 1_000,
            sourceAppHash: ethers.id("upgrade-matrix-app-hash"),
            cashoutId: ethers.id("upgrade-matrix-cashout"),
            recipient: recipient.address,
            amount: ethers.parseEther("10"),
            nonce: 61,
            destinationChainId: chainId,
            destinationContract: await contract.getAddress(),
            expiry: BigInt(await networkHelpers.time.latest()) + 3_600n,
          };
          const domain = {
            name: "Linkis RewardVault",
            version: "1",
            chainId,
            verifyingContract: await contract.getAddress(),
          };
          const digest = ethers.TypedDataEncoder.hash(domain, cashoutTypes, cashout);
          await contract.connect(outsider).execute(cashout, sortedSignatures(wallets, digest).slice(0, 4));
        },
        dangerousOperation: async (contract) => {
          const cashout = {
            protocolVersion: 1,
            sourceNetworkId: 666,
            sourceL1Height: 1_001,
            sourceAppHash: ethers.id("upgrade-matrix-app-hash-after-unpause"),
            cashoutId: ethers.id("upgrade-matrix-cashout-after-unpause"),
            recipient: recipient.address,
            amount: ethers.parseEther("1"),
            nonce: 62,
            destinationChainId: chainId,
            destinationContract: await contract.getAddress(),
            expiry: BigInt(await networkHelpers.time.latest()) + 3_600n,
          };
          const domain = {
            name: "Linkis RewardVault",
            version: "1",
            chainId,
            verifyingContract: await contract.getAddress(),
          };
          const digest = ethers.TypedDataEncoder.hash(domain, cashoutTypes, cashout);
          return contract.connect(outsider).execute(cashout, sortedSignatures(wallets, digest).slice(0, 4));
        },
        state: async (contract) => ({
          token: await contract.token(),
          verifier: await contract.verifier(),
          treasury: await contract.treasury(),
          emissionController: await contract.emissionController(),
          domain: await contract.eip712Domain(),
          executed: await contract.executed(ethers.id("upgrade-matrix-cashout")),
          nonce: await contract.nonceUsed(61),
          balance: await token.balanceOf(await helperTreasury.getAddress()),
          registeredRelayer: await contract.hasRole(await contract.RELAYER_ROLE(), manager.address),
          unregisteredRelayer: await contract.hasRole(await contract.RELAYER_ROLE(), outsider.address),
        }),
      },
      {
        contractName: "ServiceRegistry",
        v2Name: "ServiceRegistryV2",
        initializer: "initialize",
        args: () => [admin.address, awaitAddress(timelock), pauser.address, manager.address],
        prepare: async (contract) => {
          await contract.connect(manager).setService(serviceId, ethers.id("upgrade-matrix-schema"), true);
        },
        dangerousOperation: (contract) => contract.connect(manager).setService(
          ethers.id("upgrade-matrix-service-after-unpause"),
          ethers.id("upgrade-matrix-schema-after-unpause"),
          true,
        ),
        state: async (contract) => {
          const service = await contract.services(serviceId);
          return {
            manager: await contract.hasRole(await contract.SERVICE_MANAGER_ROLE(), manager.address),
            service: [service.schemaHash, service.active],
          };
        },
      },
      {
        contractName: "BandwidthToken",
        v2Name: "BandwidthTokenV2",
        initializer: "initialize",
        args: () => [admin.address, awaitAddress(timelock), pauser.address, manager.address, awaitAddress(token)],
        prepare: async (contract) => {
          await token.connect(user).approve(await contract.getAddress(), ethers.MaxUint256);
          await contract.connect(user).lock(ethers.parseEther("100"));
          await contract.connect(manager).reserve(user.address, 3);
        },
        dangerousOperation: (contract) => contract.connect(user).lock(ethers.parseEther("10")),
        state: async (contract) => ({
          linkis: await contract.linkis(),
          observer: await contract.hasRole(await contract.STAKE_OBSERVER_ROLE(), manager.address),
          transfersEnabled: await contract.transfersEnabled(),
          supply: await contract.totalSupply(),
          holder: await contract.balanceOf(user.address),
          reserved: await contract.reservedBandwidth(user.address),
          available: await contract.availableBandwidth(user.address),
          escrow: await token.balanceOf(await contract.getAddress()),
        }),
      },
      {
        contractName: "StakeVault",
        v2Name: "StakeVaultV2",
        initializer: "initialize",
        args: () => [admin.address, awaitAddress(timelock), pauser.address, manager.address, awaitAddress(token)],
        prepare: async (contract) => {
          await token.connect(user).approve(await contract.getAddress(), ethers.MaxUint256);
          await contract.connect(user).stake(ethers.parseEther("100"), 8 * 86_400);
          await contract.connect(manager).reserve(user.address, 3);
        },
        dangerousOperation: (contract) => contract.connect(user).stake(ethers.parseEther("10"), 8 * 86_400),
        state: async (contract) => ({
          token: await contract.token(),
          observer: await contract.hasRole(await contract.STAKE_OBSERVER_ROLE(), manager.address),
          staked: await contract.staked(user.address),
          reserved: await contract.reservedBandwidth(user.address),
          unlockAt: await contract.unlockAt(user.address),
          available: await contract.availableBandwidth(user.address),
          balance: await token.balanceOf(await contract.getAddress()),
        }),
      },
      {
        contractName: "TestFaucet",
        v2Name: "TestFaucetV2",
        initializer: "initialize",
        args: () => [
          admin.address,
          awaitAddress(timelock),
          pauser.address,
          awaitAddress(token),
          ethers.parseEther("5"),
          true,
        ],
        prepare: async (contract) => {
          await token.connect(admin).transfer(await contract.getAddress(), ethers.parseEther("20"));
          await contract.connect(outsider).claim(recipient.address, ethers.parseEther("3"));
        },
        dangerousOperation: (contract) => contract.connect(outsider).claim(recipient.address, ethers.parseEther("1")),
        state: async (contract) => ({
          token: await contract.token(),
          maxClaim: await contract.maxClaim(),
          enabled: await contract.enabled(),
          balance: await token.balanceOf(await contract.getAddress()),
        }),
      },
      {
        contractName: "TextGenerationPolicy",
        v2Name: "TextGenerationPolicyV2",
        initializer: "initialize",
        args: () => [admin.address, awaitAddress(timelock), pauser.address, 1],
        prepare: async (contract) => { await contract.connect(admin).setBandwidthPerRequest(7); },
        dangerousOperation: (contract) => contract.connect(admin).setBandwidthPerRequest(8),
        state: async (contract) => ({ bandwidthPerRequest: await contract.bandwidthPerRequest() }),
      },
      {
        contractName: "VestingEscrow",
        v2Name: "VestingEscrowV2",
        initializer: "initialize",
        args: () => [admin.address, awaitAddress(timelock), pauser.address, manager.address, awaitAddress(token)],
        prepare: async (contract) => {
          await contract.connect(manager).create(scheduleId, recipient.address, ethers.parseEther("11"));
        },
        dangerousOperation: (contract) => contract.connect(manager).create(
          ethers.id("upgrade-matrix-schedule-after-unpause"),
          recipient.address,
          ethers.parseEther("1"),
        ),
        state: async (contract) => {
          const schedule = await contract.schedules(scheduleId);
          return {
            token: await contract.token(),
            rootManager: await contract.hasRole(await contract.REWARD_ROOT_ROLE(), manager.address),
            schedule: [schedule.beneficiary, schedule.amount, schedule.released, schedule.start],
          };
        },
      },
    ];
    matrix = new Map(entries.map((entry) => [entry.contractName, entry]));
    expect([...matrix.keys()].sort()).to.deep.equal(productionUpgradeableContracts());
  });

  it("RewardVault: atomically migrates legacy inventory and shared reward wiring through Timelock", async function () {
    const { token, helperVerifier, helperTreasury, helperEmission, chainId } = rewardMigrationDependencies;
    const { admin, proposer, executor, pauser, user, recipient, outsider, timelock, wallets } = principals;
    const legacyImplementation = await ethers.deployContract("LegacyRewardVaultV1");
    const initialization = legacyImplementation.interface.encodeFunctionData("initialize", [
      await timelock.getAddress(), await timelock.getAddress(), pauser.address,
      await token.getAddress(), await helperVerifier.getAddress(),
    ]);
    const rawProxy = await ethers.deployContract("LinkisERC1967Proxy", [await legacyImplementation.getAddress(), initialization]);
    const proxyAddress = await rawProxy.getAddress();
    const legacyInventory = ethers.parseEther("17");
    await token.connect(user).transfer(proxyAddress, legacyInventory);
    await helperTreasury.connect(admin).grantRole(await helperTreasury.REWARD_ROOT_ROLE(), proxyAddress);
    await helperEmission.connect(admin).grantRole(await helperEmission.REWARD_DISTRIBUTOR_ROLE(), proxyAddress);

    const candidate = await ethers.deployContract("RewardVaultV2");
    const migration = candidate.interface.encodeFunctionData("migrateRewardSource", [
      await helperTreasury.getAddress(), await helperEmission.getAddress(), user.address,
    ]);
    const legacy = await ethers.getContractAt("LegacyRewardVaultV1", proxyAddress);
    await expect(legacy.connect(outsider).upgradeToAndCall(await candidate.getAddress(), migration)).to.be.revert(ethers);
    const upgrade = legacy.interface.encodeFunctionData("upgradeToAndCall", [await candidate.getAddress(), migration]);
    const predecessor = ethers.ZeroHash;
    const salt = ethers.id("upgrade-matrix-RewardVault-shared-source-migration");
    await timelock.connect(proposer).schedule(proxyAddress, 0, upgrade, predecessor, salt, 1);
    await networkHelpers.time.increase(2);
    const userBefore = await token.balanceOf(user.address);
    const started = performance.now();
    const transaction = await timelock.connect(executor).execute(proxyAddress, 0, upgrade, predecessor, salt);
    const receipt = await transaction.wait();
    rewardVaultMigrationBenchmark = {
      contract: "RewardVault",
      governanceExecuteGas: receipt!.gasUsed.toString(),
      executionLatencyMs: Number((performance.now() - started).toFixed(3)),
    };

    const migrated = await ethers.getContractAt("RewardVaultV2", proxyAddress);
    expect(await migrated.version()).to.equal(2n);
    expect(await migrated.token()).to.equal(await token.getAddress());
    expect(await migrated.verifier()).to.equal(await helperVerifier.getAddress());
    expect(await migrated.treasury()).to.equal(await helperTreasury.getAddress());
    expect(await migrated.emissionController()).to.equal(await helperEmission.getAddress());
    expect(await token.balanceOf(proxyAddress)).to.equal(0n);
    expect(await token.balanceOf(user.address)).to.equal(userBefore + legacyInventory);

    const cashout = {
      protocolVersion: 1n, sourceNetworkId: 666n, sourceL1Height: 2_000n,
      sourceAppHash: ethers.id("migrated-vault-app-hash"), cashoutId: ethers.id("migrated-vault-cashout"),
      recipient: recipient.address, amount: ethers.parseEther("1"), nonce: 2_001n,
      destinationChainId: chainId, destinationContract: proxyAddress,
      expiry: BigInt(await networkHelpers.time.latest()) + 3_600n,
    };
    const domain = { name: "Linkis RewardVault", version: "1", chainId, verifyingContract: proxyAddress };
    const digest = ethers.TypedDataEncoder.hash(domain, {
      Cashout: [
        { name: "protocolVersion", type: "uint256" }, { name: "sourceNetworkId", type: "uint256" },
        { name: "sourceL1Height", type: "uint256" }, { name: "sourceAppHash", type: "bytes32" },
        { name: "cashoutId", type: "bytes32" }, { name: "recipient", type: "address" },
        { name: "amount", type: "uint256" }, { name: "nonce", type: "uint256" },
        { name: "destinationChainId", type: "uint256" }, { name: "destinationContract", type: "address" },
        { name: "expiry", type: "uint256" },
      ],
    }, cashout);
    await expect(migrated.connect(outsider).execute(cashout, sortedSignatures(wallets, digest).slice(0, 4)))
      .to.emit(migrated, "CashoutExecuted");
  });

  for (const contractName of UPGRADEABLE_CONTRACTS) {
    it(`${contractName}: locks implementations, rejects direct callers, upgrades through Timelock, and preserves state`, async function () {
      const entry = matrix.get(contractName)!;
      const args = await Promise.all(await entry.args());
      const implementation = await ethers.deployContract(entry.contractName);
      await expect(implementation[entry.initializer](...args)).to.be.revert(ethers);
      const data = implementation.interface.encodeFunctionData(entry.initializer, args);
      const rawProxy = await ethers.deployContract("LinkisERC1967Proxy", [await implementation.getAddress(), data]);
      const contract = await ethers.getContractAt(entry.contractName, await rawProxy.getAddress());
      await expect(contract[entry.initializer](...args)).to.be.revert(ethers);
      await entry.prepare(contract);
      await contract.connect(principals.pauser).pause();
      await expect(entry.dangerousOperation(contract)).to.be.revert(ethers);

      const before = {
        common: await commonState(contract, principals),
        specific: await entry.state(contract),
      };
      const v2 = await ethers.deployContract(entry.v2Name);
      await expect(v2[entry.initializer](...args)).to.be.revert(ethers);
      await expect(
        contract.connect(principals.outsider).upgradeToAndCall(await v2.getAddress(), "0x"),
      ).to.be.revert(ethers);

      const upgradeData = contract.interface.encodeFunctionData("upgradeToAndCall", [await v2.getAddress(), "0x"]);
      const predecessor = ethers.ZeroHash;
      const salt = ethers.id(`upgrade-matrix-${contractName}`);
      await principals.timelock.connect(principals.proposer).schedule(
        await contract.getAddress(),
        0,
        upgradeData,
        predecessor,
        salt,
        1,
      );
      await networkHelpers.time.increase(2);
      const started = performance.now();
      const transaction = await principals.timelock.connect(principals.executor).execute(
        await contract.getAddress(),
        0,
        upgradeData,
        predecessor,
        salt,
      );
      const receipt = await transaction.wait();
      const elapsed = performance.now() - started;
      expect(receipt).not.to.equal(null);

      const upgraded = await ethers.getContractAt(entry.v2Name, await contract.getAddress());
      expect(await upgraded.version()).to.equal(2n);
      const after = {
        common: await commonState(upgraded, principals),
        specific: await entry.state(upgraded),
      };
      expect(after).to.deep.equal(before);
      await upgraded.connect(principals.pauser).unpause();
      expect(await upgraded.paused()).to.equal(false);
      await entry.dangerousOperation(upgraded);

      benchmarks.push({
        contract: contractName,
        governanceExecuteGas: receipt!.gasUsed.toString(),
        executionLatencyMs: Number(elapsed.toFixed(3)),
      });
    });
  }

  after(function () {
    if (process.env.LINKIS_UPGRADE_BENCHMARK !== "1") return;
    if (benchmarks.length !== UPGRADEABLE_CONTRACTS.length) {
      throw new Error(`upgrade benchmark incomplete: ${benchmarks.length}/${UPGRADEABLE_CONTRACTS.length}`);
    }
    if (rewardVaultMigrationBenchmark === undefined) throw new Error("RewardVault shared-source migration benchmark is missing");
    fs.writeFileSync(
      path.join(PACKAGE_ROOT, "reports-upgrade.json"),
      `${JSON.stringify({
        schema: "linkis.contract-upgrade-benchmark.v1",
        generatedAt: new Date().toISOString(),
        governancePath: "LinkisTimelock.schedule/execute -> UUPS.upgradeToAndCall",
        implementations: benchmarks,
        rewardVaultSharedSourceMigration: rewardVaultMigrationBenchmark,
      }, null, 2)}\n`,
      { mode: 0o600 },
    );
  });
});

function awaitAddress(contract: any) {
  return contract.getAddress();
}
