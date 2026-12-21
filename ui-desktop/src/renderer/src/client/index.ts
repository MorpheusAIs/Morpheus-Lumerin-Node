import debounce from 'lodash/debounce';
import get from 'lodash/get';
import pickBy from 'lodash/pickBy';

import * as utils from './utils';
import keys from './keys';
import './sentry';

const createClient = function (createStore) {
  const reduxDevtoolsOptions = {
    // actionsBlacklist: ['price-updated$'],
    features: { dispatch: true },
    // maxAge: 100 // default: 50
  };

  const store = createStore(reduxDevtoolsOptions);

  const onUIReady = (payload) => {
    const debounceTime = get(
      payload,
      'data.config.statePersistanceDebounce',
      0,
    );

    // keysToPersist keys that are passed from global redux state to main process.
    // For now only chain data is used.
    // TODO: subscribe for changes only within listed branch of redux state
    const keysToPersist = ['chain'];

    store.subscribe(
      debounce(
        function () {
          const passedState = pickBy(store.getState(), function (_value, key) {
            return keysToPersist.includes(key);
          });

          utils
            .forwardToMainProcess('persist-state')(passedState)
            .catch((err) =>
              // eslint-disable-next-line no-console
              console.warn(`Error persisting state: ${err.message}`),
            );
        },
        debounceTime,
        { maxWait: 2 * debounceTime },
      ),
    );
  };

  window.ipcRenderer.on('ui-ready', onUIReady);

  const onTransactionLinkClick = (txHash) =>
    window.openLink('https://etherscan.io/tx/' + txHash);

  const onTermsLinkClick = () =>
    window.openLink(
      'https://github.com/Lumerin-protocol/WalletDesktop/blob/main/LICENSE',
    );

  const onHelpLinkClick = () => window.openLink('https://mor.org/fair-launch');

  const onLinkClick = (url) => window.openLink(url);

  const copyToClipboard = (text) =>
    Promise.resolve(window.copyToClipboard(text));

  const chatCompletion = async (payload) => {
    const requestId = window.crypto.randomUUID();
    let streamController;
    let settled = false;
    let unsubscribe = () => {};
    const body = new ReadableStream({
      start(controller) {
        streamController = controller;
        unsubscribe = window.chatStream.onEvent(requestId, (event) => {
          if (settled) return;
          if (event.kind === 'chunk') {
            const binary = window.atob(event.dataBase64);
            const chunk = new Uint8Array(binary.length);
            for (let index = 0; index < binary.length; index += 1) {
              chunk[index] = binary.charCodeAt(index);
            }
            controller.enqueue(chunk);
            return;
          }
          settled = true;
          unsubscribe();
          if (event.kind === 'error')
            controller.error(new Error(event.message));
          else controller.close();
        });
      },
      cancel() {
        if (settled) return;
        settled = true;
        unsubscribe();
        window.chatStream.cancel(requestId);
      },
    });

    try {
      const metadata = await window.chatStream.start(requestId, payload);
      return { ...metadata, body };
    } catch (error) {
      settled = true;
      unsubscribe();
      streamController?.error(error);
      throw error;
    }
  };

  const lockSendTransaction = () => {
    store.dispatch({
      type: 'allow-send-transaction',
      payload: { allowSendTransaction: false },
    });
  };

  const unlockSendTransaction = () => {
    store.dispatch({
      type: 'allow-send-transaction',
      payload: { allowSendTransaction: true },
    });
  };

  const onInit = () => {
    window.addEventListener('beforeunload', function () {
      utils.sendToMainProcess('ui-unload');
    });
    window.addEventListener('online', () => {
      store.dispatch({
        type: 'connectivity-state-changed',
        payload: { ok: true },
      });
    });
    window.addEventListener('offline', () => {
      store.dispatch({
        type: 'connectivity-state-changed',
        payload: { ok: false },
      });
    });
    return utils.sendToMainProcess('ui-ready');
  };

  const forwardedMethods = {
    // Main allows two 5s wallet reads and two 15s setup writes. Leave room for
    // their decided result and the local password commit instead of failing at 10s.
    onOnboardingCompleted: utils.forwardToMainProcess(
      'onboarding-completed',
      60000,
    ),
    suggestAddresses: utils.forwardToMainProcess('suggest-addresses'),
    validatePassword: utils.forwardToMainProcess('validate-password'),
    changePassword: utils.forwardToMainProcess('change-password'),
    onLoginSubmit: utils.forwardToMainProcess('login-submit'),
    // Transfers.
    //
    // These must comfortably EXCEED the proxy-router's own mining timeout
    // (lib.DefaultTxMineTimeout, currently 1 minute) — SendMOR/SendETH block on
    // WaitMinedWithTimeout, so the backend can legitimately take that long
    // before answering. An equal timeout on this side is a race: we would
    // report "Operation timed out" for a transaction that was broadcast and is
    // still mining, and the obvious user reaction is to send again. 90s leaves
    // the backend room to return its own success or timeout first, so the UI
    // always reflects a decided outcome.
    sendMor: utils.forwardToMainProcess('send-mor', 90000),
    sendEth: utils.forwardToMainProcess('send-eth', 90000),
    // Chat attachments. A large document can take a while to validate and
    // extract even though it crosses IPC as bounded binary, not base64.
    parseAttachment: utils.forwardToMainProcess('parse-attachment', 120000),
    // Multi-wallet. Switching restarts the proxy-router's session machinery,
    // so it gets a longer budget than a plain read.
    getWallets: utils.forwardToMainProcess('get-wallets', 20000),
    addHdWallet: utils.forwardToMainProcess('add-hd-wallet', 30000),
    importWallet: utils.forwardToMainProcess('import-wallet', 20000),
    switchWallet: utils.forwardToMainProcess('switch-wallet', 45000),
    removeWallet: utils.forwardToMainProcess('remove-wallet', 20000),
    renameWallet: utils.forwardToMainProcess('rename-wallet', 20000),
    clearCache: utils.forwardToMainProcess('clear-cache'),
    handleClientSideError: utils.forwardToMainProcess('handle-client-error'),
    logout: utils.forwardToMainProcess('logout'),
    getProxyRouterSettings: utils.forwardToMainProcess(
      'get-proxy-router-settings',
    ),
    getDefaultCurrencySetting: utils.forwardToMainProcess(
      'get-default-currency-settings',
    ),
    setDefaultCurrencySetting: utils.forwardToMainProcess(
      'set-default-currency-settings',
    ),
    saveProxyRouterSettings: utils.forwardToMainProcess(
      'save-proxy-router-settings',
    ),
    // NOTE: `get-marketplace-fee` and `claim-faucet` were removed here — neither
    // had a handler registered in the main process, so calling them hung until
    // the timeout and then failed with a generic "Operation timed out". Nothing
    // in the UI referenced them. If a faucet is reintroduced, register the IPC
    // channel in src/main/src/client/subscriptions/index.ts at the same time.
    getCustomEnvValues: utils.forwardToMainProcess('get-custom-env-values'),
    setCustomEnvValues: utils.forwardToMainProcess('set-custom-env-values'),
    getProfitSettings: utils.forwardToMainProcess('get-profit-settings'),
    setProfitSettings: utils.forwardToMainProcess('set-profit-settings'),
    getAutoAdjustPriceData: utils.forwardToMainProcess('get-auto-adjust-price'),
    setAutoAdjustPriceData: utils.forwardToMainProcess('set-auto-adjust-price'),
    getContractHashrate: utils.forwardToMainProcess('get-contract-hashrate'),
    // API Gateway
    // A cold full-registry read can legitimately exceed the generic 10s IPC
    // budget. Chat still needs the full list, so let the backend finish once
    // instead of timing out and immediately duplicating the same chain scan.
    getAllModels: utils.forwardToMainProcess('get-all-models', 120000),
    getModelsPage: utils.forwardToMainProcess('get-models-page', 30000),
    // One bid read per registered model behind a router-side cache. A warm
    // answer is instant; a cold sweep is on the order of the full-registry read
    // above, so it gets the same budget rather than the generic 10s one.
    getModelPrices: utils.forwardToMainProcess('get-model-prices', 120000),
    getProviders: utils.forwardToMainProcess('get-providers'),
    getLocalModels: utils.forwardToMainProcess('get-local-models'),
    getNodeConfig: utils.forwardToMainProcess('get-node-config'),
    updateEthNode: utils.forwardToMainProcess('update-eth-node'),
    getSessionsByUser: utils.forwardToMainProcess(
      'get-sessions-by-user',
      120000,
    ),
    getBidsByModel: utils.forwardToMainProcess('get-bids-by-model', 120000),
    getRatedBidsByModel: utils.forwardToMainProcess(
      'get-rated-bids-by-model',
      120000,
    ),
    getSessionDurationBounds: utils.forwardToMainProcess(
      'get-session-duration-bounds',
    ),
    estimateOpenSession: utils.forwardToMainProcess('estimate-open-session'),
    getBidInfo: utils.forwardToMainProcess('get-bid-info'),
    getSessionTee: utils.forwardToMainProcess('get-session-tee'),
    closeSession: utils.forwardToMainProcess('close-session', 120000),
    // No timeout for a TEE model: the node may need minutes to verify it. Giving
    // up earlier would report a failure for a session that still opens and locks
    // MOR.
    openSession: ({ isTee, ...data }) =>
      utils.sendToMainProcess('open-session', data, isTee ? null : 120000),
    getSessionsByProvider: utils.forwardToMainProcess(
      'get-sessions-by-provider',
      120000,
    ),
    getProviderClaimableBalance: utils.forwardToMainProcess(
      'get-provider-claimable-balance',
    ),
    claimProviderFunds: utils.forwardToMainProcess(
      'claim-provider-funds',
      120000,
    ),
    chatCompletion,
    selectIpfsDownloadFolder: () => window.ipfsDownload.selectFolder(),
    startIpfsDownload: ({ requestId, folderToken, cidHash }) =>
      window.ipfsDownload.start(requestId, folderToken, cidHash),
    cancelIpfsDownload: ({ requestId }) =>
      window.ipfsDownload.cancel(requestId),
    onIpfsDownloadEvent: ({ requestId, listener }) =>
      window.ipfsDownload.onEvent(requestId, listener),
    synthesizeSpeech: utils.forwardToMainProcess('synthesize-speech', 330000),
    transcribeAudio: utils.forwardToMainProcess('transcribe-audio', 330000),
    getVideoGuide: utils.forwardToMainProcess('get-video-guide', 60000),
    quoteVideoJob: utils.forwardToMainProcess('quote-video-job', 60000),
    // Longer than the node's two create attempts against a slow provider.
    createVideoJob: utils.forwardToMainProcess('create-video-job', 300000),
    getVideoJobs: utils.forwardToMainProcess('get-video-jobs'),
    // No timeout: main fails a download that stalls, not one that is slow.
    loadVideoClip: utils.forwardToMainProcess('load-video-clip', null),
    // No timeout: the save dialog waits for the user.
    saveVideoClip: utils.forwardToMainProcess('save-video-clip', null),

    getTransactions: utils.forwardToMainProcess('get-transactions'),
    getBalances: utils.forwardToMainProcess('get-balances'),
    getRates: utils.forwardToMainProcess('get-rates'),
    getTodaysBudget: utils.forwardToMainProcess('get-todays-budget'),
    getTokenSupply: utils.forwardToMainProcess('get-supply'),
    // Chat History
    getChatHistoryTitles: utils.forwardToMainProcess('get-chat-history-titles'),
    getChatHistory: utils.forwardToMainProcess('get-chat-history', 750000),
    deleteChatHistory: utils.forwardToMainProcess(
      'delete-chat-history',
      750000,
    ),
    updateChatHistoryTitle: utils.forwardToMainProcess(
      'update-chat-history-title',
      750000,
    ),
    // Failover
    getFailoverSetting: utils.forwardToMainProcess(
      'get-failover-setting',
      750000,
    ),
    setFailoverSetting: utils.forwardToMainProcess(
      'set-failover-setting',
      750000,
    ),
    checkProviderConnectivity: utils.forwardToMainProcess(
      'check-provider-connectivity',
      750000,
    ),

    // IPFS
    getIpfsVersion: utils.forwardToMainProcess('get-ipfs-version', 750000),
    pinIpfsFile: utils.forwardToMainProcess('pin-ipfs-file', 750000),
    unpinIpfsFile: utils.forwardToMainProcess('unpin-ipfs-file', 750000),
    addFileToIpfs: utils.forwardToMainProcess('add-file-to-ipfs', 750000),
    getIpfsPinnedFiles: utils.forwardToMainProcess(
      'get-ipfs-pinned-files',
      750000,
    ),

    // Agents
    getAgentUsers: utils.forwardToMainProcess('get-agent-users', 750000),
    confirmDeclineAgentUser: utils.forwardToMainProcess(
      'confirm-decline-agent-user',
      750000,
    ),
    removeAgentUser: utils.forwardToMainProcess('remove-agent-user', 750000),
    getAgentTxs: utils.forwardToMainProcess('get-agent-txs', 750000),
    revokeAgentAllowance: utils.forwardToMainProcess(
      'revoke-agent-allowance',
      750000,
    ),
    getAgentAllowanceRequests: utils.forwardToMainProcess(
      'get-agent-allowance-requests',
      750000,
    ),
    confirmDeclineAgentAllowanceRequest: utils.forwardToMainProcess(
      'confirm-decline-agent-allowance-request',
      750000,
    ),

    // Startup services
    startServices: utils.forwardToMainProcess('start-services', 750000),
    restartService: utils.forwardToMainProcess('restart-service', 750000),
    pingService: utils.forwardToMainProcess('ping-service', 750000),
    quitApp: utils.forwardToMainProcess('quit-app', 750000),
  };

  const api = {
    ...utils,
    ...forwardedMethods,
    isValidMnemonic: keys.isValidMnemonic,
    createMnemonic: keys.createMnemonic,
    onTermsLinkClick,
    onTransactionLinkClick,
    copyToClipboard,
    onHelpLinkClick,
    getAppVersion: window.getAppVersion,
    onLinkClick,
    onInit,
    store,
    lockSendTransaction,
    unlockSendTransaction,
  };

  return api;
};

export default createClient;
export type Client = ReturnType<typeof createClient>;
