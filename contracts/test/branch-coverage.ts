import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

type Connection = { provider: { request: (request: { method: string; params?: unknown[] }) => Promise<unknown> } };
type Metadata = { schema: string; instrumentation: Record<string, { hits: number }> };

const enabled = process.env.LINKIS_SOLIDITY_BRANCH_COVERAGE === "1";
const coverageRoot = fileURLToPath(new URL("../coverage/", import.meta.url));
const metadataPath = path.join(coverageRoot, "branch-metadata.json");
const hitsPath = path.join(coverageRoot, `branch-hits-${process.pid}.json`);
const errorsPath = path.join(coverageRoot, "branch-trace-errors.json");
const metadata: Metadata | undefined = enabled ? JSON.parse(fs.readFileSync(metadataPath, "utf8")) : undefined;
const hashes = new Map<string, string>();
if (metadata) {
  for (const canonical of Object.keys(metadata.instrumentation)) {
    const short = canonical.slice(2).toLowerCase();
    const normalized = short.replace(/^0+/, "") || "0";
    hashes.set(short, canonical);
    hashes.set(normalized, canonical);
    hashes.set(short.padStart(64, "0"), canonical);
    hashes.set(short.padEnd(64, "0"), canonical);
  }
}
const traceErrors: string[] = [];

function recordStack(stack: unknown, seen: Set<string>) {
  if (!metadata || !Array.isArray(stack)) return;
  for (const raw of stack) {
    if (typeof raw !== "string") continue;
    const word = raw.toLowerCase().replace(/^0x/, "");
    const trimmed = word.replace(/^0+/, "") || "0";
    const canonical = hashes.get(word) ?? hashes.get(trimmed);
    if (canonical) seen.add(canonical);
  }
}

function recordTrace(trace: unknown) {
  if (!metadata || !trace || typeof trace !== "object") return;
  const logs = (trace as { structLogs?: Array<{ stack?: unknown }> }).structLogs;
  if (!Array.isArray(logs)) return;
  const seen = new Set<string>();
  for (const log of logs) recordStack(log.stack, seen);
  for (const canonical of seen) metadata.instrumentation[canonical].hits++;
}

function persist() {
  if (!metadata) return;
  fs.writeFileSync(hitsPath, JSON.stringify({ schema: "linkis-solidity-branch-hits/v1", instrumentation: metadata.instrumentation }), { mode: 0o600 });
  fs.writeFileSync(errorsPath, JSON.stringify({ schema: "linkis-solidity-branch-trace-errors/v1", errors: traceErrors }, null, 2), { mode: 0o600 });
}

async function capture(original: Connection["provider"]["request"], request: { method: string; params?: unknown[] }, result: unknown) {
  try {
    if ((request.method === "eth_sendTransaction" || request.method === "eth_sendRawTransaction") && typeof result === "string") {
      recordTrace(await original({ method: "debug_traceTransaction", params: [result, { disableMemory: true, disableStorage: true, disableStack: false }] }));
    } else if (request.method === "eth_call" || request.method === "eth_estimateGas") {
      const [transaction, block = "latest"] = request.params ?? [];
      recordTrace(await original({ method: "debug_traceCall", params: [transaction, block, { disableMemory: true, disableStorage: true, disableStack: false }] }));
    }
  } catch (error) {
    traceErrors.push(`${request.method}: ${error instanceof Error ? error.message : String(error)}`);
  }
  persist();
}

export function trackedConnection<T extends Connection>(connection: T): T {
  if (!enabled) return connection;
  const provider = connection.provider;
  const original = provider.request.bind(provider);
  provider.request = async (request) => {
    let result: unknown;
    try {
      result = await original(request);
    } catch (error) {
      await capture(original, request, undefined);
      throw error;
    }
    await capture(original, request, result);
    return result;
  };
  return connection;
}

process.on("exit", persist);
