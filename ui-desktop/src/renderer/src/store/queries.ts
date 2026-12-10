// Centralized react-query keys so that data shared across tabs (models,
// providers, sessions, balances, transactions) dedupes against a single cache
// entry instead of every tab refetching on mount.
//
// Keys are intentionally stable and parameterized only by values that change
// the result (e.g. the wallet address). The query *functions* live next to the
// components/HOCs that own the proxy-router fetch logic and are passed inline to
// `useQuery`, since they close over the IPC client + chain config.
export const queryKeys = {
  // Chat's supplemental startup reads stay separate from the shared model
  // registry, so the picker is not held behind provider/funding responses.
  localModels: ['localModels'] as const,
  chatFunding: (address?: string) => ['chatFunding', address ?? ''] as const,
  // Active bids are loaded only for the marketplace model the user selects.
  // The wallet belongs in the key because consumers must not select their own
  // provider bid, so the filtered result can differ after switching wallets.
  modelBids: (address?: string, modelId?: string) =>
    ['modelBids', address ?? '', modelId ?? ''] as const,
  // Bids ordered by the router's own score. Kept separate from modelBids: the
  // active list is unordered and includes providers the router would skip, so
  // it cannot answer "which provider will this open against, and at what
  // price". Same wallet reasoning applies.
  ratedModelBids: (address?: string, modelId?: string) =>
    ['ratedModelBids', address ?? '', modelId ?? ''] as const,
  // Every model's live price range, swept once by the router so the picker can
  // be ordered by cost. The wallet belongs in the key for the same reason it
  // does above: the router leaves this wallet's own bids out of the range,
  // because a price the user cannot pay has no business setting the bottom of
  // a list labelled "cheapest".
  modelPrices: (address?: string) => ['modelPrices', address ?? ''] as const,
  // The contract's session length range. Owner settable, so it is read rather
  // than hardcoded, but it changes rarely enough to cache broadly.
  sessionDurationBounds: ['sessionDurationBounds'] as const,
  // raw on-chain user sessions (paginated) — shared by Chat + Wallet
  sessions: (address?: string) => ['sessions', address ?? ''] as const,
  // How a session was opened and the signature check of its last reply.
  sessionTee: (sessionId?: string) => ['sessionTee', sessionId ?? ''] as const,
  // saved chat-history titles (local proxy-router index)
  chatTitles: ['chatTitles'] as const,
  // wallet ETH/MOR balances (+ MOR rate)
  balances: (address?: string) => ['balances', address ?? ''] as const,
  // Blockscout transaction history
  transactions: (address?: string) => ['transactions', address ?? ''] as const,
  // Raw on-chain model registry shared by Models and Chat/New Chat.
  allModels: ['allModels'] as const,
  // The Models screen loads the registry incrementally for a fast first paint.
  modelPages: ['modelPages'] as const,
  // Video jobs the local node tracks, newest first.
  videoJobs: ['videoJobs'] as const,
  // A video model's job guide from its providers' pongs. The wallet belongs in
  // the key because this wallet's own bids are left out.
  videoGuide: (address?: string, modelId?: string) =>
    ['videoGuide', address ?? '', modelId ?? ''] as const,
  // Every provider's price for a job with these settings.
  videoQuote: (modelId: string, settings: string) =>
    ['videoQuote', modelId, settings] as const,
  // local IPFS node version / connectivity
  ipfsVersion: ['ipfsVersion'] as const,
  // IPFS-pinned model files
  pinnedFiles: ['pinnedFiles'] as const,
  // Provider Hub renders the session rows first; slower claimable balances are
  // a separate cache so they cannot hold the entire page hostage.
  providerSessions: (providerId?: string) =>
    ['providerSessions', providerId ?? ''] as const,
  providerBalances: (providerId?: string, sessionIds?: readonly string[]) =>
    sessionIds
      ? ([
          'providerBalances',
          providerId ?? '',
          [...sessionIds].sort().join(','),
        ] as const)
      : (['providerBalances', providerId ?? ''] as const),
  // Agent access and allowance requests are fetched together and cached when
  // navigating away from the Agents tab.
  agents: (address?: string) => ['agents', address ?? ''] as const,
  // registry of known wallets + which one the proxy-router currently holds.
  // Intentionally NOT parameterised by address: this is the list that tells you
  // what the address could be.
  wallets: ['wallets'] as const,
};

const isClosedSession = (item: any) =>
  item.ClosedAt || new Date().getTime() > item.EndsAt * 1000;

/** Number of sessions still open. Used to warn before switching wallets. */
export const countOpenSessions = (sessions: any[] | undefined): number => {
  if (!Array.isArray(sessions)) {
    return 0;
  }
  try {
    return sessions.filter((s) => s && !isClosedSession(s)).length;
  } catch (e) {
    return 0;
  }
};

// Sum of stake locked in currently-open sessions, in whole MOR (2 decimals).
// Mirrors the previous withDashboardState.getStakedFunds computation but works
// off the shared sessions cache instead of issuing its own paginated fetch.
export const computeStakedFunds = (sessions: any[] | undefined): string => {
  if (!sessions) {
    return '0';
  }
  try {
    const openSessions = sessions.filter((s) => !isClosedSession(s));
    const sum = openSessions.reduce((curr, next) => curr + next.Stake, 0);
    return (sum / 10 ** 18).toFixed(2);
  } catch (e) {
    console.log('Error', e);
    return '0';
  }
};
