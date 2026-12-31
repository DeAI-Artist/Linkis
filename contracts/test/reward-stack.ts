import { sortedByAddress, stakeToken, stakeVaultWith, verifierOn } from "./stake-quorum.js";

/// The reward path as it is deployed: treasury, emission, accounts, distributor,
/// root manager, both registries and the weight function, with five one-unit
/// stakers behind the verifier (a quorum is four).

export const CHAT = "chat";
export const IMAGE = "image";
export const VIDEO = "video";
export const PROVIDER = 1;
export const COORDINATOR = 2;
export const SHARE_UNIT = 10n ** 18n;
export const DAY = 86_400;
export const DAILY_RETURN_BPS = 100n;

export async function proxyOf(ethers: any, name: string, initializer: string, args: any[]) {
  const implementation = await ethers.deployContract(name);
  const raw = await ethers.deployContract("LinkisERC1967Proxy", [
    await implementation.getAddress(), implementation.interface.encodeFunctionData(initializer, args),
  ]);
  return ethers.getContractAt(name, await raw.getAddress());
}

/// What part of a reward is still locked after some days, in the contract's own
/// arithmetic.
export const WHOLE = 10n ** 27n;
export function kept(days: number, releaseDays = 182n) {
  let base = WHOLE - WHOLE / releaseDays, result = WHOLE;
  for (let left = days; left > 0; left >>= 1) {
    if (left & 1) result = result * base / WHOLE;
    base = base * base / WHOLE;
  }
  return result;
}

export async function accountsFor(ethers: any, admin: any, upgrader: any, pauser: any, token: any) {
  return proxyOf(ethers, "RewardAccounts", "initialize", [
    admin.address, upgrader.address, pauser.address, admin.address, await token.getAddress(),
  ]);
}

export async function rewardStack(connection: any, supplyTokens = "1000000000") {
  const { ethers, networkHelpers } = connection;
  const [admin, upgrader, pauser, outsider, manager] = await ethers.getSigners();
  const wallets = sortedByAddress(Array.from({ length: 5 }, () => ethers.Wallet.createRandom()));
  const stake = await stakeToken(ethers, admin);
  const vault = await stakeVaultWith(ethers, networkHelpers, admin, stake, wallets.map((wallet: any) => ({ wallet, units: 1 })));
  const verifier = (await verifierOn(ethers, vault, admin, upgrader, pauser)).proxy;

  const supply = ethers.parseEther(supplyTokens);
  const now = await networkHelpers.time.latest();
  const token = await ethers.deployContract("LinkisToken", [supply, admin.address, outsider.address]);
  const cap = supply * 40n / 100n;
  const base = [admin.address, upgrader.address, pauser.address];
  const treasury = await proxyOf(ethers, "RewardTreasury", "initialize", [...base, admin.address, await token.getAddress(), cap]);
  const emission = await proxyOf(ethers, "EmissionController", "initializeWithDistributor", [...base, admin.address, supply, now - 30 * DAY]);
  const accounts = await accountsFor(ethers, admin, upgrader, pauser, token);
  const distributor = await proxyOf(ethers, "RewardDistributorV1", "initialize", [
    ...base, admin.address, await treasury.getAddress(), await emission.getAddress(), await accounts.getAddress(),
  ]);
  const roots = await proxyOf(ethers, "RewardRootManager", "initializeWithDistributor", [
    ...base, 666, await verifier.getAddress(), await distributor.getAddress(),
  ]);
  const services = await proxyOf(ethers, "ServiceRegistry", "initialize", [...base, manager.address]);
  for (const [name, weight] of [[CHAT, 1], [IMAGE, 10], [VIDEO, 100]] as const) {
    await services.connect(admin).registerService(ethers.encodeBytes32String(name), ethers.id(`${name}/v1`), weight);
  }
  const rewardFunction = await ethers.deployContract("ServiceWeightReward", [
    await services.getAddress(), DAILY_RETURN_BPS,
  ]);
  const registry = await proxyOf(ethers, "ProviderRegistry", "initialize", [...base, admin.address]);
  await registry.connect(admin).configureStaking(await token.getAddress(), await services.getAddress(), ethers.parseEther("5000"));
  await registry.connect(admin).configurePenalties(await verifier.getAddress(), await treasury.getAddress());
  await registry.connect(admin).configureRewards(await accounts.getAddress());
  await accounts.connect(admin).grantRole(await accounts.FORFEIT_ROLE(), await registry.getAddress());
  await roots.connect(admin).setProviders(await registry.getAddress());
  await treasury.connect(admin).grantRole(await treasury.REWARD_ROOT_ROLE(), await distributor.getAddress());
  await emission.connect(admin).grantRole(await emission.REWARD_DISTRIBUTOR_ROLE(), await distributor.getAddress());
  await emission.connect(admin).grantRole(await emission.EPOCH_BUDGET_ROLE(), await roots.getAddress());
  await accounts.connect(admin).grantRole(await accounts.CREDIT_ROLE(), await distributor.getAddress());
  await distributor.connect(admin).grantRole(await distributor.REWARD_ROOT_ROLE(), await roots.getAddress());
  await roots.connect(admin).setRewardFunction(await rewardFunction.getAddress());
  await token.connect(admin).transfer(await treasury.getAddress(), cap);

  const chainId = (await ethers.provider.getNetwork()).chainId;
  const coder = ethers.AbiCoder.defaultAbiCoder();
  const ids = (names: string[]) => names.map((name) => ethers.encodeBytes32String(name));
  /// Credits by service, and what they would have been in good standing.
  const totalsOf = (counts: Record<string, bigint>, full = counts) =>
    coder.encode(["bytes32[]", "uint256[]", "uint256[]"], [ids(Object.keys(counts)), Object.values(counts), Object.values(full)]);
  const providerFacts = (provider: string, counts: Record<string, bigint>) =>
    coder.encode(["bytes32", "bytes32[]", "uint256[]"], [ethers.encodeBytes32String(provider), ids(Object.keys(counts)), Object.values(counts)]);
  const coordinatorFacts = (shares: Record<string, bigint>) =>
    coder.encode(["bytes32[]", "uint256[]"], [ids(Object.keys(shares)), Object.values(shares)]);

  const domain = { name: "Linkis RewardRootManager", version: "1", chainId, verifyingContract: await roots.getAddress() };
  const types = { RewardRoot: [
    { name: "protocolVersion", type: "uint256" }, { name: "sourceNetworkId", type: "uint256" },
    { name: "epochId", type: "uint256" }, { name: "epochStart", type: "uint64" },
    { name: "epochEnd", type: "uint64" }, { name: "batchId", type: "bytes32" },
    { name: "root", type: "bytes32" }, { name: "nonce", type: "uint256" },
    { name: "destinationChainId", type: "uint256" }, { name: "destinationContract", type: "address" },
    { name: "expiry", type: "uint256" },
  ] };
  const attest = async (epochId: number, root: string, totals: string, change: Record<string, any> = {}) => {
    const end = Math.floor((await networkHelpers.time.latest()) / DAY) * DAY;
    return {
      protocolVersion: 1, sourceNetworkId: 666, epochId, epochStart: end - DAY, epochEnd: end,
      batchId: ethers.keccak256(totals), root, nonce: epochId, destinationChainId: chainId,
      destinationContract: await roots.getAddress(), expiry: BigInt(await networkHelpers.time.latest()) + 3_600n, ...change,
    };
  };
  const sign = (attestation: any, signers = wallets.slice(0, 4), over: any = domain) => {
    const digest = ethers.TypedDataEncoder.hash(over, types, attestation);
    return signers.map((wallet: any) => wallet.signingKey.sign(digest).serialized);
  };
  /// Settle an epoch whose leaves are [kind, recipient, facts].
  const claimsOf = (entries: [number, string, string][]) => entries.map(([kind, recipient, facts]) => ({ kind, recipient, facts }));
  const publish = async (epochId: number, entries: [number, string, string][], counts: Record<string, bigint>,
    { full = counts, ...change }: Record<string, any> = {}) => {
    const claims = claimsOf(entries), totals = totalsOf(counts, full);
    const root = await roots.rootOf(epochId, claims);
    const attestation = await attest(epochId, root, totals, change);
    const receipt = await (await roots.connect(outsider).publish(attestation, sign(attestation), totals, claims)).wait();
    return { root, claims, attestation, totals, receipt };
  };
  /// Register a provider paid to `to`, with a bond in whole tokens. It is not
  /// paid for an epoch that ended before it joined, so a day passes.
  const join = async (name: string, to: any, bond: bigint) => {
    const amount = ethers.parseEther(String(bond));
    await token.connect(outsider).transfer(to.address, amount);
    await token.connect(to).approve(await registry.getAddress(), amount);
    await registry.connect(to).register(ethers.encodeBytes32String(name), to.address, ethers.id(`${name} key`), ethers.id(`${name} meta`),
      [CHAT, IMAGE, VIDEO].map((service) => ethers.encodeBytes32String(service)).sort(), amount);
    await networkHelpers.time.increase(DAY);
    return registry.rewardAccountOf(ethers.encodeBytes32String(name), await registry.registrations());
  };
  const personal = (address: string) => ethers.zeroPadValue(address, 32);
  /// Everything in an account, locked or not.
  const heldBy = async (account: string): Promise<bigint> => {
    const [, locked, available] = await accounts.accountOf(account);
    return BigInt(locked) + BigInt(available);
  };
  return {
    ethers, networkHelpers, admin, upgrader, pauser, outsider, manager, wallets, vault, verifier, token, treasury, emission,
    accounts, distributor, roots, services, registry, rewardFunction, supply, cap, domain, types, totalsOf, providerFacts,
    coordinatorFacts, attest, sign, claimsOf, publish, join, personal, heldBy, coder,
  };
}
