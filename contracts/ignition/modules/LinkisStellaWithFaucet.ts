import { createLinkisModule } from "./Linkis.js";

// This graph is selected only by the fail-closed Stella deployment wrapper
// after ENABLE_STELLA_TEST_FAUCET=true and non-zero funding are validated.
// It intentionally keeps the same module ID and parameter namespace as the
// default Stella graph; only one graph may be selected for a deployment ID.
export default createLinkisModule("LinkisStella", "stella", true);
