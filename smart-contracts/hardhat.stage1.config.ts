// Stage 1 runbook config: reuses hardhat.config.ts, adds a public-RPC Base Sepolia network and an optional fork.
//   FORK=1  -> in-process fork of RPC_URL (rehearsal, no real txs); optional FORK_BLOCK pins the block
//   --network base_sepolia | base_mainnet (with STAGE1_NETWORK=base_mainnet) -> real network; key from PRIVATE_KEY exported in YOUR terminal only (never in a file, never shared)
import base from './hardhat.config';

const mainnet = process.env.STAGE1_NETWORK === 'base_mainnet'; // default: Base Sepolia
const forkChainId = mainnet ? 8453 : 84532;
const rpc = process.env.RPC_URL ?? (mainnet ? 'https://mainnet.base.org' : 'https://sepolia.base.org');
const key = process.env.PRIVATE_KEY ? [process.env.PRIVATE_KEY] : [];
const cfg: any = {
  ...base,
  networks: {
    ...base.networks,
    hardhat:
      process.env.FORK === '1'
        ? {
            forking: { url: rpc, blockNumber: process.env.FORK_BLOCK ? Number(process.env.FORK_BLOCK) : undefined },
            chainId: forkChainId,
            gas: 'auto',
          }
        : base.networks!.hardhat,
    localfork: { url: 'http://127.0.0.1:8546', chainId: forkChainId, accounts: 'remote' }, // rehearsal only
    base_sepolia: { url: rpc, chainId: 84532, accounts: key, gasMultiplier: 1.1 },
    base_mainnet: { url: rpc, chainId: 8453, accounts: key, gasMultiplier: 1.1 }, // use with STAGE1_NETWORK=base_mainnet
  },
};
export default cfg;
