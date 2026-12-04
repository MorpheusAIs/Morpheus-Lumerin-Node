import { JsonRpcProvider } from 'ethers';
import * as fs from 'fs';

import {
  assertChain,
  buildCut,
  diamondAddress,
  loadFacets,
  preflight,
  target,
  targetName,
  verifyBytecode,
} from './cut-lib';

async function main() {
  const rpcUrl = process.env.RPC_URL ?? target().rpc;
  const facetsPath = process.env.FACETS ?? 'stage1-facets.json';
  const outPath = process.env.OUT ?? 'stage1-cut.json';

  const provider = new JsonRpcProvider(rpcUrl);

  // must be Base Sepolia
  await assertChain(provider);

  // load and validate facets file
  const facetsFile = loadFacets(facetsPath);

  // diamond from deploy config
  const diamond = diamondAddress();

  // before building the cut, verify on-chain bytecode matches local artifacts
  const verification = await verifyBytecode(provider, facetsFile);
  const mismatches = verification.filter((v) => !v.ok);
  if (mismatches.length > 0) {
    console.error('Bytecode verification failed for:');
    for (const m of mismatches) {
      console.error(`  ${m.name} at ${m.address}`);
    }
    process.exitCode = 3;
    return;
  }

  // build the cut (checks selector counts, duplicates, init selector)
  const cut = await buildCut({
    sessionRouter: facetsFile.sessionRouter,
    providerPayouts: facetsFile.providerPayouts,
    delegateStaking: facetsFile.delegateStaking,
    delegateStakingFunding: facetsFile.delegateStakingFunding,
  });

  // preflight: simulate diamondCut call via diamond's facetAddress
  const pf = await preflight(provider, diamond, cut.cuts);
  if (pf.problems.length > 0) {
    console.error('PREFLIGHT FAILED:');
    for (const p of pf.problems) {
      console.error(`  - ${p}`);
    }
    process.exitCode = 2;
    return;
  }

  const block = await provider.getBlockNumber();

  // human summary (lines the runbook tells the operator to check)
  console.log(`network=${targetName()} chainId=${target().chainId} block=${block} diamond=${diamond}`);
  console.log(
    `owner=${pf.owner} (${pf.ownerIsEOA ? 'EOA' : 'CONTRACT/Safe'})  legacyFacet=${pf.legacyFacet} (${pf.legacySelectorCount} selectors)`,
  );
  const actionNames = ['Add', 'Replace', 'Remove'];
  for (const c of cut.cuts) {
    console.log(`  ${actionNames[c.action]} @ ${c.facetAddress}  ${c.items.length} selectors  [${c.label}]`);
  }
  console.log(`init=${cut.initFacet} initData=${cut.initData}`);
  console.log('PREFLIGHT OK');

  // output JSON
  const out = {
    chainId: facetsFile.chainId,
    diamond,
    owner: pf.owner,
    preflightBlock: block,
    facets: {
      sessionRouter: facetsFile.sessionRouter,
      providerPayouts: facetsFile.providerPayouts,
      delegateStaking: facetsFile.delegateStaking,
      delegateStakingFunding: facetsFile.delegateStakingFunding,
      LinearDistributionIntervalDecrease: facetsFile.LinearDistributionIntervalDecrease,
    },
    legacyFacet: pf.legacyFacet,
    cut: cut.cuts.map((c) => ({
      label: c.label,
      facetAddress: c.facetAddress,
      action: c.action,
      selectors: c.items.map((i) => ({ selector: i.selector, sig: i.sig })),
    })),
    initFacet: cut.initFacet,
    initData: cut.initData,
    tx: {
      to: diamond,
      value: '0',
      data: cut.calldata,
    },
  };

  fs.writeFileSync(outPath, JSON.stringify(out, null, 2));
  console.log(`wrote ${outPath}  calldata bytes=${(cut.calldata.length - 2) / 2}`);

  // final reminder
  console.log('');
  console.log('IMPORTANT: This cut is forward-only and cannot be reversed.');
  console.log('The diamond upgrade is irreversible. Review the cut carefully');
  console.log('before sending it by the diamond owner.');
}

main().catch((e) => {
  console.error(e);
  process.exitCode = 1;
});
