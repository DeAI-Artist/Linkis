import { buildModule } from "@nomicfoundation/hardhat-ignition/modules";
import { encodeBytes32String, id } from "ethers";

export function createLinkisModule(
  moduleName = "Linkis",
  profile: "local" | "stella" = "local",
  deployTestFaucet = profile === "local",
) {
  return buildModule(moduleName, (m) => {
  const production = profile === "stella";
  const bootstrapAdmin = m.getAccount(0);
  const manager = production ? m.getParameter("treasuryAdminAddress") : m.getAccount(3);
  // Local deployments generate a dedicated bandwidth-operator key. Keep the
  // account-4 fallback for isolated tests, but honor the generated parameter
  // in both profiles so the live Gateway operator receives the on-chain role.
  // Stella must not carry the fallback at all: m.getAccount is evaluated while
  // the module is built, so an unused default still fails validation against a
  // network that exposes only the deployer signer.
  const observer = production ? m.getParameter("stakeObserverAddress") : m.getParameter("stakeObserverAddress", m.getAccount(4));
  // RELAYER_ROLE is an observable governance registry marker only. The
  // contracts intentionally keep quorum-authorized submissions permissionless.
  const relayer = production ? m.getParameter("relayerAddress") : m.getParameter("relayerAddress", m.getAccount(5));
  const owners = production ? [] : [m.getAccount(0), m.getAccount(1), m.getAccount(2), m.getAccount(3), m.getAccount(4)];

  // The local profile deploys clearly marked development councils. Stella
  // binds independently operated governance addresses supplied in the signed
  // deployment plan and never deploys a development multisig.
  const upgradeMultisig = production
    ? m.contractAt("DevelopmentMultisig", m.getParameter("upgradeMultisigAddress"), { id: "UpgradeMultisig" })
    : m.contract("DevelopmentMultisig", [owners], { id: "UpgradeMultisig" });
  const executorMultisig = production
    ? m.contractAt("DevelopmentMultisig", m.getParameter("governanceExecutorAddress"), { id: "GovernanceExecutorMultisig" })
    : m.contract("DevelopmentMultisig", [owners], { id: "GovernanceExecutorMultisig" });
  const emergencyPauseMultisig = production
    ? m.contractAt("DevelopmentMultisig", m.getParameter("emergencyPauseMultisigAddress"), { id: "EmergencyPauseMultisig" })
    : m.contract("DevelopmentMultisig", [owners], { id: "EmergencyPauseMultisig" });
  const governanceTimelock = production
    ? m.contractAt("LinkisTimelock", m.getParameter("governanceTimelockAddress"), { id: "GovernanceTimelock" })
    : m.contract(
      "LinkisTimelock",
      [m.getParameter("timelockDelay", 3600n), [upgradeMultisig], [executorMultisig], bootstrapAdmin],
      { id: "GovernanceTimelock" },
    );

  // Same constraint as the operator parameters above: the account fallbacks are
  // isolated-test conveniences and are omitted entirely on Stella, which always
  // receives five preflight-validated coordinator addresses.
  const coordinatorAddresses = [0, 1, 2, 3, 4].map(index =>
    production
      ? m.getParameter(`coordinator${index}Address`)
      : m.getParameter(`coordinator${index}Address`, m.getAccount(index)),
  );
  const sourceNetworkId = m.getParameter("sourceNetworkId", 666n);
  const totalSupply = m.getParameter("totalSupply", 10n ** 27n);
  const remainderDistributionAddress = m.getParameter("remainderDistributionAddress", bootstrapAdmin);
  const rewardCap = m.getParameter("rewardCap", 4n * 10n ** 26n);
  const genesis = m.getParameter("genesisTime", 1_700_000_000n);
  const minimumProviderBond = m.getParameter("minimumProviderBond", 5_000n * 10n ** 18n);
  // The most a day pays a provider, of its bond and its locked rewards.
  const dailyReturnBps = m.getParameter("dailyReturnBps", 100n);
  const faucetFunding = m.getParameter("faucetFunding", 10n ** 24n);

  const implementation = (name: string) => m.contract(name, [], { id: `${name}Implementation` });
  const initializedProxy = (name: string, implementationFuture: any, initializer: string, args: any[], after: any[] = []) => {
    const data = m.encodeFunctionCall(implementationFuture, initializer, args, { id: `${name}InitializationData` });
    const proxy = m.contract("LinkisERC1967Proxy", [implementationFuture, data], { id: `${name}Proxy`, after });
    return { proxy, contract: m.contractAt(name, proxy, { id: name }) };
  };

  const addressRegistryImpl = implementation("AddressRegistry");
  const addressRegistryDeployment = initializedProxy("AddressRegistry", addressRegistryImpl, "initialize", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin]);
  const addressRegistry = addressRegistryDeployment.contract;

  const coordinatorRegistryImpl = implementation("CoordinatorRegistry");
  const coordinatorRegistryDeployment = initializedProxy("CoordinatorRegistry", coordinatorRegistryImpl, "initialize", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, coordinatorAddresses]);
  const coordinatorRegistry = coordinatorRegistryDeployment.contract;

  const providerRegistryImpl = implementation("ProviderRegistry");
  const providerRegistryDeployment = initializedProxy("ProviderRegistry", providerRegistryImpl, "initialize", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, manager]);
  const providerRegistry = providerRegistryDeployment.contract;

  const serviceRegistryImpl = implementation("ServiceRegistry");
  const serviceRegistryDeployment = initializedProxy("ServiceRegistry", serviceRegistryImpl, "initialize", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, manager]);
  const serviceRegistry = serviceRegistryDeployment.contract;

  const textGenerationPolicyImpl = implementation("TextGenerationPolicy");
  const textGenerationPolicyDeployment = initializedProxy("TextGenerationPolicy", textGenerationPolicyImpl, "initialize", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, 1n]);
  const textGenerationPolicy = textGenerationPolicyDeployment.contract;

  // The proxy is initialized in its constructor. Token binding is a protected,
  // one-shot second phase because LinkisToken allocates 40% to this proxy.
  const rewardTreasuryImpl = implementation("RewardTreasury");
  const rewardTreasuryDeployment = initializedProxy("RewardTreasury", rewardTreasuryImpl, "initializeBootstrap", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, rewardCap]);
  const rewardTreasury = rewardTreasuryDeployment.contract;
  // Genesis always assigns the complete non-reward 60% allocation to the
  // configured remainder principal. Only the optional test Faucet may consume
  // that allocation; both batch and individual rewards remain inside the
  // shared 40% RewardTreasury/EmissionController boundary.
  const token = m.contract("LinkisToken", [totalSupply, rewardTreasuryDeployment.proxy, remainderDistributionAddress]);
  const configureTreasuryToken = m.call(rewardTreasury, "configureToken", [token], { id: "ConfigureTreasuryToken" });

  const stakeVaultImpl = implementation("StakeVault");
  const stakeVaultDeployment = initializedProxy("StakeVault", stakeVaultImpl, "initialize", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, token]);
  const stakeVault = stakeVaultDeployment.contract;

  const bandwidthManagerImpl = implementation("BandwidthManager");
  const bandwidthManagerDeployment = initializedProxy("BandwidthManager", bandwidthManagerImpl, "initialize", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, observer, stakeVault]);
  const bandwidthManager = bandwidthManagerDeployment.contract;

  // The bandwidth receipt escrows LINKIS and mints a 1:1 transfer-gated claim
  // on it. Its reservation role goes straight to the external observer rather
  // than to BandwidthManager: that manager is typed against StakeVault and
  // cannot drive this contract, so routing the role through it would be a
  // grant nothing could ever exercise. Governance can hand the role to a
  // manager contract later without moving a single token.
  const bandwidthTokenImpl = implementation("BandwidthToken");
  const bandwidthTokenDeployment = initializedProxy("BandwidthToken", bandwidthTokenImpl, "initialize", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, observer, token]);
  const bandwidthToken = bandwidthTokenDeployment.contract;

  const emissionControllerImpl = implementation("EmissionController");
  const emissionControllerDeployment = initializedProxy("EmissionController", emissionControllerImpl, "initialize", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, totalSupply, genesis]);
  const emissionController = emissionControllerDeployment.contract;

  const attestationVerifierImpl = implementation("AttestationVerifier");
  const attestationVerifierDeployment = initializedProxy("AttestationVerifier", attestationVerifierImpl, "initialize", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, stakeVault]);
  const attestationVerifier = attestationVerifierDeployment.contract;

  const rewardAccountsImpl = implementation("RewardAccounts");
  const rewardAccountsDeployment = initializedProxy("RewardAccounts", rewardAccountsImpl, "initialize", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, token]);
  const rewardAccounts = rewardAccountsDeployment.contract;

  const rewardVaultImpl = implementation("RewardVault");
  const rewardVaultDeployment = initializedProxy("RewardVault", rewardVaultImpl, "initialize", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, token, attestationVerifier]);
  const rewardVault = rewardVaultDeployment.contract;
  const configureRewardVaultSource = m.call(rewardVault, "configureRewardSource", [rewardTreasury, emissionController], {
    id: "ConfigureRewardVaultSource",
    after: [configureTreasuryToken],
  });

  const rewardDistributorImpl = implementation("RewardDistributorV1");
  const rewardDistributorDeployment = initializedProxy("RewardDistributorV1", rewardDistributorImpl, "initialize", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, rewardTreasury, emissionController, rewardAccounts], [configureTreasuryToken]);
  const rewardDistributor = rewardDistributorDeployment.contract;

  const rewardRootManagerImpl = implementation("RewardRootManager");
  const rewardRootManagerDeployment = initializedProxy("RewardRootManager", rewardRootManagerImpl, "initializeWithDistributor", [bootstrapAdmin, bootstrapAdmin, bootstrapAdmin, sourceNetworkId, attestationVerifier, rewardDistributor]);
  const rewardRootManager = rewardRootManagerDeployment.contract;

  // Providers lock LINKIS in the registry itself, and may only offer services
  // the network has registered. Three exist from the start, weighted by what
  // one provision of each costs to serve.
  const configureStaking = m.call(providerRegistry, "configureStaking", [token, serviceRegistry, minimumProviderBond], { id: "ConfigureProviderStaking" });
  const registered: any[] = [];
  for (const [name, weight] of [["chat", 1n], ["image", 10n], ["video", 100n]] as const) {
    registered.push(m.call(serviceRegistry, "registerService", [encodeBytes32String(name), id(`linkis/${name}/v1`), weight], {
      id: `RegisterService_${name}`, after: registered.slice(-1),
    }));
  }
  const rewardFunction = m.contract("ServiceWeightReward", [serviceRegistry, dailyReturnBps], { after: registered });
  const setRewardFunction = m.call(rewardRootManager, "setRewardFunction", [rewardFunction], { id: "SetRewardFunction" });
  // What a provider has at stake is its bond and its locked rewards: they bound
  // what it is paid, and a fine is taken from them.
  const setProviders = m.call(rewardRootManager, "setProviders", [providerRegistry], { id: "SetRewardProviders" });
  const configureRewards = m.call(providerRegistry, "configureRewards", [rewardAccounts], { id: "ConfigureProviderRewards" });
  const configurePenalties = m.call(providerRegistry, "configurePenalties", [attestationVerifier, rewardTreasury], { id: "ConfigureProviderPenalties" });

  // Ignition parameters are Futures, so they cannot safely decide whether a
  // contract exists in the deployment graph. The wrapper selects one of two
  // static Stella modules after preflight. An enabled Faucet is a governed UUPS
  // business contract; the disabled Stella graph creates no Faucet Future.
  let faucet: any;
  if (deployTestFaucet) {
    const faucetImpl = implementation("TestFaucet");
    const faucetDeployment = initializedProxy("TestFaucet", faucetImpl, "initialize", [
      bootstrapAdmin,
      bootstrapAdmin,
      bootstrapAdmin,
      token,
      m.getParameter("faucetMaxClaim", 10n ** 21n),
      m.getParameter("enableFaucet", true),
    ]);
    faucet = faucetDeployment.contract;
  }

  const roleSetup: any[] = [configureTreasuryToken, configureRewardVaultSource, configureStaking, setRewardFunction, setProviders, configureRewards, configurePenalties, ...registered];
  const grantAndRevoke = (contract: any, roleFunction: string, grantee: any, id: string) => {
    const role = m.staticCall(contract, roleFunction, [], 0, { id: `${id}Role` });
    const grant = m.call(contract, "grantRole", [role, grantee], { id: `Grant${id}`, after: [...roleSetup] });
    const remove = m.call(contract, "revokeRole", [role, bootstrapAdmin], { id: `RevokeBootstrap${id}`, after: [grant] });
    roleSetup.push(remove);
  };

  grantAndRevoke(stakeVault, "STAKE_OBSERVER_ROLE", bandwidthManager, "StakeObserver");
  grantAndRevoke(rewardTreasury, "REWARD_ROOT_ROLE", rewardDistributor, "TreasuryDistributor");
  const vaultTreasuryRole = m.staticCall(rewardTreasury, "REWARD_ROOT_ROLE", [], 0, { id: "RewardVaultTreasuryRole" });
  const grantVaultTreasury = m.call(rewardTreasury, "grantRole", [vaultTreasuryRole, rewardVault], {
    id: "GrantRewardVaultTreasury",
    after: [...roleSetup],
  });
  roleSetup.push(grantVaultTreasury);
  grantAndRevoke(emissionController, "REWARD_DISTRIBUTOR_ROLE", rewardDistributor, "EmissionDistributor");
  const vaultEmissionRole = m.staticCall(emissionController, "REWARD_DISTRIBUTOR_ROLE", [], 0, { id: "RewardVaultEmissionRole" });
  const grantVaultEmission = m.call(emissionController, "grantRole", [vaultEmissionRole, rewardVault], {
    id: "GrantRewardVaultEmission",
    after: [...roleSetup],
  });
  roleSetup.push(grantVaultEmission);
  // Publishing an epoch sets its budget aside, and only publishing does.
  const epochBudgetRole = m.staticCall(emissionController, "EPOCH_BUDGET_ROLE", [], 0, { id: "EpochBudgetRole" });
  roleSetup.push(m.call(emissionController, "grantRole", [epochBudgetRole, rewardRootManager], {
    id: "GrantEpochBudget",
    after: [...roleSetup],
  }));
  grantAndRevoke(rewardAccounts, "CREDIT_ROLE", rewardDistributor, "AccountsDistributor");
  const forfeitRole = m.staticCall(rewardAccounts, "FORFEIT_ROLE", [], 0, { id: "ForfeitRole" });
  roleSetup.push(m.call(rewardAccounts, "grantRole", [forfeitRole, providerRegistry], {
    id: "GrantProviderForfeit",
    after: [...roleSetup],
  }));
  grantAndRevoke(rewardDistributor, "REWARD_ROOT_ROLE", rewardRootManager, "RootManager");

  const rootRelayerRole = m.staticCall(rewardRootManager, "RELAYER_ROLE", [], 0, { id: "RewardRootManagerRelayerRole" });
  const grantRootRelayer = m.call(rewardRootManager, "grantRole", [rootRelayerRole, relayer], {
    id: "GrantRewardRootManagerRelayer",
    after: [...roleSetup],
  });
  roleSetup.push(grantRootRelayer);
  const vaultRelayerRole = m.staticCall(rewardVault, "RELAYER_ROLE", [], 0, { id: "RewardVaultRelayerRole" });
  const grantVaultRelayer = m.call(rewardVault, "grantRole", [vaultRelayerRole, relayer], {
    id: "GrantRewardVaultRelayer",
    after: [...roleSetup],
  });
  roleSetup.push(grantVaultRelayer);

  const governed: Array<readonly [string, any]> = [
    ["AddressRegistry", addressRegistry], ["CoordinatorRegistry", coordinatorRegistry],
    ["ProviderRegistry", providerRegistry], ["ServiceRegistry", serviceRegistry],
    ["StakeVault", stakeVault], ["BandwidthManager", bandwidthManager],
    ["BandwidthToken", bandwidthToken],
    ["TextGenerationPolicy", textGenerationPolicy], ["RewardTreasury", rewardTreasury],
    ["EmissionController", emissionController], ["RewardRootManager", rewardRootManager],
    ["RewardDistributorV1", rewardDistributor], ["RewardAccounts", rewardAccounts],
    ["AttestationVerifier", attestationVerifier], ["RewardVault", rewardVault],
  ];
  if (faucet !== undefined) governed.push(["TestFaucet", faucet]);

  const handoffs: any[] = [];
  for (const [name, contract] of governed) {
    const adminRole = m.staticCall(contract, "DEFAULT_ADMIN_ROLE", [], 0, { id: `${name}AdminRole` });
    const upgraderRole = m.staticCall(contract, "UPGRADER_ROLE", [], 0, { id: `${name}UpgraderRole` });
    const pauserRole = m.staticCall(contract, "PAUSER_ROLE", [], 0, { id: `${name}PauserRole` });
    const grantAdmin = m.call(contract, "grantRole", [adminRole, governanceTimelock], { id: `${name}GrantTimelockAdmin`, after: [...roleSetup] });
    const grantUpgrader = m.call(contract, "grantRole", [upgraderRole, governanceTimelock], { id: `${name}GrantTimelockUpgrader`, after: [grantAdmin] });
    const grantPauser = m.call(contract, "grantRole", [pauserRole, emergencyPauseMultisig], { id: `${name}GrantEmergencyPauser`, after: [grantUpgrader] });
    const revokePauser = m.call(contract, "revokeRole", [pauserRole, bootstrapAdmin], { id: `${name}RevokeBootstrapPauser`, after: [grantPauser] });
    const revokeUpgrader = m.call(contract, "revokeRole", [upgraderRole, bootstrapAdmin], { id: `${name}RevokeBootstrapUpgrader`, after: [revokePauser] });
    const revokeAdmin = m.call(contract, "revokeRole", [adminRole, bootstrapAdmin], { id: `${name}RevokeBootstrapAdmin`, after: [revokeUpgrader] });
    handoffs.push(revokeAdmin);
  }

  if (!production) {
    const timelockAdminRole = m.staticCall(governanceTimelock, "DEFAULT_ADMIN_ROLE", [], 0, { id: "TimelockAdminRole" });
    m.call(governanceTimelock, "renounceRole", [timelockAdminRole, bootstrapAdmin], { id: "RenounceTimelockBootstrapAdmin", after: handoffs });
  }

  if (faucet !== undefined) {
    m.call(token, "transfer", [faucet, faucetFunding], { id: "FundTestFaucet" });
  }

  const deployment = {
    token, governanceTimelock, upgradeMultisig, executorMultisig, emergencyPauseMultisig,
    addressRegistry, coordinatorRegistry, providerRegistry, serviceRegistry, stakeVault, bandwidthManager,
    bandwidthToken,
    textGenerationPolicy, rewardTreasury, emissionController, rewardDistributor, rewardRootManager,
    rewardAccounts, rewardFunction, attestationVerifier, rewardVault,
  };
  return faucet === undefined ? deployment : { ...deployment, faucet };
  });
}

export default createLinkisModule();
