/** Reads one text or Office file, away from the page. read-attachment.js ends it if it takes too long. */
import { extract } from "./attachment-core.js";

self.onmessage = async ({ data: { name, bytes, limit } }) => {
  try {
    self.postMessage({ done: await extract(name, bytes, limit) });
  } catch (problem) {
    self.postMessage({ failed: { code: problem?.code ?? "broken", message: problem?.code ? problem.message : "The file could not be read." } });
  }
};
