// Read-only script: uses cut-lib to compare on-chain bytecode with local artifacts.
import hre from 'hardhat';

import { assertChain, loadFacets, verifyBytecode } from './cut-lib';

async function main() {
  const facetsPath = process.env.FACETS ?? 'stage1-facets.json';
  const provider = hre.ethers.provider;

  await assertChain(provider);
  const f = loadFacets(facetsPath);

  const results = await verifyBytecode(provider, f);

  let bad = 0;
  for (const r of results) {
    console.log(r.ok ? 'MATCH   ' : 'MISMATCH', r.name.padEnd(36), r.address);
    if (!r.ok) bad++;
  }
  if (bad) process.exitCode = 3;
}
main().catch((e) => {
  console.error(e);
  process.exitCode = 1;
});
