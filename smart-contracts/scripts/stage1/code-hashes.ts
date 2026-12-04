// Read-only: keccak256 of each facet's runtime bytecode from YOUR local build (library link zeroed, solc metadata tail stripped).
// Compare with the reference hashes in the runbook to confirm your build is the same as the author's.
import { keccak256 } from 'ethers';
import hre from 'hardhat';

async function main() {
  for (const n of [
    'SessionRouter',
    'ProviderPayouts',
    'DelegateStaking',
    'DelegateStakingFunding',
    'LinearDistributionIntervalDecrease',
  ]) {
    const a = await hre.artifacts.readArtifact(n);
    let c = a.deployedBytecode.slice(2);
    for (const libs of Object.values(a.deployedLinkReferences ?? {}))
      for (const refs of Object.values(libs as any))
        for (const r of refs as any[])
          c = c.slice(0, r.start * 2) + '00'.repeat(r.length) + c.slice(r.start * 2 + r.length * 2);
    const len = parseInt(c.slice(-4), 16) * 2 + 4;
    const core = c.slice(0, c.length - len);
    console.log(n.padEnd(36), keccak256('0x' + core), core.length / 2, 'bytes');
  }
}
main().catch((e) => {
  console.error(e);
  process.exitCode = 1;
});
