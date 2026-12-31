import { FutureType, type IgnitionModule } from "@nomicfoundation/ignition-core";
import { expect } from "chai";

import LinkisStella from "../ignition/modules/LinkisStella.js";
import LinkisStellaWithFaucet from "../ignition/modules/LinkisStellaWithFaucet.js";


function futureIDs(module: IgnitionModule) {
  return [...module.futures].map((future) => future.id).sort();
}

describe("Stella Ignition graph structure", function () {
  it("keeps the production graph faucet-free and binds external governance with contractAt", function () {
    expect(LinkisStella.id).to.equal("LinkisStella");
    expect(Object.keys(LinkisStella.results)).not.to.include("faucet");
    expect(futureIDs(LinkisStella).some((id) => id.includes("TestFaucet") || id.includes("FundTestFaucet"))).to.equal(false);

    for (const result of [
      LinkisStella.results.upgradeMultisig,
      LinkisStella.results.executorMultisig,
      LinkisStella.results.emergencyPauseMultisig,
      LinkisStella.results.governanceTimelock,
    ]) {
      expect(result.type).to.equal(FutureType.NAMED_ARTIFACT_CONTRACT_AT);
    }
    expect([...LinkisStella.futures].every((future) => future.module.id === "LinkisStella")).to.equal(true);
  });

  it("adds only the explicitly opted-in faucet deployment, governance, and funding futures", function () {
    expect(LinkisStellaWithFaucet.id).to.equal("LinkisStella");
    expect(Object.keys(LinkisStellaWithFaucet.results).sort()).to.deep.equal([...Object.keys(LinkisStella.results), "faucet"].sort());

    const disabled = futureIDs(LinkisStella);
    const enabled = futureIDs(LinkisStellaWithFaucet);
    const enabledCore = enabled.filter((id) => !id.includes("TestFaucet") && !id.includes("FundTestFaucet"));
    expect(enabledCore).to.deep.equal(disabled);
    const additions = new Set(enabled.filter((id) => !enabledCore.includes(id)));
    for (const id of [
      "LinkisStella#TestFaucetImplementation",
      "LinkisStella#TestFaucetInitializationData",
      "LinkisStella#TestFaucetProxy",
      "LinkisStella#TestFaucet",
      "LinkisStella#TestFaucetGrantTimelockAdmin",
      "LinkisStella#TestFaucetGrantTimelockUpgrader",
      "LinkisStella#TestFaucetGrantEmergencyPauser",
      "LinkisStella#FundTestFaucet",
    ]) {
      expect(additions.has(id), id).to.equal(true);
    }
    expect([...additions].every((id) => id.includes("TestFaucet") || id.includes("FundTestFaucet"))).to.equal(true);
  });
});
