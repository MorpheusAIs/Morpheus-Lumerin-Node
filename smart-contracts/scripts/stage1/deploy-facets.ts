import { ethers } from 'hardhat';
import { statSync, writeFileSync } from 'node:fs';

import { assertChain, target, targetName, verifyBytecode } from './cut-lib';

async function main(): Promise<void> {
  const provider = ethers.provider;

  // Fail if the chain ID is not the target chain (Base Sepolia by default; STAGE1_NETWORK=base_mainnet for mainnet)
  await assertChain(provider);

  // Signer from PRIVATE_KEY (shell only, never a file)
  const signers = await ethers.getSigners();
  if (!signers || signers.length === 0) {
    console.error('No signer available – make sure PRIVATE_KEY is set in your shell (never in a file).');
    process.exit(1);
    return;
  }

  const deployer = signers[0];
  const deployerAddress = deployer.address;
  const balanceWei = await provider.getBalance(deployerAddress);
  const balanceEth = ethers.formatEther(balanceWei);

  // Refuse unless CONFIRM_DEPLOY=1; print what would be done
  if (process.env.CONFIRM_DEPLOY !== '1') {
    console.log('This script will deploy:');
    console.log('  LinearDistributionIntervalDecrease (library)');
    console.log('  SessionRouter, ProviderPayouts, DelegateStaking (linked to library)');
    console.log('  DelegateStakingFunding (no link)');
    console.log(`Target:   ${targetName()} (chain ${target().chainId})`);
    console.log(`Deployer: ${deployerAddress}`);
    console.log(`Balance:  ${balanceEth} ETH`);
    console.log('Set CONFIRM_DEPLOY=1 to proceed');
    process.exit(1);
    return;
  }

  // Output file path (default: stage1-facets.json)
  const outputPath = process.env.OUT ?? 'stage1-facets.json';

  // Fail closed if output exists and OVERWRITE is not set
  let fileExists = false;
  try {
    statSync(outputPath);
    fileExists = true;
  } catch {
    // file does not exist – ok
  }
  if (fileExists && process.env.OVERWRITE !== '1') {
    console.error(`Output file ${outputPath} already exists. Set OVERWRITE=1 to overwrite.`);
    process.exit(1);
    return;
  }

  // Minimum balance check (0.01 ETH)
  const minBalance = ethers.parseEther('0.01');
  if (balanceWei < minBalance) {
    console.error(`Deployer balance ${balanceEth} ETH is below required 0.01 ETH.`);
    process.exit(1);
    return;
  }

  // -----------------------------------------------------------------
  // Helper: deploy a contract, check runtime bytecode length <= 24576
  async function deployOne(name: string, libs?: Record<string, string>): Promise<{ address: string }> {
    const factory = await ethers.getContractFactory(name, libs ? { libraries: libs } : {});
    const contract = await factory.deploy();
    await contract.waitForDeployment();
    const address = await contract.getAddress();

    const code = await provider.getCode(address);
    const codeHex = code as string;
    const byteLen = (codeHex.length - 2) / 2; // bytes after 0x

    if (byteLen > 24576) {
      throw new Error(`${name} runtime bytecode length ${byteLen} exceeds EIP-170 limit 24576`);
    }
    console.log(`${name.padEnd(28)} ${address}  runtime bytes: ${byteLen}`);
    return { address };
  }

  // -----------------------------------------------------------------
  // Sequential deployment, writing partial output after each step
  const output: Record<string, string | number | boolean> = {
    chainId: Number(target().chainId),
    deployer: deployerAddress,
    partial: true,
    LinearDistributionIntervalDecrease: '',
    sessionRouter: '',
    providerPayouts: '',
    delegateStaking: '',
    delegateStakingFunding: '',
  };

  const writeOutput = (): void => {
    writeFileSync(outputPath, JSON.stringify(output, null, 2) + '\n');
  };

  // 1. Library (no link)
  const ldid = await deployOne('LinearDistributionIntervalDecrease');
  output.LinearDistributionIntervalDecrease = ldid.address;
  writeOutput();

  const libs = { LinearDistributionIntervalDecrease: ldid.address };

  // 2. SessionRouter (linked)
  const sr = await deployOne('SessionRouter', libs);
  output.sessionRouter = sr.address;
  writeOutput();

  // 3. ProviderPayouts (linked)
  const pp = await deployOne('ProviderPayouts', libs);
  output.providerPayouts = pp.address;
  writeOutput();

  // 4. DelegateStaking (linked)
  const ds = await deployOne('DelegateStaking', libs);
  output.delegateStaking = ds.address;
  writeOutput();

  // 5. DelegateStakingFunding (no link)
  const dsf = await deployOne('DelegateStakingFunding');
  output.delegateStakingFunding = dsf.address;
  delete output.partial; // all addresses present, drop partial flag
  writeOutput();
  console.log(`wrote ${outputPath}`);

  // -----------------------------------------------------------------
  // Verify all deployed facets against local artifacts
  console.log('Verifying deployed bytecode against local artifacts...');
  const results = await verifyBytecode(provider, output as any);
  let mismatch = false;
  for (const r of results) {
    const status = r.ok ? 'OK' : 'MISMATCH';
    console.log(`  ${r.name.padEnd(28)} ${r.address} ${status}`);
    if (!r.ok) mismatch = true;
  }
  if (mismatch) {
    console.error('Bytecode mismatch(es) detected. Exiting with code 3.');
    process.exit(3);
  } else {
    console.log('All facets verified successfully.');
  }
}

main().catch((e) => {
  console.error(e);
  process.exit(1);
});
