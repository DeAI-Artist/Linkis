import { expect } from "chai";

// Stake-weighted quorum fixtures.
//
// The AttestationVerifier weighs the stake behind each signer instead of
// looking it up in a list of fixed addresses, because that is what the layer
// one does, and two different answers to "who counts" is the thing this
// architecture exists to remove. So a fixture that used to register five
// coordinators now stakes for five accounts, and a quorum is however many of
// them hold more than two thirds of the units.
//
// With one unit each the arithmetic lands on the same number the old registry
// hardcoded -- five units, quorum floor(5*2/3)+1 = 4 -- so "four of these five
// decide" is still the rule under test. The difference is that it is now
// derived from stake rather than asserted by a constant, which is why a sixth
// account with no stake is refused and a holder with three units counts three
// times.
export const UNIT = 10n ** 19n; // StakeVault.TOKENS_PER_BANDWIDTH
export const MIN_LOCK = 7 * 24 * 60 * 60;

// quorumOf is the same expression the layer one uses (SeatSet.Quorum), so a
// test asserting a threshold here is asserting the chain's threshold.
export function quorumOf(totalUnits: number) {
  return Math.floor((totalUnits * 2) / 3) + 1;
}

// stakeToken mints the whole supply to one holder so a fixture can hand stake
// out. LinkisToken splits 40/60 between two addresses and has no mint, so the
// same address takes both halves.
export async function stakeToken(ethers: any, holder: any, supply = 10n ** 27n) {
  return ethers.deployContract("LinkisToken", [supply, holder.address, holder.address]);
}

// fund gives a throwaway wallet enough gas to send its own transactions and
// returns it bound to the provider.
async function fund(ethers: any, networkHelpers: any, wallet: any) {
  await networkHelpers.setBalance(wallet.address, ethers.parseEther("1"));
  return wallet.connect(ethers.provider);
}

export async function stakeVaultWith(
  ethers: any,
  networkHelpers: any,
  admin: any,
  token: any,
  holders: { wallet: any; units: number }[],
) {
  const impl = await ethers.deployContract("StakeVault");
  const data = impl.interface.encodeFunctionData("initialize", [
    admin.address, admin.address, admin.address, admin.address, await token.getAddress(),
  ]);
  const deployed = await ethers.deployContract("LinkisERC1967Proxy", [await impl.getAddress(), data]);
  const vault = await ethers.getContractAt("StakeVault", await deployed.getAddress());
  await addStake(ethers, networkHelpers, admin, token, vault, holders);
  return vault;
}

// addStake stakes for more accounts in a vault that already exists, which is
// how a fixture moves the denominator after the verifier is wired up.
export async function addStake(
  ethers: any,
  networkHelpers: any,
  admin: any,
  token: any,
  vault: any,
  holders: { wallet: any; units: number }[],
) {
  for (const { wallet, units } of holders) {
    if (units === 0) continue;
    const amount = UNIT * BigInt(units);
    const before = await vault.bandwidthOf(wallet.address);
    // Staking is something the staker does itself: the vault credits
    // msg.sender, so the wallet needs the tokens and the gas.
    const connected = await fund(ethers, networkHelpers, wallet);
    await token.connect(admin).transfer(wallet.address, amount);
    await token.connect(connected).approve(await vault.getAddress(), amount);
    await vault.connect(connected).stake(amount, MIN_LOCK);
    expect(await vault.bandwidthOf(wallet.address)).to.equal(before + BigInt(units));
  }
}

// quorumSet is the whole arrangement a fixture needs: a token, a vault holding
// `units` for each of `count` fresh wallets, and the signing order the
// verifier insists on.
export async function quorumSet(
  ethers: any,
  networkHelpers: any,
  admin: any,
  count = 5,
  units = 1,
  token?: any,
) {
  const held = token ?? (await stakeToken(ethers, admin));
  const wallets = sortedByAddress(Array.from({ length: count }, () => ethers.Wallet.createRandom()));
  const vault = await stakeVaultWith(
    ethers, networkHelpers, admin, held,
    wallets.map((wallet) => ({ wallet, units })),
  );
  expect(await vault.totalBandwidth()).to.equal(BigInt(count * units));
  return { token: held, vault, wallets, total: count * units, quorum: quorumOf(count * units) };
}

// verifierOn deploys a verifier proxy that weighs one vault's stake.
export async function verifierOn(ethers: any, vault: any, admin: any, upgrader: any, pauser: any) {
  const impl = await ethers.deployContract("AttestationVerifier");
  const data = impl.interface.encodeFunctionData("initialize", [
    admin.address, upgrader.address, pauser.address, await vault.getAddress(),
  ]);
  const deployed = await ethers.deployContract("LinkisERC1967Proxy", [await impl.getAddress(), data]);
  return { impl, proxy: await ethers.getContractAt("AttestationVerifier", await deployed.getAddress()) };
}

// sortedByAddress puts holders in the strictly increasing order the verifier
// requires. Lowercase hex of equal length compares the same as the bytes do.
export function sortedByAddress<T extends { address: string }>(wallets: T[]): T[] {
  return [...wallets].sort((a, b) =>
    a.address.toLowerCase() < b.address.toLowerCase() ? -1
      : a.address.toLowerCase() > b.address.toLowerCase() ? 1 : 0);
}

// signed returns each wallet's signature over a digest, in signing order.
export function signed(wallets: any[], digest: string): string[] {
  return sortedByAddress(wallets).map((wallet) => wallet.signingKey.sign(digest).serialized);
}
