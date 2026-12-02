# Stage 1 diamond upgrade: Base Sepolia (testnet) execution steps

Upgrades the existing testnet diamond to the Stage 1 contracts (pooled sessions, provider debt and payout target). One transaction, sent by the diamond owner. The upgrade only goes forward; it cannot be undone (see Appendix D).

## TL;DR: 8 steps

- [ ] **1.** Check out `test`, `yarn install --frozen-lockfile`, `yarn compile`. Check: `scripts/stage1` exists.
- [ ] **2.** Run `code-hashes.ts`. Check: the 5 hashes match the reference.
- [ ] **3.** Get the 5 facet addresses: deploy with `CONFIRM_DEPLOY=1 … deploy-facets.ts` (A) or write `stage1-facets.json` (B). Check: 5 addresses in `stage1-facets.json`.
- [ ] **4.** Run `verify-bytecode.ts`. Check: all 5 `MATCH`.
- [ ] **5.** Run `print-cut.ts`. Check: `PREFLIGHT OK` and `wrote stage1-cut.json`.
- [ ] **6.** Send the cut from the owner wallet (one transaction, `tx.data` of `stage1-cut.json`). Check: status 1; save the tx hash.
- [ ] **7.** Run `postcheck.ts`. Check: `routing: 66/66` and `POSTCHECK OK`.
- [ ] **8.** Save the tx hash and the `POSTCHECK OK` output.

Details for each step are below. If any check fails, stop and investigate.

|                                                      |                                                             |
| ---------------------------------------------------- | ----------------------------------------------------------- |
| Network                                              | Base Sepolia, chain id **84532**                            |
| Diamond (proxy)                                      | `0xA328196f2438DADA5ab729E39388D86896c27c85`                |
| Owner wallet (the only wallet that can send the cut) | `0x94C58f682A9A518EfF83c7B53F3738294bB0F357`                |
| Branch                                               | `test` (run everything from the `test` branch)              |
| Cost                                                 | A few cents of Base Sepolia ETH (the cut is about 4.5M gas) |

You need: git, Node 22 or newer, yarn, jq, the owner wallet (hardware wallet or any wallet that can send raw data), and any funded Base Sepolia wallet to deploy the facets (the owner wallet works).

**Never paste a private key or seed phrase anywhere except your own wallet or your own terminal. Nobody should ask you for one.**

Run every command from the `smart-contracts` folder. The scripts use the public Base Sepolia RPC by default; set `RPC_URL` to use your own.

## Steps

### 1. Get the code (branch `test`)

```bash
git clone https://github.com/MorpheusAIs/Morpheus-Lumerin-Node.git
cd Morpheus-Lumerin-Node
git fetch origin test
git checkout test
git pull
cd smart-contracts
yarn install --frozen-lockfile
yarn compile
```

Check: `ls scripts/stage1` lists `cut-lib.ts print-cut.ts deploy-facets.ts verify-bytecode.ts postcheck.ts code-hashes.ts fork-rehearsal.ts`. If the folder is missing, the Stage 1 tooling has not been promoted to `test` yet: stop.

### 2. Confirm your build matches the reference

```bash
npx hardhat run scripts/stage1/code-hashes.ts
```

Check: the five hashes equal these exactly (otherwise stop: your build differs from the reference; re-run step 1 from a clean checkout and `yarn install --frozen-lockfile`):

```
SessionRouter                        0x75fcaa55b91472870f1506ef1482ea7aa0ac5ea254ddd3154010f4e1d20d344c
ProviderPayouts                      0x8008db19e8a78b6bed432b2aa74d47359219e721314445ac3b31c0d3a3e0e562
DelegateStaking                      0x1bda9d315dfd2af9861e70ef70e47db4b6d222acfe91583385ff0589b1d097bb
DelegateStakingFunding               0xf6cbcc8ae96c8bcea506d4db6eaab54b51ad09fbc3df15dc662b87e8ef2f3fd1
LinearDistributionIntervalDecrease   0x74ca2328a03e1bd827238f6c8c5b73e6489921eae9535956fc38cbd4c5c26bae
```

### 3. Get the five contract addresses (pick A or B)

**A. Deploy them (any funded wallet).** The key stays in your own terminal.

```bash
export PRIVATE_KEY=<deployer private key, your terminal only>
CONFIRM_DEPLOY=1 npx hardhat --config hardhat.stage1.config.ts run scripts/stage1/deploy-facets.ts --network base_sepolia
unset PRIVATE_KEY
```

`CONFIRM_DEPLOY=1` is required (without it the script only prints what it would do), the wallet needs at least 0.01 ETH, and the script stops if `stage1-facets.json` already exists unless you also set `OVERWRITE=1`. The script refuses any chain other than Base Sepolia (84532) unless `STAGE1_NETWORK=base_mainnet` is set (see the mainnet runbook).

Tip: put a space before the `export` line if your shell ignores history lines that start with a space, or clear your shell history afterwards.

Check: it prints five addresses (`LinearDistributionIntervalDecrease`, `SessionRouter`, `ProviderPayouts`, `DelegateStaking`, `DelegateStakingFunding`) and `wrote stage1-facets.json`.

**B. Use already-deployed addresses.** Create `stage1-facets.json` in this folder:

```json
{
  "chainId": 84532,
  "LinearDistributionIntervalDecrease": "0x...",
  "sessionRouter": "0x...",
  "providerPayouts": "0x...",
  "delegateStaking": "0x...",
  "delegateStakingFunding": "0x..."
}
```

### 4. Check the deployed code matches the repo build

```bash
npx hardhat --config hardhat.stage1.config.ts run scripts/stage1/verify-bytecode.ts --network base_sepolia
```

Check: five lines, all starting `MATCH`. Any `MISMATCH`: stop.

### 5. Build the cut and run the safety check (sends nothing)

```bash
FACETS=stage1-facets.json npx hardhat --config hardhat.stage1.config.ts run scripts/stage1/print-cut.ts
```

Check, in the output:

- `owner=0x94C58f682A9A518EfF83c7B53F3738294bB0F357 (EOA)`
- `legacyFacet=0xF97A27bd569d77B45050d32F12D39265aDD9398C (29 selectors)`
- five group lines with counts 20, 9, 7, 3, 27
- `initData=0x81db0c1d`
- `PREFLIGHT OK` and `wrote stage1-cut.json`

If it prints `PREFLIGHT FAILED`, stop and investigate; save the full output. Do not send the cut.

### 6. Send the cut from the owner wallet (one transaction)

Check the owner wallet has gas: `cast balance 0x94C58f682A9A518EfF83c7B53F3738294bB0F357 --ether --rpc-url https://sepolia.base.org` should show at least 0.001. Then, from the owner wallet `0x94C58f68…0F357` on Base Sepolia (84532):

- **Wallet app with a raw-data field (MetaMask: Send, paste the diamond address, set amount 0, Advanced, Transaction data / Hex data; Rabby and Frame have an equivalent field):** To `0xA328196f2438DADA5ab729E39388D86896c27c85`, Value `0`, Data = the output of `jq -r .tx.data stage1-cut.json`. Send one transaction. Do not split it.
- **Foundry `cast` with a hardware wallet:**
  ```bash
  cast wallet address --ledger        # must print 0x94C58f682A9A518EfF83c7B53F3738294bB0F357
  cast send 0xA328196f2438DADA5ab729E39388D86896c27c85 \
    --data "$(jq -r .tx.data stage1-cut.json)" \
    --ledger --from 0x94C58f682A9A518EfF83c7B53F3738294bB0F357 \
    --rpc-url https://sepolia.base.org
  ```
  Check: the transaction status is success (`status 1`). Save the transaction hash.

If it reverts, nothing changed. Stop, save the revert message and investigate. Do not retry until the cause is understood.

### 7. Verify

```bash
FACETS=stage1-facets.json npx hardhat --config hardhat.stage1.config.ts run scripts/stage1/postcheck.ts
```

Check: `routing: 66/66`, `facets() lists 8 facets`, `ok: __ProviderPayouts_init replay reverts`, `POSTCHECK OK`.

Optional spot checks with `cast` (read-only):

```bash
D=0xA328196f2438DADA5ab729E39388D86896c27c85; R=https://sepolia.base.org
cast call $D "facetAddress(bytes4)(address)" 0x15624cf6 --rpc-url $R   # openSessionFromPool -> your DelegateStaking address
cast call $D "facetAddress(bytes4)(address)" 0xfc923e7b --rpc-url $R   # setPayoutTarget -> your ProviderPayouts address
cast call $D "owner()(address)" --rpc-url $R                           # still 0x94C58f68...0F357
```

### 8. Report back

Save the cut transaction hash and the `POSTCHECK OK` output. Done.

---

## Appendix A. What the cut does

One `diamondCut((address,uint8,bytes4[])[],address,bytes)` on the diamond, 66 selectors, no Remove: Replace 20 (SessionRouter) and 9 (views moved to ProviderPayouts); Add 7 (ProviderPayouts), 3 (DelegateStaking), 27 (DelegateStakingFunding). Init call: `__ProviderPayouts_init()` (`0x81db0c1d`) on the new ProviderPayouts facet, in the same transaction. `__SessionRouter_init` must never be called again. The script builds the cut from the compiled ABIs, aborts on a repeated selector, and checks the live diamond first (every Replace selector on the one legacy facet `0xF97A27bd…398C`, every Add selector absent). Sources: `docs/stage-1-upgrade-runbook.md`, `test/helpers/deployers/diamond/facets/diamond-upgrade.ts`.

## Appendix B. Verified against the live diamond (2026-12-02)

- Diamond code present; `owner()` is `0x94C58f68…0F357`, an EOA (no contract code); `getFundingAccount()` is the same address.
- Live facets (5): ProviderRegistry `0x9D4e2D1c…6c01`, ModelRegistry `0xb384a71b…b035`, Marketplace `0x1053fe44…6a3c`, Delegation `0x23949365…7932`, legacy SessionRouter `0xF97A27bd…398C` (29 selectors). Each matches the repo build at the pinned commit (bytecode with metadata stripped and library address masked).
- Owner wallet: 0.0708 Base Sepolia ETH; funding account holds 97.44 MOR (`0x5C80Ddd1…FfA3`) with a maximum allowance to the diamond. Gas price about 0.006 gwei, so the cut costs far less than 0.001 ETH.
- Rehearsal on a fork of the live chain: the same commands as steps 3 to 7 (deploy, verify, print-cut, send with `cast send --data`, postcheck) all passed; cut gas 4,453,874; 66/66 selectors routed; 8 facets after; legacy views unchanged; init replay reverts (`Initializable: contract is already initialized`).
- Reproduce with `anvil --fork-url https://sepolia.base.org --port 8546` and `npx hardhat --config hardhat.stage1.config.ts run scripts/stage1/fork-rehearsal.ts --network localfork`. The rehearsal refuses to run on the real network.

## Appendix C. Files

`hardhat.stage1.config.ts` (networks: `base_sepolia` with `RPC_URL` and `PRIVATE_KEY` from your shell, `localfork` for rehearsal) and `scripts/stage1/`: `cut-lib.ts`, `print-cut.ts`, `deploy-facets.ts` (the only script that sends transactions; deploy only), `verify-bytecode.ts`, `postcheck.ts`, `code-hashes.ts`, `fork-rehearsal.ts`. Outputs `stage1-facets.json` and `stage1-cut.json` are git-ignored.

## Appendix D. If something goes wrong

- Before step 6: deployed facets are inert; abandon them.
- A reverted cut changes nothing (atomic).
- After a successful cut the upgrade is forward-only: no inverse cut to the pre-pool SessionRouter while pool state exists, no initializer reset. A defect is fixed by deploying a new pool-aware facet and Replace-cutting it forward (`docs/stage-1-upgrade-runbook.md`, "If a check fails").

## Appendix E. Mainnet

See [stage-1-mainnet-cut-runbook.md](stage-1-mainnet-cut-runbook.md). The mainnet diamond is owned by a Safe, so the cut is a Safe transaction rather than a single wallet send.
