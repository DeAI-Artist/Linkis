import { createLinkisModule } from "./Linkis.js";

// The default production graph contains no TestFaucet contract. The deploy
// wrapper selects LinkisStellaWithFaucet.ts only after an explicit, validated
// ENABLE_STELLA_TEST_FAUCET=true preflight.
export default createLinkisModule("LinkisStella", "stella", false);
