import path from "node:path";
import { fileURLToPath } from "node:url";

import { setMockCacheDir } from "@nomicfoundation/hardhat-utils/global-dir";

export function resolveHardhatCacheDirectory(moduleURL = import.meta.url) {
  if (typeof moduleURL !== "string" || !moduleURL.startsWith("file:")) throw new Error("cache bootstrap module URL must be a file URL");
  return path.resolve(path.dirname(fileURLToPath(moduleURL)), "../.cache/global");
}

export function configureHardhatCache({ cacheDirectory = resolveHardhatCacheDirectory(), setter = setMockCacheDir } = {}) {
  if (typeof cacheDirectory !== "string" || !path.isAbsolute(cacheDirectory) || cacheDirectory.includes("\0")) throw new Error("Hardhat cache directory must be an absolute path");
  if (typeof setter !== "function") throw new Error("Hardhat cache setter must be a function");
  setter(cacheDirectory);
  return cacheDirectory;
}

// This module is intentionally loaded with Node's --import flag. The only import
// side effect is configuring Hardhat's cache; all path and setter logic is exported.
export const configuredHardhatCacheDirectory = configureHardhatCache();
