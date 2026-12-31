import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { expect } from "chai";
import { network } from "hardhat";

import { trackedConnection } from "./branch-coverage.js";
import { addStake, quorumOf, sortedByAddress, stakeToken, stakeVaultWith, verifierOn } from "./stake-quorum.js";

// The other half of chain/cashout_vector_test.go.
//
// Everything else in this suite checks the contracts against signatures this
// file made up. That proves the contracts are self-consistent and says nothing
// about whether the layer one's idea of a cashout is the same as theirs -- and
// a bridge where each side is sure of itself is exactly how the live testnet
// came to accept nothing the chain produced. So here the layer one's own state
// machine is run, on the addresses and stakes written down on both sides, and
// the signature set it arrives at is given to the real RewardVault.
//
// The same four keys and stakes as chain/cashout_vector_test.go's vectorSeats.
const SEAT_KEYS = [
  "0x00000000000000000000000000000000000000000000000000000000000000a1",
  "0x00000000000000000000000000000000000000000000000000000000000000a2",
  "0x00000000000000000000000000000000000000000000000000000000000000a3",
  "0x00000000000000000000000000000000000000000000000000000000000000a4",
];
const SEAT_UNITS = [30, 25, 20, 15];
const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");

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

// runLayerOne drives the Go state machine to a claimable cashout against the
// contract that has just been deployed, and returns what it produced. The
// verifying contract's address is an input because EIP-712 binds the signature
// to it: a vector baked in advance would be a vector for some other vault.
function runLayerOne(destinationContract: string, chainId: bigint) {
  const out = path.join(fs.mkdtempSync(path.join(os.tmpdir(), "linkis-vector-")), "cashout.json");
  try {
    execFileSync("go", ["test", "./chain/", "-run", "TestCashoutVectorIsWhatTheContractWillCheck", "-count=1"], {
      cwd: REPO_ROOT,
      env: {
        ...process.env,
        LINKIS_CASHOUT_VECTOR_CONTRACT: destinationContract,
        LINKIS_CASHOUT_VECTOR_CHAIN_ID: chainId.toString(),
        LINKIS_CASHOUT_VECTOR_OUT: out,
      },
      stdio: ["ignore", "pipe", "pipe"],
    });
  } catch (error: any) {
    const detail = [error?.stdout?.toString(), error?.stderr?.toString()].filter(Boolean).join("\n");
    throw new Error(`the layer one did not produce a cashout vector:\n${detail || error?.message}`);
  }
  return JSON.parse(fs.readFileSync(out, "utf8"));
}

describe("layer one to layer two cashout", function () {
  this.timeout(180_000);

  async function fixture() {
    const connection = trackedConnection(await network.create());
    const { ethers, networkHelpers } = connection;
    const [admin, upgrader, pauser, remainder] = await ethers.getSigners();
    const seats = SEAT_KEYS.map((key) => new ethers.Wallet(key));

    // The stake is the voting set's stake and nothing else, so the contract's
    // denominator is the chain's: ninety units, quorum sixty-one on both
    // sides. Stake held by an account with no seat would raise this
    // contract's bar above the chain's, which is why the chain refuses to
    // attest in that case -- see claimable() in chain/apply_business.go.
    const stake = await stakeToken(ethers, admin);
    const stakeVault = await stakeVaultWith(ethers, networkHelpers, admin, stake,
      seats.map((wallet, index) => ({ wallet, units: SEAT_UNITS[index] })));
    expect(await stakeVault.totalBandwidth()).to.equal(90n);
    expect(quorumOf(90)).to.equal(61);
    const verifier = (await verifierOn(ethers, stakeVault, admin, upgrader, pauser)).proxy;

    const supply = ethers.parseEther("1000");
    const token = await ethers.deployContract("LinkisToken", [supply, admin.address, remainder.address]);
    const impl = await ethers.deployContract("RewardTreasury");
    const treasuryData = impl.interface.encodeFunctionData("initialize", [
      admin.address, upgrader.address, pauser.address, admin.address, await token.getAddress(), ethers.parseEther("400"),
    ]);
    const treasuryProxy = await ethers.deployContract("LinkisERC1967Proxy", [await impl.getAddress(), treasuryData]);
    const treasury = await ethers.getContractAt("RewardTreasury", await treasuryProxy.getAddress());

    const emissionImpl = await ethers.deployContract("EmissionController");
    const genesis = BigInt(await networkHelpers.time.latest()) - 4n * 365n * 86_400n;
    const emissionData = emissionImpl.interface.encodeFunctionData("initialize", [
      admin.address, upgrader.address, pauser.address, supply, genesis,
    ]);
    const emissionProxy = await ethers.deployContract("LinkisERC1967Proxy", [await emissionImpl.getAddress(), emissionData]);
    const emission = await ethers.getContractAt("EmissionController", await emissionProxy.getAddress());

    const vaultImpl = await ethers.deployContract("RewardVault");
    const vaultData = vaultImpl.interface.encodeFunctionData("initialize", [
      admin.address, upgrader.address, pauser.address, await token.getAddress(), await verifier.getAddress(),
    ]);
    const vaultProxy = await ethers.deployContract("LinkisERC1967Proxy", [await vaultImpl.getAddress(), vaultData]);
    const vault = await ethers.getContractAt("RewardVault", await vaultProxy.getAddress());

    await vault.connect(admin).configureRewardSource(await treasury.getAddress(), await emission.getAddress());
    await treasury.connect(admin).grantRole(await treasury.REWARD_ROOT_ROLE(), await vault.getAddress());
    await emission.connect(admin).grantRole(await emission.REWARD_DISTRIBUTOR_ROLE(), await vault.getAddress());
    await token.connect(admin).transfer(await treasury.getAddress(), ethers.parseEther("400"));

    const chainId = (await ethers.provider.getNetwork()).chainId;
    return { ethers, networkHelpers, admin, seats, stake, stakeVault, verifier, token, treasury, emission, vault, chainId };
  }

  it("executes the exact signature set the layer one produced, three seats of four", async function () {
    const { ethers, seats, stakeVault, token, treasury, emission, vault, chainId } = await fixture();
    const vectorAddress = await vault.getAddress();
    const vector = runLayerOne(vectorAddress, chainId);

    // The chain and this contract have to agree on who the seats are before
    // anything else can mean what it says.
    expect(vector.seats.map((seat: any) => seat.address.toLowerCase()))
      .to.deep.equal(sortedByAddress(seats.slice(0, 3)).map((wallet: any) => wallet.address.toLowerCase()));
    for (const seat of vector.seats) {
      expect(await stakeVault.bandwidthOf(seat.address)).to.equal(BigInt(seat.units));
    }
    expect(vector.stake_total).to.equal(90);
    expect(vector.quorum).to.equal(61);
    expect(vector.gathered).to.equal(75);
    expect(vector.claimable).to.equal(true);
    expect(vector.destination_contract.toLowerCase()).to.equal(vectorAddress.toLowerCase());
    expect(BigInt(vector.chain_id)).to.equal(chainId);

    const cashout = {
      protocolVersion: BigInt(vector.protocol_version),
      sourceNetworkId: BigInt(vector.source_network_id),
      sourceL1Height: BigInt(vector.source_l1_height),
      sourceAppHash: vector.source_app_hash,
      cashoutId: vector.cashout_id,
      recipient: vector.recipient,
      amount: BigInt(vector.amount),
      nonce: BigInt(vector.nonce),
      destinationChainId: chainId,
      destinationContract: vectorAddress,
      expiry: BigInt(vector.expiry_seconds),
    };

    // The digest is the first place the two encodings can disagree, and a
    // mismatch here is a quorum that never forms rather than an error that
    // names the encoding -- so it is asserted on its own before anything is
    // submitted.
    const domain = { name: "Linkis RewardVault", version: "1", chainId, verifyingContract: vectorAddress };
    expect(ethers.TypedDataEncoder.hash(domain, cashoutTypes, cashout)).to.equal(vector.digest);

    // Three signatures. A contract counting to four would refuse this, which
    // is what the live testnet does today.
    expect(vector.signatures.length).to.equal(3);
    expect(await vault.PROTOCOL_VERSION()).to.equal(cashout.protocolVersion);
    expect(await vault.SOURCE_NETWORK_ID()).to.equal(cashout.sourceNetworkId);

    const recipientBefore = await token.balanceOf(cashout.recipient);
    await expect(vault.execute(cashout, vector.signatures)).to.emit(vault, "CashoutExecuted");
    expect(await token.balanceOf(cashout.recipient)).to.equal(recipientBefore + cashout.amount);
    expect(await token.balanceOf(await vault.getAddress())).to.equal(0n);
    expect(await treasury.released()).to.equal(cashout.amount);
    expect(await emission.emitted()).to.equal(cashout.amount);
    expect(await vault.executed(cashout.cashoutId)).to.equal(true);
    expect(await vault.nonceUsed(cashout.nonce)).to.equal(true);
    await expect(vault.execute(cashout, vector.signatures)).to.be.revert(ethers);
  });

  it("refuses the same set once stake the seats do not hold has diluted it", async function () {
    const { ethers, networkHelpers, admin, stake, stakeVault, vault, chainId } = await fixture();
    const vector = runLayerOne(await vault.getAddress(), chainId);
    const cashout = {
      protocolVersion: BigInt(vector.protocol_version),
      sourceNetworkId: BigInt(vector.source_network_id),
      sourceL1Height: BigInt(vector.source_l1_height),
      sourceAppHash: vector.source_app_hash,
      cashoutId: vector.cashout_id,
      recipient: vector.recipient,
      amount: BigInt(vector.amount),
      nonce: BigInt(vector.nonce),
      destinationChainId: chainId,
      destinationContract: await vault.getAddress(),
      expiry: BigInt(vector.expiry_seconds),
    };

    // Sixty units in an account that holds no seat. The three seats still
    // carry 75, but the contract now divides by 150 and wants 101. This is
    // the case the chain detects for itself and refuses to attest -- the
    // Solidity half of claimable() in chain/apply_business.go -- and the
    // reason the layer one carries the staked total in its anchor.
    const outsider = new ethers.Wallet(`0x${"b7".repeat(32)}`);
    await addStake(ethers, networkHelpers, admin, stake, stakeVault, [{ wallet: outsider, units: 60 }]);
    expect(await stakeVault.totalBandwidth()).to.equal(150n);
    expect(quorumOf(150)).to.equal(101);
    await expect(vault.execute(cashout, vector.signatures))
      .to.be.revertedWithCustomError(vault, "ThresholdNotReached");
  });
});
