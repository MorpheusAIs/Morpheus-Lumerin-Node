// Fork rehearsal of the Stage 1 cut against LIVE Base Sepolia state (STAGE1_NETWORK=base_mainnet: Base mainnet state) on a local fork. Sends no real transactions.
//   anvil --fork-url https://sepolia.base.org --port 8546 &
//   npx hardhat --config hardhat.stage1.config.ts run scripts/stage1/fork-rehearsal.ts --network localfork
// Refuses to run on the real network.
import { Interface } from 'ethers';
import hre from 'hardhat';

import { assertChain, buildCut, diamondAddress, preflight, runPostcheck, selectorSets } from './cut-lib';

const DIAMOND = diamondAddress();
async function main() {
  const { ethers } = hre;
  // Only the in-process fork or the local anvil fork; never the real network.
  if (hre.network.name !== 'hardhat' && hre.network.name !== 'localfork')
    throw new Error('rehearsal must run on a fork (--network localfork), not the real network');
  await assertChain(ethers.provider);
  const [dep] = await ethers.getSigners();
  const net = await ethers.provider.getNetwork();
  console.log('forked chainId', net.chainId, 'block', await ethers.provider.getBlockNumber());
  const deploy = async (n: string, libs?: any) => {
    const c = await (await ethers.getContractFactory(n, libs ? { libraries: libs } : {})).connect(dep).deploy();
    await c.waitForDeployment();
    return c.getAddress();
  };
  const ldid = await deploy('LinearDistributionIntervalDecrease');
  const libs = { LinearDistributionIntervalDecrease: ldid };
  const facets = {
    sessionRouter: await deploy('SessionRouter', libs),
    providerPayouts: await deploy('ProviderPayouts', libs),
    delegateStaking: await deploy('DelegateStaking', libs),
    delegateStakingFunding: await deploy('DelegateStakingFunding'),
  };
  console.log(facets);
  const cut = await buildCut(facets);
  const pf = await preflight(ethers.provider, DIAMOND, cut.cuts);
  console.log(
    'owner',
    pf.owner,
    pf.ownerIsEOA ? 'EOA' : 'contract',
    '| legacy facet',
    pf.legacyFacet,
    pf.legacySelectorCount,
    'selectors | live facets before:',
    pf.facets.length,
  );
  for (const f of pf.facets) console.log('  live facet', f.facetAddress, f.functionSelectors.length);
  console.log('preflight problems:', pf.problems);
  if (pf.problems.length) {
    process.exitCode = 2;
  }

  const sets = await selectorSets();
  const legacyI = new Interface((await hre.artifacts.readArtifact('ISessionRouterLegacy')).abi);
  const call = async (i: Interface, fn: string, args: any[] = []) =>
    i.decodeFunctionResult(fn, await ethers.provider.call({ to: DIAMOND, data: i.encodeFunctionData(fn, args) }));
  const snap = async () => {
    const o: any = {};
    for (const fn of [
      'getTotalSessions',
      'getProvidersTotalClaimed',
      'getFundingAccount',
      'getMaxSessionDuration',
      'getPools',
    ]) {
      try {
        o[fn] = (await call(legacyI, fn)).toString();
      } catch (e: any) {
        o[fn] = 'ERR ' + (e.shortMessage ?? e.message);
      }
    }
    for (const fn of ['getTodaysBudget', 'totalMORSupply', 'startOfTheDay']) {
      try {
        o[fn] = (await call(legacyI, fn, [1_800_000_000])).toString();
      } catch (e: any) {
        o[fn] = 'ERR ' + (e.shortMessage ?? e.message);
      }
    }
    return o;
  };
  console.log('--- postcheck BEFORE cut (negative control, must fail):');
  await runPostcheck(ethers.provider, DIAMOND, facets);
  const before = await snap();
  console.log('BEFORE', before);
  if (pf.problems.length) return;

  await hre.network.provider.send('hardhat_impersonateAccount', [pf.owner]);
  await hre.network.provider.send('hardhat_setBalance', [pf.owner, '0x56BC75E2D63100000']);
  const owner = await ethers.getSigner(pf.owner);
  const tx = await owner.sendTransaction({ to: DIAMOND, data: cut.calldata });
  const rc = await tx.wait();
  console.log(
    'CUT tx ok, gasUsed',
    rc!.gasUsed.toString(),
    'status',
    rc!.status,
    'calldata bytes',
    (cut.calldata.length - 2) / 2,
  );

  console.log('--- postcheck AFTER cut:');
  if (!(await runPostcheck(ethers.provider, DIAMOND, facets))) process.exitCode = 5;
  const after = await snap();
  console.log('AFTER ', JSON.stringify(before) === JSON.stringify(after) ? '(identical to BEFORE)' : after);

  const loupe = new Interface([
    'function facets() view returns ((address facetAddress, bytes4[] functionSelectors)[])',
  ]);
  const liveFacets = loupe.decodeFunctionResult(
    'facets',
    await ethers.provider.call({ to: DIAMOND, data: loupe.encodeFunctionData('facets') }),
  )[0];
  const m = new Map<string, string>();
  for (const f of liveFacets) for (const s of f.functionSelectors) m.set(s, f.facetAddress);
  let routeBad = 0,
    total = 0;
  for (const c of cut.cuts)
    for (const it of c.items) {
      total++;
      if (m.get(it.selector)?.toLowerCase() !== c.facetAddress.toLowerCase()) {
        routeBad++;
        console.log('ROUTE MISMATCH', it.sig);
      }
    }
  console.log(
    `routing: ${total - routeBad}/${total} selectors resolve to intended facets; facet count now ${liveFacets.length}; legacy facet still present: ${liveFacets.some((f: any) => f.facetAddress === pf.legacyFacet)}`,
  );
  for (const f of liveFacets) console.log('  facet after', f.facetAddress, f.functionSelectors.length);

  const P = sets.payoutsIface;
  const dsf = new Interface((await hre.artifacts.readArtifact('DelegateStakingFunding')).abi);
  const R = async (i: Interface, fn: string, args: any[] = []) => {
    try {
      return i
        .decodeFunctionResult(fn, await ethers.provider.call({ to: DIAMOND, data: i.encodeFunctionData(fn, args) }))
        .toString();
    } catch (e: any) {
      return 'REVERT ' + (e.shortMessage ?? e.message);
    }
  };
  console.log('getProviderLifetimeClaimed(dep):', await R(P, 'getProviderLifetimeClaimed', [dep.address]));
  console.log('getPendingProviderClaims:', await R(P, 'getPendingProviderClaims'));
  console.log('getPayoutTarget(dep):', await R(P, 'getPayoutTarget', [dep.address]));
  console.log('getDelegateStakingParameters:', await R(dsf, 'getDelegateStakingParameters'));
  console.log('getDelegateStakingLimits:', await R(dsf, 'getDelegateStakingLimits'));
  try {
    await ethers.provider.call({ to: DIAMOND, from: pf.owner, data: P.encodeFunctionData('__ProviderPayouts_init') });
    console.log('INIT REPLAY did NOT revert (BAD)');
    process.exitCode = 4;
  } catch {
    console.log('init replay reverts as expected');
  }
  const sendP = new ethers.Contract(DIAMOND, P.fragments, dep) as any;
  await (await sendP.setPayoutTarget(dep.address, '0x000000000000000000000000000000000000dEaD')).wait();
  console.log('after setPayoutTarget -> getPayoutTarget:', await R(P, 'getPayoutTarget', [dep.address]));
}
main().catch((e) => {
  console.error(e);
  process.exitCode = 1;
});
