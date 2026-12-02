// Stage 1 (RFP v2) diamond cut builder. Reads artifacts + loupe, sends nothing.
import { Fragment, Interface, Provider, ZeroAddress, getAddress, isAddress } from 'ethers';
import { readFileSync } from 'fs';
import hre from 'hardhat';
import { dirname, resolve } from 'path';

// Target chain: Base Sepolia by default. STAGE1_NETWORK=base_mainnet selects Base mainnet (config + chain id).
export const TARGETS = {
  base_sepolia: { chainId: 84532n, config: 'config_base_sepolia.json', rpc: 'https://sepolia.base.org' },
  base_mainnet: { chainId: 8453n, config: 'config_base_mainnet.json', rpc: 'https://mainnet.base.org' },
} as const;
export type TargetName = keyof typeof TARGETS;
export function targetName(): TargetName {
  const n = process.env.STAGE1_NETWORK ?? 'base_sepolia';
  if (!(n in TARGETS)) throw new Error(`STAGE1_NETWORK must be one of ${Object.keys(TARGETS).join(', ')} (got ${n})`);
  return n as TargetName;
}
export const target = () => TARGETS[targetName()];
export const FACET_KEYS = ['sessionRouter', 'providerPayouts', 'delegateStaking', 'delegateStakingFunding'] as const;

export type Facets = {
  sessionRouter: string;
  providerPayouts: string;
  delegateStaking: string;
  delegateStakingFunding: string;
};

export type FacetsFile = Facets & {
  chainId: number;
  deployer: string;
  LinearDistributionIntervalDecrease: string;
};

export const ACTION = { Add: 0, Replace: 1, Remove: 2 } as const;
export const DIAMOND_CUT_SIG = 'diamondCut((address,uint8,bytes4[])[],address,bytes)';

export async function iface(name: string): Promise<Interface> {
  const a = await hre.artifacts.readArtifact(name);
  return new Interface(a.abi);
}

const sel = (i: Interface) =>
  i.fragments.filter(Fragment.isFunction).map((f) => ({ selector: f.selector, sig: f.format('sighash') }));

// ---------- helpers for verifyBytecode ----------
function stripMetadata(hex: string): string {
  // Trailing CBOR metadata length is encoded in the last two bytes.
  const h = hex.startsWith('0x') ? hex.slice(2) : hex;
  if (h.length < 4) return h;
  const metaLen = parseInt(h.slice(-4), 16) * 2 + 4;
  if (metaLen >= h.length) return h;
  return h.slice(0, h.length - metaLen);
}

type LinkRefs = Record<string, Record<string, { start: number; length: number }[]>>;

function substituteLibrary(code: string, linkReferences: LinkRefs, libAddress: string): string {
  const addr = libAddress.slice(2).toLowerCase();
  let out = code;
  for (const libs of Object.values(linkReferences)) {
    for (const refs of Object.values(libs)) {
      for (const r of refs) {
        if (r.length !== 20) throw new Error('library link length must be 20 bytes');
        out = out.slice(0, r.start * 2) + addr + out.slice(r.start * 2 + r.length * 2);
      }
    }
  }
  return out;
}
// ------------------------------------------------

// ---------- config reading ----------
function readConfig(): any {
  const p = resolve(__dirname, '../../deploy/data', target().config);
  const raw = readFileSync(p, 'utf-8');
  return JSON.parse(raw);
}

export function diamondAddress(): string {
  const cfg = readConfig();
  const addr = cfg.lumerinProtocol;
  if (!addr || !isAddress(addr) || addr === ZeroAddress)
    throw new Error('lumerinProtocol missing or invalid in config');
  return getAddress(addr);
}

export function ownerFromConfig(): string {
  const cfg = readConfig();
  const addr = cfg.owner;
  if (!addr || !isAddress(addr) || addr === ZeroAddress) throw new Error('owner missing or invalid in config');
  return getAddress(addr);
}
// ------------------------------------

// ---------- chain assertion ----------
export async function assertChain(provider: Provider): Promise<void> {
  const network = await provider.getNetwork();
  const expected = target().chainId;
  if (network.chainId !== expected) {
    throw new Error(`Wrong network chainId ${network.chainId}, expected ${expected} (${targetName()})`);
  }
}
// ------------------------------------

export function loadFacets(path: string): FacetsFile {
  const raw = readFileSync(path, 'utf-8');
  const data = JSON.parse(raw);
  // Required fields
  const required = [
    'sessionRouter',
    'providerPayouts',
    'delegateStaking',
    'delegateStakingFunding',
    'LinearDistributionIntervalDecrease',
  ];
  if (data.partial) throw new Error('facets file is from an unfinished deploy (partial: true)');
  for (const key of required) {
    if (data[key] === undefined) throw new Error(`Missing required key '${key}' in facets file`);
  }
  if (data.chainId !== undefined && BigInt(data.chainId) !== target().chainId)
    throw new Error(`chainId must be ${target().chainId} (${targetName()}), got ${data.chainId}`);

  // Validate address fields
  const addressKeys = [
    'sessionRouter',
    'providerPayouts',
    'delegateStaking',
    'delegateStakingFunding',
    'LinearDistributionIntervalDecrease',
  ];
  const addresses: Record<string, string> = {};
  for (const key of addressKeys) {
    const addr = data[key];
    if (!isAddress(addr) || addr === ZeroAddress)
      throw new Error(`${key} must be a non-zero valid address (got ${addr})`);
    addresses[key] = getAddress(addr);
  }

  // The five facet addresses must be distinct
  const facetKeys = [
    'sessionRouter',
    'providerPayouts',
    'delegateStaking',
    'delegateStakingFunding',
    'LinearDistributionIntervalDecrease',
  ];
  const seen = new Set<string>();
  for (const key of facetKeys) {
    const addr = addresses[key];
    const lower = addr.toLowerCase();
    if (seen.has(lower)) throw new Error(`Duplicate address for ${key}: ${addr}`);
    seen.add(lower);
  }

  return {
    chainId: Number(target().chainId),
    deployer: data.deployer && isAddress(data.deployer) ? getAddress(data.deployer) : ZeroAddress,
    sessionRouter: addresses.sessionRouter,
    providerPayouts: addresses.providerPayouts,
    delegateStaking: addresses.delegateStaking,
    delegateStakingFunding: addresses.delegateStakingFunding,
    LinearDistributionIntervalDecrease: addresses.LinearDistributionIntervalDecrease,
  };
}

// ---------- bytecode verification ----------
export async function verifyBytecode(
  provider: Provider,
  f: FacetsFile,
): Promise<{ name: string; address: string; ok: boolean }[]> {
  const contracts = [
    { name: 'SessionRouter', address: f.sessionRouter },
    { name: 'ProviderPayouts', address: f.providerPayouts },
    { name: 'DelegateStaking', address: f.delegateStaking },
    { name: 'DelegateStakingFunding', address: f.delegateStakingFunding },
    { name: 'LinearDistributionIntervalDecrease', address: f.LinearDistributionIntervalDecrease },
  ];
  const libAddress = f.LinearDistributionIntervalDecrease;
  const results: { name: string; address: string; ok: boolean }[] = [];

  for (const { name, address } of contracts) {
    const liveCode = await provider.getCode(address);
    if (liveCode === '0x') {
      results.push({ name, address, ok: false });
      continue;
    }

    try {
      const artifact = await hre.artifacts.readArtifact(name);
      // Compare RUNTIME code (deployedBytecode), never the creation code.
      let expected = artifact.deployedBytecode.slice(2);
      expected = substituteLibrary(expected, artifact.deployedLinkReferences ?? {}, libAddress);
      let expectedStripped = stripMetadata(expected);
      const liveStripped = stripMetadata(liveCode);
      if (name === 'LinearDistributionIntervalDecrease') {
        // A library embeds its own address in the leading PUSH20.
        expectedStripped = expectedStripped.replace(/^73[0-9a-f]{40}/, '73' + address.slice(2).toLowerCase());
      }
      results.push({ name, address, ok: expectedStripped === liveStripped });
    } catch {
      results.push({ name, address, ok: false });
    }
  }

  return results;
}
// --------------------------------------------

// ---------- selector derivation ----------
export async function selectorSets() {
  const [router, stats, payouts, ds, dsf, legacyRouter] = await Promise.all([
    iface('ISessionRouter'),
    iface('IStatsStorage'),
    iface('IProviderPayouts'),
    iface('IDelegateStaking'),
    iface('IDelegateStakingFunding'),
    iface('ISessionRouterLegacy'), // loaded once, no duplicate
  ]);
  const legacy = sel(legacyRouter).map((s) => s.selector);
  const routerSel = [...sel(router), ...sel(stats)];
  const payoutSel = sel(payouts);
  const movedSel = payoutSel.filter((s) => legacy.includes(s.selector));
  const newPayoutSel = payoutSel.filter((s) => !legacy.includes(s.selector));
  return {
    legacy,
    routerSel,
    movedSel,
    newPayoutSel,
    dsSel: sel(ds),
    dsfSel: sel(dsf),
    payoutsIface: await iface('ProviderPayouts'),
  };
}
// ------------------------------------------

// ---------- build cut ----------
export async function buildCut(f: Facets) {
  const s = await selectorSets();

  // Enforce group sizes as specified
  if (s.routerSel.length !== 20) throw new Error(`Expected 20 router selectors, got ${s.routerSel.length}`);
  if (s.movedSel.length !== 9) throw new Error(`Expected 9 moved selectors, got ${s.movedSel.length}`);
  if (s.newPayoutSel.length !== 7) throw new Error(`Expected 7 new payout selectors, got ${s.newPayoutSel.length}`);
  if (s.dsSel.length !== 3) throw new Error(`Expected 3 DelegateStaking selectors, got ${s.dsSel.length}`);
  if (s.dsfSel.length !== 27) throw new Error(`Expected 27 DelegateStakingFunding selectors, got ${s.dsfSel.length}`);

  // Duplicates across all selectors
  const allItems = [...s.routerSel, ...s.movedSel, ...s.newPayoutSel, ...s.dsSel, ...s.dsfSel];
  if (new Set(allItems.map((i) => i.selector)).size !== allItems.length) {
    throw new Error('duplicate selector across groups');
  }
  if (allItems.length !== 66) throw new Error(`Expected 66 selectors total, got ${allItems.length}`);

  // Init selector must match 0x81db0c1d
  const initFragment = s.payoutsIface.getFunction('__ProviderPayouts_init');
  if (!initFragment || initFragment.selector !== '0x81db0c1d') {
    throw new Error('__ProviderPayouts_init selector must be 0x81db0c1d');
  }

  const cuts = [
    { label: 'Replace SessionRouter', facetAddress: f.sessionRouter, action: ACTION.Replace, items: s.routerSel },
    {
      label: 'Replace ProviderPayouts (moved views)',
      facetAddress: f.providerPayouts,
      action: ACTION.Replace,
      items: s.movedSel,
    },
    { label: 'Add ProviderPayouts', facetAddress: f.providerPayouts, action: ACTION.Add, items: s.newPayoutSel },
    { label: 'Add DelegateStaking', facetAddress: f.delegateStaking, action: ACTION.Add, items: s.dsSel },
    {
      label: 'Add DelegateStakingFunding',
      facetAddress: f.delegateStakingFunding,
      action: ACTION.Add,
      items: s.dsfSel,
    },
  ];

  const initData = s.payoutsIface.encodeFunctionData('__ProviderPayouts_init');
  const tuple = cuts.map((c) => [c.facetAddress, c.action, c.items.map((i) => i.selector)]);
  const diamondIface = new Interface([`function ${DIAMOND_CUT_SIG}`]);
  const calldata = diamondIface.encodeFunctionData(DIAMOND_CUT_SIG, [tuple, f.providerPayouts, initData]);
  return { cuts, initFacet: f.providerPayouts, initData, calldata, tuple };
}
// --------------------------------

// ---------- preflight ----------
const LOUPE = new Interface([
  'function owner() view returns (address)',
  'function facets() view returns ((address facetAddress, bytes4[] functionSelectors)[])',
  'function facetAddress(bytes4) view returns (address)',
  'function facetAddresses() view returns (address[])',
]);

export async function preflight(
  provider: Provider,
  diamond: string,
  cuts: Awaited<ReturnType<typeof buildCut>>['cuts'],
) {
  const problems: string[] = [];

  // Diamond must have code
  const diamondCode = await provider.getCode(diamond);
  if (diamondCode === '0x') {
    return {
      owner: ZeroAddress,
      ownerIsEOA: false,
      facets: [],
      legacyFacet: undefined,
      legacySelectorCount: 0,
      problems: ['Diamond has no code'],
    };
  }

  // Fetch on‑chain owner
  const ownerCall = LOUPE.encodeFunctionData('owner');
  const ownerResult = await provider.call({ to: diamond, data: ownerCall });
  const owner: string = LOUPE.decodeFunctionResult('owner', ownerResult)[0];

  // Owner must match config
  try {
    const configOwner = ownerFromConfig();
    if (getAddress(owner) !== getAddress(configOwner)) {
      problems.push(`On-chain owner ${owner} differs from config owner ${configOwner}`);
    }
  } catch (e: any) {
    problems.push(`Owner config check failed: ${e.message}`);
  }

  // Existing rule checks
  const facets = LOUPE.decodeFunctionResult(
    'facets',
    await provider.call({ to: diamond, data: LOUPE.encodeFunctionData('facets') }),
  )[0];
  const map = new Map<string, string>();
  for (const fc of facets) for (const x of fc.functionSelectors) map.set(x, fc.facetAddress);

  let legacyFacet: string | undefined;
  for (const c of cuts)
    for (const it of c.items) {
      const cur = map.get(it.selector);
      if (c.action === ACTION.Replace) {
        if (!cur) problems.push(`REPLACE selector ${it.selector} ${it.sig} not found on live diamond`);
        else if (cur.toLowerCase() === c.facetAddress.toLowerCase())
          problems.push(`REPLACE ${it.sig} already points at the new facet`);
        else {
          legacyFacet ??= cur;
          if (cur !== legacyFacet)
            problems.push(`REPLACE ${it.sig} lives on ${cur}, not on the common legacy facet ${legacyFacet}`);
        }
      } else if (cur) problems.push(`ADD selector ${it.selector} ${it.sig} already served by ${cur}`);
    }

  // No leftovers on legacy facet
  const legacySelectors = facets.find((fc: any) => fc.facetAddress === legacyFacet)?.functionSelectors ?? [];
  const covered = new Set(
    cuts.filter((c) => c.action === ACTION.Replace).flatMap((c) => c.items.map((i) => i.selector)),
  );
  const leftover = [...legacySelectors].filter((x: string) => !covered.has(x));
  if (leftover.length) {
    problems.push(
      `legacy facet ${legacyFacet} serves ${leftover.length} selector(s) NOT in this cut: ${leftover.join(',')}`,
    );
  }

  return {
    owner,
    ownerIsEOA: (await provider.getCode(owner)) === '0x',
    facets,
    legacyFacet,
    legacySelectorCount: legacySelectors.length,
    problems,
  };
}
// --------------------------------

// ---------- post-run check ----------
export async function runPostcheck(provider: Provider, diamond: string, f: Facets, log = console.log) {
  await assertChain(provider);

  // Validate addresses immediately
  reqAddr('sessionRouter', f.sessionRouter);
  reqAddr('providerPayouts', f.providerPayouts);
  reqAddr('delegateStaking', f.delegateStaking);
  reqAddr('delegateStakingFunding', f.delegateStakingFunding);

  const cut = await buildCut(f);
  const facets = LOUPE.decodeFunctionResult(
    'facets',
    await provider.call({ to: diamond, data: LOUPE.encodeFunctionData('facets') }),
  )[0];
  const m = new Map<string, string>();
  for (const x of facets) for (const s of x.functionSelectors) m.set(s, x.facetAddress);

  let total = 0;
  let bad = 0;
  for (const c of cut.cuts)
    for (const it of c.items) {
      total++;
      if (m.get(it.selector)?.toLowerCase() !== c.facetAddress.toLowerCase()) {
        bad++;
        log(`NOT ROUTED ${it.sig} live=${m.get(it.selector)}`);
      }
    }
  log(`routing: ${total - bad}/${total} selectors -> intended facets`);
  log(`facets() lists ${facets.length} facets:`);
  for (const x of facets) log(`   ${x.facetAddress} ${x.functionSelectors.length} selectors`);

  const P = await iface('ProviderPayouts');
  try {
    await provider.call({ to: diamond, data: P.encodeFunctionData('__ProviderPayouts_init') });
    log('FAIL: __ProviderPayouts_init did not revert');
    bad++;
  } catch {
    log('ok: __ProviderPayouts_init replay reverts');
  }

  const call = async (fn: string, args: any[] = []) => {
    try {
      return P.decodeFunctionResult(
        fn,
        await provider.call({ to: diamond, data: P.encodeFunctionData(fn, args) }),
      ).toString();
    } catch (e: any) {
      bad++;
      return 'REVERT ' + (e.shortMessage ?? e.message);
    }
  };

  log(
    'getProviderLifetimeClaimed(0x..01) = ' +
      (await call('getProviderLifetimeClaimed', ['0x0000000000000000000000000000000000000001'])) +
      '  (2nd value = cut block timestamp)',
  );
  log('getPendingProviderClaims = ' + (await call('getPendingProviderClaims')));
  log('getTodaysBudget(now) = ' + (await call('getTodaysBudget', [Math.floor(Date.now() / 1000)])));
  log(bad ? `POSTCHECK FAILED (${bad})` : 'POSTCHECK OK');
  return bad === 0;
}
// --------------------------------

export function reqAddr(name: string, v?: string): string {
  if (!v || !isAddress(v) || v === ZeroAddress) throw new Error(`${name} must be a non-zero address (got ${v})`);
  return getAddress(v);
}
