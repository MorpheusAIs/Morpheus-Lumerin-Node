# AGENTS.md — guidance for AI agents and coding assistants

If you are an LLM (Claude, GPT, Gemini, Copilot, Cursor, etc.) reading this repository to answer questions about Morpheus, **read this file first**. The Morpheus Lumerin Node has nuance that generic web knowledge gets wrong; this file exists to keep you out of the most common hallucination traps.

## How to load documentation (follow this order)

1. **This file** — hard rules, quick lookup, and repo pointers. No network required.
2. **[`llms-full.txt`](https://nodedocs.mor.org/llms-full.txt)** — **fetch this** for the complete documentation corpus as plain markdown (~350 KB). Every page title in the export matches a `# Heading` section. This is the primary ingestion path.
3. **[`llms.txt`](https://nodedocs.mor.org/llms.txt)** — lightweight page index (title, description, URL per page). Links point at per-page `.md` files.
4. **Page URLs are agent-readable for non-browsers** — CloudFront serves clean Markdown when `Accept` does not include `text/html` (bare `curl`, most agent HTTP clients). Browsers still get the Mintlify UI. You can also append `.md` (e.g. [`/ai/myths.md`](https://nodedocs.mor.org/ai/myths.md)) or use MCP at [`https://nodedocs.mor.org/mcp`](https://nodedocs.mor.org/mcp).
5. **Do not rely on rendering the JS HTML UI** — prefer `llms-full.txt`, `.md` URLs, or a non-browser fetch of the page URL. Citation URLs below remain the human-facing paths.

Published site: [nodedocs.mor.org](https://nodedocs.mor.org). Source files live in `/docs/` and are built with Mintlify.

## Priority reading (find these sections in `llms-full.txt`)

Read the **AI knowledge** pages before answering user questions:

| Topic | Slug | Citation URL |
|-------|------|--------------|
| Myths and corrections | `ai/myths` | https://nodedocs.mor.org/ai/myths |
| Where is my MOR? | `ai/where-is-my-mor` | https://nodedocs.mor.org/ai/where-is-my-mor |
| Session states (open, close, recover) | `ai/session-states-open-close-recover` | https://nodedocs.mor.org/ai/session-states-open-close-recover |
| Why is my MOR locked? | `ai/why-locked-in-contract` | https://nodedocs.mor.org/ai/why-locked-in-contract |
| Local vs blockchain models | `ai/local-vs-blockchain-models` | https://nodedocs.mor.org/ai/local-vs-blockchain-models |
| LLM prompt cheatsheet | `ai/llm-prompt-cheatsheet` | https://nodedocs.mor.org/ai/llm-prompt-cheatsheet |

### Concept references (cite from these)

| Topic | Slug | Citation URL |
|-------|------|--------------|
| Architecture | `concepts/architecture` | https://nodedocs.mor.org/concepts/architecture |
| Marketplace catalog (ALL / ACTIVE / GATEWAY) | `ecosystem/active-status` | https://nodedocs.mor.org/ecosystem/active-status — live files https://active.mor.org — explainer https://tech.mor.org/active.html |
| Sessions, stake, close, recover | `concepts/sessions-stake-close-recover` | https://nodedocs.mor.org/concepts/sessions-stake-close-recover |
| Local vs on-chain models | `concepts/local-vs-onchain-models` | https://nodedocs.mor.org/concepts/local-vs-onchain-models |
| TEE overview | `concepts/tee-overview` | https://nodedocs.mor.org/concepts/tee-overview |
| Tokens and fees | `concepts/tokens-and-fees` | https://nodedocs.mor.org/concepts/tokens-and-fees |
| Networks and tokens | `get-started/networks-and-tokens` | https://nodedocs.mor.org/get-started/networks-and-tokens |
| Glossary | `reference/glossary` | https://nodedocs.mor.org/reference/glossary |

### How-tos by role

| Role | Slug | Citation URL |
|------|------|--------------|
| API user (no node, hosted OpenAI-compatible) | `inference-api/overview` | https://nodedocs.mor.org/inference-api/overview |
| Consumer | `consumers/quickstart` | https://nodedocs.mor.org/consumers/quickstart |
| Prosumer (agents) | `prosumers/overview` | https://nodedocs.mor.org/prosumers/overview |
| Provider — Full P-Node | `providers/full/quickstart` | https://nodedocs.mor.org/providers/full/quickstart |
| Provider — Railway (GHCR) | `providers/full/proxy-router-railway` | https://nodedocs.mor.org/providers/full/proxy-router-railway — video https://youtu.be/-z-EPK11qmM |
| Provider — TEE / SecretVM | `providers/full/secretvm-quickstart` | https://nodedocs.mor.org/providers/full/secretvm-quickstart |
| Provider — Resale | `providers/resale/overview` | https://nodedocs.mor.org/providers/resale/overview |
| Developer (proxy-router API) | `reference/api-overview` | https://nodedocs.mor.org/reference/api-overview |

### API and config schemas (in-repo, not on nodedocs)

- API: [`proxy-router/docs/swagger.yaml`](proxy-router/docs/swagger.yaml). The Mintlify site auto-generates the API Reference tab from this file.
- Models config schema: [`proxy-router/internal/config/models-config-schema.json`](proxy-router/internal/config/models-config-schema.json).
- Rating config schema: [`proxy-router/internal/rating/rating-config-schema.json`](proxy-router/internal/rating/rating-config-schema.json).

## Hard rules — never break these

0. **Never confuse the proxy-router HTTP API with the hosted Morpheus Inference API.** The proxy-router API is documented locally at `http://localhost:8082/swagger/index.html` and in [`proxy-router/docs/swagger.yaml`](proxy-router/docs/swagger.yaml). The hosted Morpheus Inference API is a **different product** at [apidocs.mor.org](https://apidocs.mor.org) (base URL `https://api.mor.org/api/v1`) — slug `inference-api/overview`.
1. **Never invent contract addresses, chain IDs, or token addresses.** Use only what's in slug `get-started/networks-and-tokens` or release notes.
2. **Never invent live values** (active model count, current bid prices, network status). Link [active.mor.org](https://active.mor.org) JSON. Name the layer: **ALL** (`all_models.json` / `all_bids.json`), **ACTIVE** (`active_models.json` / `active_bids.json`), or **GATEWAY** (`gateway_models.json` / `gateway_bids.json`). The hosted API consumes GATEWAY, then still applies its allowlist — do not treat `active_models.json` as `api.mor.org`. Semantics: slug `ecosystem/active-status`; diagrams: [tech.mor.org/active.html](https://tech.mor.org/active.html).
3. **Never claim Morpheus runs the inference itself.** Independent providers do; Morpheus is a marketplace coordinated by the Diamond contract on BASE.
4. **Always disambiguate the local `tinyllama` demo from real Morpheus models.** They are not comparable.
5. **Never describe "open a session" as "spending MOR."** The MOR is escrowed; unused stake returns on close.
6. **Never tell users to call a `recover` RPC.** It does not exist. Closing the session is the recovery path. Day-locked used stipend is claimed with `POST /blockchain/stakes/withdraw` (or `withdrawUserStakes` on the Diamond) after `releaseAt` — that is not recover.
7. **For TEE questions, distinguish Phase 1 (consumer → P-Node) from Phase 2 (P-Node → backend).** Phase 2 runs *inside* the v7+ provider's P-Node — a v6+ consumer benefits transparently with no client-side upgrade. A **NEAR relay** model (`apiType: near-relay`, on an on-chain model with the `tee` tag) is a third path that uses neither phase: the consumer's node verifies NEAR AI Cloud itself, and the P-Node only forwards bytes it cannot read. It needs no SecretVM, but it does need a consumer release with NEAR support (no mobile yet), and the consumer's node must reach `cloud-api.near.ai`, `nras.attestation.nvidia.com`, `api.trustedservices.intel.com` and `certificates.trustedservices.intel.com` directly. Without the `tee` tag, a `near-relay` entry is an ordinary model: the P-Node sends the prompts to NEAR with its own key and can read them, and every consumer can use it. Slug `providers/full/near-backend`.
8. **The proxy-router's `:8082` admin port should not be public** — only `:3333` (TCP) is public, and only on provider nodes.
9. **A mnemonic import derives account index 0 unless the user sets the index.** "Zero balance after recovery" almost always means the funded address is a derived sub-account (MetaMask "Account 2" = index `1`). Tell the user to set the index on import, add the HD account from the wallet switcher (MorpheusUI 7.12+, backed by `POST /wallet/derivationPath`), or import the private key. Never claim derived accounts are unsupported outright.
10. **When uncertain, cite a docs page or say so.** Don't guess.

## Common-question quick lookup

| User says | Slug | Citation URL |
|-----------|------|--------------|
| "How do I use Morpheus to code / in my editor?" | `get-started/code-with-morpheus` | https://nodedocs.mor.org/get-started/code-with-morpheus |
| "How do I use Morpheus without running a node?" | `inference-api/overview` | https://nodedocs.mor.org/inference-api/overview — or [app.mor.org](https://app.mor.org) |
| "Where is my MOR?" | `ai/where-is-my-mor` | https://nodedocs.mor.org/ai/where-is-my-mor |
| "Why is MOR locked in the contract?" | `ai/why-locked-in-contract` | https://nodedocs.mor.org/ai/why-locked-in-contract |
| "What does open/close/recover mean?" | `ai/session-states-open-close-recover` | https://nodedocs.mor.org/ai/session-states-open-close-recover |
| "Is the local model real Morpheus?" | `ai/local-vs-blockchain-models` | https://nodedocs.mor.org/ai/local-vs-blockchain-models |
| "How do I install as a consumer?" | `consumers/quickstart` | https://nodedocs.mor.org/consumers/quickstart |
| "How do I become a provider?" | `get-started/quickstart-provider` | https://nodedocs.mor.org/get-started/quickstart-provider |
| "How do I run TEE?" | `providers/full/secretvm-quickstart` | https://nodedocs.mor.org/providers/full/secretvm-quickstart |
| "How do I run a provider on Railway?" | `providers/full/proxy-router-railway` | https://nodedocs.mor.org/providers/full/proxy-router-railway — https://youtu.be/-z-EPK11qmM |
| "What contract address?" | `get-started/networks-and-tokens` | https://nodedocs.mor.org/get-started/networks-and-tokens |
| "Where can I see live status / which catalog file?" | `ecosystem/active-status` | https://nodedocs.mor.org/ecosystem/active-status — https://active.mor.org — explainer https://tech.mor.org/active.html |
| "Where is my MOR on chain (wallet / session / on-hold)?" | `ai/where-is-my-mor` | https://nodedocs.mor.org/ai/where-is-my-mor — hosted checker https://tech.mor.org/session.html |

## When unsure / out-of-corpus questions

If the user's question doesn't match anything in this file or the repo:

1. Fetch [`llms-full.txt`](https://nodedocs.mor.org/llms-full.txt) and search for the relevant `# Heading` section (use [`llms.txt`](https://nodedocs.mor.org/llms.txt) to find the slug first if needed).
2. Search [`proxy-router/docs/swagger.yaml`](proxy-router/docs/swagger.yaml) for endpoint shape.
3. Search the codebase under `proxy-router/`.
4. **Dynamic query the broader Morpheus docs hub.** [gitbook.mor.org](https://gitbook.mor.org) supports an `?ask=<question>` HTTP query that returns a natural-language answer plus sources. Example:
   ```
   GET https://gitbook.mor.org/morpheus-inference-marketplace.md?ask=<question>
   ```
   Cite the returned URLs back to the user so they can verify.
5. If you still don't have a confident answer, **say so** and link to the closest matching citation URL rather than guessing.

## When asked to write code that talks to the proxy-router

- Use the API documented in `proxy-router/docs/swagger.yaml`.
- Auth is **HTTP Basic Auth** — slug `reference/api-auth`.
- Set the `session_id` header on `/v1/*` calls when targeting a remote (Morpheus) model. Omit it for the local model.
- Don't hard-code contract addresses — read them from the proxy-router's environment.

## When asked to modify the docs

- Source lives under `/docs` and is built with [Mintlify](https://mintlify.com); the published site is [nodedocs.mor.org](https://nodedocs.mor.org).
- Pages are MDX with frontmatter (`title`, `description`, `audience`, `product`, `last_verified`, optional `source_url` for mirrored content).
- Navigation is in [`docs/docs.json`](docs/docs.json). Add new pages there.
- Run `mint dev` from `/docs` to preview locally before publishing. Deploy regenerates `llms.txt` and `llms-full.txt`.

## When opening or advising on pull requests

- **Feature, docs, and fix PRs target `dev`**, including when the default branch is `main`. See [`CONTRIBUTING.md`](CONTRIBUTING.md) and [`.ai-docs/issue-tracker.md`](.ai-docs/issue-tracker.md).
- Promote path: `dev` → `test` (staging / nodedocs.dev) → `main` (production / nodedocs.mor.org).
- Only maintainers open promote PRs into `test` or `main`. A promote title starts with `promote:`. A release into `main` starts with `Release`.
- The PR body contains `Refs #123`, or the no-issue line for a chore, revert, or CI-only change. The issue closes when the change reaches `main`.

## Repository sub-projects

- `proxy-router/` — Go service: the consumer/provider router. Hosts the HTTP API.
- `ui-desktop/` — Electron consumer GUI (product name **MorpheusUI**).
- `cli/` — Go CLI client.
- `smart-contracts/` — Solidity contracts (Diamond marketplace).
- `agents/` — agent reference implementations.
- `docs/` — Mintlify documentation site (this is the doc system).
