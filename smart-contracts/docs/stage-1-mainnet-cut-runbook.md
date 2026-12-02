# Stage 1 diamond upgrade: Base mainnet execution steps (Safe)

Upgrades the live mainnet diamond to the Stage 1 contracts (pooled sessions, provider debt and payout target). One transaction, sent by the diamond owner, which is a Safe multisig, so it is proposed by one Safe owner, signed by enough other owners, and executed. The upgrade only goes forward; it cannot be undone (see Appendix D).

## TL;DR: 13 steps

- [ ] **1.** Check out `main`, note `git rev-parse HEAD`, `yarn install --frozen-lockfile`, `yarn compile`. Check: `scripts/stage1` exists.
- [ ] **2.** Run `code-hashes.ts`. Check: the 5 hashes match the reference.
- [ ] **3.** Read the live chain with `cast`. Check: chain 8453, owner is the Safe, nonce noted, 5 facets.
- [ ] **4.** Deploy the 5 facets from any funded wallet (`CONFIRM_DEPLOY=1 … deploy-facets.ts --network base_mainnet`). Check: `All facets verified successfully`.
- [ ] **5.** Run `verify-bytecode.ts`. Check: all 5 `MATCH`.
- [ ] **6.** Run `print-cut.ts`, then `cast keccak` of the cut data. Check: owner is the Safe, `PREFLIGHT OK`; write the keccak down.
- [ ] **7.** Verify the 5 facets on Basescan (needs an API key). Check: `Successfully verified` for each.
- [ ] **8.** Simulate the cut on an `anvil` fork of mainnet. Check: status 1 and `POSTCHECK OK`.
- [ ] **9.** One Safe owner proposes the cut in the Safe app (To = diamond, value 0, data from `stage1-cut.json`) and signs. Check: your confirmation is recorded; note `safeTxHash`.
- [ ] **10.** Each other signer re-checks the keccak and `safeTxHash` on their own machine, then signs. Check: the Safe shows enough confirmations to execute.
- [ ] **11.** Any owner executes in the Safe app. Check: Basescan shows Success and the Safe nonce went up by 1.
- [ ] **12.** Run `postcheck.ts`. Check: `routing: 66/66` and `POSTCHECK OK`.
- [ ] **13.** Save the commit, facet addresses, `safeTxHash`, execution tx hash and `POSTCHECK OK` output.

Details for each step are below. If any check fails, stop and investigate. Do not sign or execute.

|                      |                                                                                                                                                                                       |
| -------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Network              | Base mainnet, chain id **8453**                                                                                                                                                       |
| Diamond (proxy)      | `0x6aBE1d282f72B474E54527D93b979A4f64d3030a`                                                                                                                                          |
| Diamond owner = Safe | `0x1FE04BC15Cf2c5A2d41a0b3a96725596676eBa1E`                                                                                                                                          |
| Branch               | `main` (production; run everything from `main` at the release commit)                                                                                                                 |
| Explorer             | https://basescan.org                                                                                                                                                                  |
| Cost                 | The cut is about 4.5M gas on Base (fractions of a cent at the current gas price of about 0.006 gwei, plus the Base data fee). Deploying the five facets costs more but is also small. |

You need: git, Node 22 or newer, yarn, jq, Foundry `cast` and `anvil`, a Base mainnet RPC URL (your own provider is better than the public one), any funded Base mainnet wallet to deploy the facets (at least 0.01 ETH; it needs no special rights), and a Safe owner wallet that can sign in the Safe app.

**Never paste a private key or seed phrase anywhere except your own wallet or your own terminal. Nobody should ask you for one.**

Run every command from the `smart-contracts` folder, in one terminal where you have set:

```bash
export STAGE1_NETWORK=base_mainnet        # required for every Stage 1 script on mainnet
export RPC_URL=<your Base mainnet RPC URL> # default is the public https://mainnet.base.org
D=0x6aBE1d282f72B474E54527D93b979A4f64d3030a   # diamond
S=0x1FE04BC15Cf2c5A2d41a0b3a96725596676eBa1E   # Safe (diamond owner)
```

## Before you start (checklist)

- [ ] The same cut has been run on Base Sepolia from the `test` branch and `postcheck.ts` printed `POSTCHECK OK` (see [stage-1-testnet-cut-runbook.md](stage-1-testnet-cut-runbook.md)).
- [ ] The Stage 1 tooling (`scripts/stage1/` with `STAGE1_NETWORK` support) and this runbook are on `main`, and the release commit is the one that was tested on `test`. Step 2 checks the code hashes match the testnet run.
- [ ] Enough Safe owners are available to sign in the signing window, each with a wallet that can show the transaction data (hardware wallet preferred).
- [ ] The Safe has no other queued transaction at its next nonce, and no other upgrade is planned for the same window.
- [ ] A deployer wallet with at least 0.01 ETH on Base mainnet, and an owner wallet with a little ETH for the execute transaction (any owner can execute).
- [ ] A window agreed in advance. The cut is one transaction and takes effect immediately for every user of the diamond.

## Steps

### 1. Get the code (branch `main`)

```bash
git clone https://github.com/MorpheusAIs/Morpheus-Lumerin-Node.git
cd Morpheus-Lumerin-Node
git fetch origin main
git checkout main
git pull
git rev-parse HEAD            # write this commit down; every signer must use the same one
cd smart-contracts
yarn install --frozen-lockfile
yarn compile
```

Check: `ls scripts/stage1` lists `cut-lib.ts print-cut.ts deploy-facets.ts verify-bytecode.ts postcheck.ts code-hashes.ts fork-rehearsal.ts`. If the folder is missing, the Stage 1 tooling has not been promoted to `main` yet: stop.

### 2. Confirm your build matches the reference

```bash
npx hardhat run scripts/stage1/code-hashes.ts
```

Check: the five hashes equal these exactly (otherwise stop: your build differs from the tested one; start again from a clean checkout):

```
SessionRouter                        0x75fcaa55b91472870f1506ef1482ea7aa0ac5ea254ddd3154010f4e1d20d344c
ProviderPayouts                      0x8008db19e8a78b6bed432b2aa74d47359219e721314445ac3b31c0d3a3e0e562
DelegateStaking                      0x1bda9d315dfd2af9861e70ef70e47db4b6d222acfe91583385ff0589b1d097bb
DelegateStakingFunding               0xf6cbcc8ae96c8bcea506d4db6eaab54b51ad09fbc3df15dc662b87e8ef2f3fd1
LinearDistributionIntervalDecrease   0x74ca2328a03e1bd827238f6c8c5b73e6489921eae9535956fc38cbd4c5c26bae
```

### 3. Read the live chain (read-only, sends nothing)

```bash
cast chain-id --rpc-url $RPC_URL                          # 8453
cast call $D "owner()(address)" --rpc-url $RPC_URL        # 0x1FE04BC15Cf2c5A2d41a0b3a96725596676eBa1E
cast call $S "getThreshold()(uint256)" --rpc-url $RPC_URL # the Safe's required signature count; note it
cast call $S "getOwners()(address[])" --rpc-url $RPC_URL  # the Safe owners; confirm the wallet you sign with is one of them
cast call $S "VERSION()(string)" --rpc-url $RPC_URL       # "1.4.1"
cast call $S "nonce()(uint256)" --rpc-url $RPC_URL        # note it: the cut must use this nonce (it was 21 on 2026-12-02)
cast call $D "facets()((address,bytes4[])[])" --rpc-url $RPC_URL | grep -o "0x[0-9a-fA-F]\{40\}" | sort -u | wc -l   # 5 facets before the cut
```

Check: chain id, `owner()` and Safe version match; the owner list includes your signing wallet; there are 5 facets. Any difference: stop and investigate before going on.

### 4. Deploy the five facets (any funded wallet, nothing else changes)

```bash
export PRIVATE_KEY=<deployer private key, your terminal only>
CONFIRM_DEPLOY=1 npx hardhat --config hardhat.stage1.config.ts run scripts/stage1/deploy-facets.ts --network base_mainnet
unset PRIVATE_KEY
```

`CONFIRM_DEPLOY=1` is required (without it the script only prints the target chain, deployer and balance), the wallet needs at least 0.01 ETH, and the script stops if `stage1-facets.json` already exists unless you also set `OVERWRITE=1`. It refuses to run if the connected chain is not the chain `STAGE1_NETWORK` selects. The new contracts are inert until the cut; deploying them changes nothing for users.

Tip: put a space before the `export` line if your shell ignores history lines that start with a space, or clear your shell history afterwards.

Check: it prints five addresses, `wrote stage1-facets.json`, and `All facets verified successfully.` Keep `stage1-facets.json`; other signers need the five addresses.

### 5. Check the deployed code matches the repo build

```bash
npx hardhat --config hardhat.stage1.config.ts run scripts/stage1/verify-bytecode.ts --network base_mainnet
```

Check: five lines, all starting `MATCH`. Any `MISMATCH`: stop.

### 6. Build the cut and run the safety check (sends nothing)

```bash
FACETS=stage1-facets.json npx hardhat --config hardhat.stage1.config.ts run scripts/stage1/print-cut.ts
```

Check, in the output:

- `network=base_mainnet chainId=8453`
- `owner=0x1FE04BC15Cf2c5A2d41a0b3a96725596676eBa1E (CONTRACT/Safe)`
- `legacyFacet=0x3a3952F0e57B343F00B31f7da039Ef16389B7260 (29 selectors)`
- five group lines with counts 20, 9, 7, 3, 27
- `initData=0x81db0c1d`
- `PREFLIGHT OK` and `wrote stage1-cut.json`

If it prints `PREFLIGHT FAILED`, stop and investigate; save the full output. Do not propose the cut.

Then fingerprint the transaction (every signer compares this value later):

```bash
cast keccak "$(jq -r .tx.data stage1-cut.json)"
```

### 7. Publish the facet source on Basescan (needs a Basescan API key)

Signers can then read what they approve. Create a free key at https://basescan.org/myapikey, then, for each of the five contracts:

```bash
export BASESCAN_API_KEY=<your key, your terminal only>
# the three linked facets need the library address; put it in libs.js first:
echo 'module.exports = { LinearDistributionIntervalDecrease: "<library address from stage1-facets.json>" };' > libs.js
npx hardhat --config hardhat.stage1.config.ts verify --network base_mainnet --libraries libs.js <SessionRouter address>
npx hardhat --config hardhat.stage1.config.ts verify --network base_mainnet --libraries libs.js <ProviderPayouts address>
npx hardhat --config hardhat.stage1.config.ts verify --network base_mainnet --libraries libs.js <DelegateStaking address>
npx hardhat --config hardhat.stage1.config.ts verify --network base_mainnet <DelegateStakingFunding address>
npx hardhat --config hardhat.stage1.config.ts verify --network base_mainnet <LinearDistributionIntervalDecrease address>
unset BASESCAN_API_KEY; rm libs.js
```

Check: each prints `Successfully verified` (or `Already Verified`). If `base_mainnet` is not accepted by `verify`, repeat the command with `--config hardhat.config.ts --network base` instead. If that is rejected too, use Basescan's "Verify & Publish" page with the Solidity Standard JSON input from `artifacts/build-info/`. This step does not block the cut, but do it before the signers sign.

### 8. Simulate the cut on a fork of mainnet (sends nothing real)

```bash
anvil --fork-url "$RPC_URL" --port 8546 --silent &
F=http://127.0.0.1:8546
cast rpc anvil_impersonateAccount $S --rpc-url $F >/dev/null
cast rpc anvil_setBalance $S 0x56BC75E2D63100000 --rpc-url $F >/dev/null
cast send $D --data "$(jq -r .tx.data stage1-cut.json)" --from $S --unlocked --rpc-url $F | grep -i "^status\|gasUsed"
RPC_URL=$F FACETS=stage1-facets.json npx hardhat --config hardhat.stage1.config.ts run scripts/stage1/postcheck.ts
kill %1
```

Check: `status 1 (success)`, gas about 4.45M, then `routing: 66/66`, `facets() lists 8 facets`, `ok: __ProviderPayouts_init replay reverts`, `POSTCHECK OK`. This runs on your own machine only; nothing is sent to Base.

### 9. Propose the cut in the Safe (one owner)

1. Open https://app.safe.global, switch to the Base network, open Safe `0x1FE04BC1…eBa1E`, and connect an owner wallet. Check the app shows the nonce from step 3.
2. Open **Apps → Transaction Builder**.
3. Either import a batch file, or enter the data by hand:
   - **Import:** create the file and drop it on the Transaction Builder (`Drag and drop a JSON or choose a file`):
     ```bash
     jq '{version:"1.0", chainId:(.chainId|tostring), createdAt:0,
          meta:{name:"Stage 1 diamondCut", description:"diamondCut: 66 selectors, init __ProviderPayouts_init"},
          transactions:[{to:.tx.to, value:"0", data:.tx.data, contractMethod:null, contractInputsValues:null}]}' \
       stage1-cut.json > stage1-safe-batch.json
     ```
   - **By hand:** Enter Address `0x6aBE1d282f72B474E54527D93b979A4f64d3030a`, switch to **Custom data**, ETH value `0`, Data = the output of `jq -r .tx.data stage1-cut.json`.
4. Add the transaction, run **Simulate** if the app offers it (it must show success), then **Create batch** and **Send batch**, and sign with your wallet.

Check: the queued transaction shows To = the diamond `0x6aBE1d28…3030a`, value 0, operation Call, one transaction, and the Safe shows your confirmation. Copy the Safe transaction hash (`safeTxHash`) from the transaction details.

### 10. Each other signer checks, then signs

Every signer, before signing, on their own machine: run steps 1, 2 and 5 (and 6 with the same `stage1-facets.json` addresses), then check all of these:

```bash
cast keccak "$(jq -r .tx.data stage1-cut.json)"            # equals the value the proposer saw in step 6
N=$(cast call $S "nonce()(uint256)" --rpc-url $RPC_URL)
cast call $S "getTransactionHash(address,uint256,bytes,uint8,uint256,uint256,uint256,address,address,uint256)(bytes32)" \
  $D 0 "$(jq -r .tx.data stage1-cut.json)" 0 0 0 0 0x0000000000000000000000000000000000000000 0x0000000000000000000000000000000000000000 $N \
  --rpc-url $RPC_URL
```

Check: the hash printed by the last command equals the `safeTxHash` in the Safe app and on your wallet screen, and the Safe app shows To = the diamond, value 0, operation Call, and no second hidden transaction. If anything differs, reject: do not sign. Then confirm in the Safe app. Repeat until the Safe shows enough confirmations to execute.

### 11. Execute (any one owner)

In the Safe app, open the queued transaction and press **Execute**, sign the Base transaction in your wallet. Save the transaction hash.

Check: Basescan shows the transaction as Success with To = `0x6aBE1d28…3030a` (via the Safe), and the Safe nonce increased by 1. If it reverts, nothing changed (the cut is atomic): stop, save the revert message and investigate; do not retry until the cause is understood.

### 12. Verify

```bash
FACETS=stage1-facets.json npx hardhat --config hardhat.stage1.config.ts run scripts/stage1/postcheck.ts
```

Check: `routing: 66/66`, `facets() lists 8 facets`, `ok: __ProviderPayouts_init replay reverts`, `POSTCHECK OK`.

Optional spot checks with `cast` (read-only; replace the two addresses with yours from `stage1-facets.json`):

```bash
cast call $D "facetAddress(bytes4)(address)" 0x15624cf6 --rpc-url $RPC_URL   # openSessionFromPool -> your DelegateStaking address
cast call $D "facetAddress(bytes4)(address)" 0xfc923e7b --rpc-url $RPC_URL   # setPayoutTarget -> your ProviderPayouts address
cast call $D "owner()(address)" --rpc-url $RPC_URL                           # still the Safe 0x1FE04BC1...eBa1E
```

### 13. Final report

Save these in the release record: the release commit (`git rev-parse HEAD`), the five facet addresses (`stage1-facets.json`), `safeTxHash`, the execution transaction hash, the `POSTCHECK OK` output, and the Basescan links for the five facets. Done.

---

## Appendix A. What the cut does

One `diamondCut((address,uint8,bytes4[])[],address,bytes)` on the diamond, 66 selectors, no Remove: Replace 20 (SessionRouter) and 9 (views moved to ProviderPayouts); Add 7 (ProviderPayouts), 3 (DelegateStaking), 27 (DelegateStakingFunding). Init call: `__ProviderPayouts_init()` (`0x81db0c1d`) on the new ProviderPayouts facet, in the same transaction. `__SessionRouter_init` must never be called again. The script builds the cut from the compiled ABIs, aborts on a repeated selector, and checks the live diamond first (every Replace selector on the one legacy facet, every Add selector absent, owner equal to `deploy/data/config_base_mainnet.json`). Sources: `docs/stage-1-upgrade-runbook.md`, `test/helpers/deployers/diamond/facets/diamond-upgrade.ts`.

## Appendix B. Verified against live Base mainnet (2026-12-02, block 65182156)

- Chain id 8453. Diamond `0x6aBE1d28…3030a` has code; `owner()` is the Safe `0x1FE04BC1…eBa1E`, which is the `owner` and `lumerinProtocol` in `deploy/data/config_base_mainnet.json` and in `docs/contracts/README.md`.
- Safe: contract with code, `VERSION()` 1.4.1, `getThreshold()` and `getOwners()` readable, `nonce()` 21, singleton `0x29fcb43b…c762`.
- Live facets (5): ProviderRegistry `0xE30279b7…8A75` (8 selectors), ModelRegistry `0xb7994dE3…df87` (10), Marketplace `0x5B660aB7…F64` (18), Delegation `0x345B8B23…2Cb0` (8), legacy SessionRouter `0x3a3952F0…7260` (29). Each matches the repo build at the pinned commit (bytecode with metadata stripped and library address masked).
- `getFundingAccount()` is `0x5160C031…D4b1` (equal to `fundingAccount` in the config). Gas price about 0.006 gwei.
- **Not verified:** which Safe owner people control which wallets (not needed by the scripts); the Safe app's Transaction Builder import and Simulate screens (checked only against the Safe contract on a fork, not in a signed-in browser); Basescan source verification (no Basescan API key was available).

## Appendix C. Fork rehearsal of this flow (nothing was sent to Base mainnet)

Rehearsed on a local `anvil` fork of Base mainnet from a clean `yarn install --frozen-lockfile` checkout, with the Safe and enough of its owners (the Safe's threshold) impersonated on the fork only (no keys): deploy (5/5 `OK`), `verify-bytecode` (5 `MATCH`), `print-cut` (`PREFLIGHT OK`, owner shown as `CONTRACT/Safe`, legacy facet 29 selectors), then the complete Safe path: the owners called `approveHash(safeTxHash)` and one called `execTransaction` with those approvals; status 1, gas 4,541,104, Safe nonce 21 to 22. `postcheck.ts` then passed (66/66, 8 facets, init replay reverts, owner still the Safe). A direct simulation as the Safe (`cast send --from $S --unlocked`) and `fork-rehearsal.ts` also passed (cut gas 4,453,862; before-cut postcheck correctly failed as the negative control). The `safeTxHash` formula in step 10 was checked on the fork against the Safe's own `getTransactionHash`. The Base Sepolia flow was re-run after the `STAGE1_NETWORK` change and is unchanged.

To repeat the Safe-path rehearsal on a fork:

```bash
F=http://127.0.0.1:8546
DATA=$(jq -r .tx.data stage1-cut.json); Z=0x0000000000000000000000000000000000000000
T=$(cast call $S "getThreshold()(uint256)" --rpc-url $F | awk '{print $1}')
H=$(cast call $S "getTransactionHash(address,uint256,bytes,uint8,uint256,uint256,uint256,address,address,uint256)(bytes32)" $D 0 $DATA 0 0 0 0 $Z $Z $(cast call $S "nonce()(uint256)" --rpc-url $F) --rpc-url $F)
OW=$(cast call $S "getOwners()(address[])" --rpc-url $F | tr -d '[] ' | tr ',' '\n' | sort -f | head -n $T)   # first $T owners (the Safe's threshold); signatures must be in ascending owner-address order
SIGS=0x
for o in $OW; do
  cast rpc anvil_impersonateAccount $o --rpc-url $F >/dev/null; cast rpc anvil_setBalance $o 0x56BC75E2D63100000 --rpc-url $F >/dev/null
  cast send $S "approveHash(bytes32)" $H --from $o --unlocked --rpc-url $F >/dev/null
  SIGS=$SIGS$(printf '%064s' ${o#0x} | tr ' ' 0)$(printf '%064d' 0)01
done
cast send $S "execTransaction(address,uint256,bytes,uint8,uint256,uint256,uint256,address,address,bytes)" $D 0 $DATA 0 0 0 0 $Z $Z $SIGS --from $(echo "$OW" | tail -1) --unlocked --rpc-url $F
```

## Appendix D. If something goes wrong

- Before the Safe transaction executes: deployed facets are inert; abandon them, or reject the queued Safe transaction (the owners can replace it by executing another transaction at the same nonce).
- A reverted cut changes nothing (atomic).
- After a successful cut the upgrade is forward-only: no inverse cut to the pre-pool SessionRouter while pool state exists, no initializer reset. A defect is fixed by deploying a new pool-aware facet and Replace-cutting it forward through the Safe the same way (`docs/stage-1-upgrade-runbook.md`, "If a check fails").

## Appendix E. Differences from the testnet runbook

- The owner is a Safe, so step 6 only builds the cut and steps 9 to 11 are the Safe proposal, signatures and execution; nobody sends the cut from a single wallet.
- Every Stage 1 script needs `STAGE1_NETWORK=base_mainnet` (default is Base Sepolia). `hardhat.stage1.config.ts` adds the `base_mainnet` network (and uses chain id 8453 for the local fork when the variable is set). The scripts read `deploy/data/config_base_mainnet.json` and refuse any chain id other than 8453 in that mode, and refuse 8453 in the default mode.
- Facets are deployed fresh (step 4); there are no pre-deployed mainnet addresses.
