import { defineConfig, configVariable } from "hardhat/config";
import hardhatToolboxMochaEthers from "@nomicfoundation/hardhat-toolbox-mocha-ethers";

const stellaChainIDRaw = process.env.STELLA_EVM_CHAIN_ID || "";
const stellaChainID = stellaChainIDRaw === "" ? undefined : Number(stellaChainIDRaw);
if (stellaChainID !== undefined && (!Number.isSafeInteger(stellaChainID) || stellaChainID <= 0)) throw new Error("STELLA_EVM_CHAIN_ID must be a positive safe integer");
const explorerURL = process.env.STELLA_EVM_EXPLORER_URL || "";
const explorerAPIURL = process.env.STELLA_EVM_EXPLORER_API_URL || explorerURL;
const explorerVerificationEnabled = Boolean(process.env.STELLA_EVM_EXPLORER_API_KEY);
const branchCoverage = process.env.LINKIS_SOLIDITY_BRANCH_COVERAGE === "1";
const ephemeralNodeRuntimeRaw = process.env.LINKIS_HARDHAT_NODE_EPHEMERAL || "";
if (!["", "0", "1"].includes(ephemeralNodeRuntimeRaw)) throw new Error("LINKIS_HARDHAT_NODE_EPHEMERAL must be 0 or 1");
const ephemeralNodeRuntime = ephemeralNodeRuntimeRaw === "1";
if (ephemeralNodeRuntime && branchCoverage) throw new Error("LINKIS_HARDHAT_NODE_EPHEMERAL and LINKIS_SOLIDITY_BRANCH_COVERAGE are mutually exclusive");
const hardhatPaths = ephemeralNodeRuntime
  ? { cache: "/tmp/hardhat-cache", artifacts: "/tmp/hardhat-artifacts" }
  : branchCoverage
    ? { sources: "./.coverage-contracts", cache: "./.coverage-cache", artifacts: "./.coverage-artifacts" }
    : {};

const compilerOutputs = [
  "abi",
  "evm.bytecode.linkReferences",
  "evm.bytecode.object",
  "evm.bytecode.opcodes",
  "evm.bytecode.sourceMap",
  "evm.deployedBytecode.immutableReferences",
  "evm.deployedBytecode.linkReferences",
  "evm.deployedBytecode.object",
  "evm.deployedBytecode.opcodes",
  "evm.deployedBytecode.sourceMap",
  "evm.methodIdentifiers",
  "storageLayout",
];

export default defineConfig({
  plugins: [hardhatToolboxMochaEthers],
  solidity: {
    version: "0.8.28",
    settings: {
      optimizer: { enabled: !branchCoverage, runs: 200 },
      outputSelection: { "*": { "": ["ast"], "*": compilerOutputs } },
    },
  },
  paths: hardhatPaths,
  networks: {
    hardhatMainnet: { type: "edr-simulated", chainType: "l1", chainId: 31337, ...(branchCoverage ? { allowUnlimitedContractSize: true, blockGasLimit: 0x1fffffffffffff } : {}) },
    local: { type: "http", chainType: "l1", url: "http://127.0.0.1:8545" },
    stella: { type: "http", chainType: "l1", url: configVariable("STELLA_EVM_RPC_URL"), accounts: [configVariable("STELLA_EVM_DEPLOYER_KEY")], ...(stellaChainID === undefined ? {} : { chainId: stellaChainID }) },
    stellaVerify: { type: "http", chainType: "l1", url: configVariable("STELLA_EVM_RPC_URL"), ...(stellaChainID === undefined ? {} : { chainId: stellaChainID }) }
  },
  chainDescriptors: stellaChainID === undefined || explorerURL === "" ? {} : {
    [stellaChainID]: { name: "stella-evm", chainType: "l1", blockExplorers: { etherscan: { name: "Stella EVM Explorer", url: explorerURL, apiUrl: explorerAPIURL } } }
  },
  verify: {
    blockscout: { enabled: false },
    sourcify: { enabled: false },
    etherscan: explorerVerificationEnabled ? { enabled: true, apiKey: configVariable("STELLA_EVM_EXPLORER_API_KEY") } : { enabled: false }
  },
  test: { mocha: { timeout: branchCoverage ? 180_000 : 30_000 } }
});
