package main

import (
	"context"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/aiengine"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/apibus"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/apidetect"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/attestation"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/authapi"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/blockchainapi"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/chatstorage"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/config"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/handlers/httphandlers"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/interfaces"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/modelhealth"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearai"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/proxyapi"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/proxyctl"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/contracts"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/ethclient"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/keychain"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/multicall"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/registries"
	sessionrepo "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/session"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/transport"
	wlt "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/wallet"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/storages"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/system"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/walletapi"

	docs "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/docs"
	"github.com/ethereum/go-ethereum/common"
)

var (
	ErrConnectToEthNode = fmt.Errorf("cannot connect to ethereum node")
)

func main() {
	err := start()
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	os.Exit(0)
}

func start() error {
	valid, err := config.NewValidator()
	if err != nil {
		return err
	}

	var cfg config.Config
	err = config.LoadConfig(&cfg, &os.Args, valid)
	if err != nil {
		return err
	}

	fmt.Printf("Loaded config: %+v\n", cfg.GetSanitized())

	mainLogFilePath := ""
	logFolderPath := ""
	appStartTime := time.Now()

	if cfg.Log.FolderPath != "" {
		folderName := lib.SanitizeFilename(appStartTime.Format("2006-01-02T15-04-05Z07:00"))
		logFolderPath = filepath.Join(cfg.Log.FolderPath, folderName)
		err = os.MkdirAll(logFolderPath, os.ModePerm)
		if err != nil {
			return err
		}

		mainLogFilePath = filepath.Join(logFolderPath, "main.log")
	}

	if cfg.Web.PublicUrl != "" {
		hostWithoutProtocol := cfg.Web.PublicUrl
		if u, err := url.Parse(cfg.Web.PublicUrl); err == nil {
			hostWithoutProtocol = u.Host
		}
		docs.SwaggerInfo.Host = hostWithoutProtocol
	} else if cfg.Web.Address != "" {
		docs.SwaggerInfo.Host = cfg.Web.Address
	}
	docs.SwaggerInfo.Version = config.BuildVersion

	docs.SwaggerInfo.Version = config.BuildVersion

	log, err := lib.NewLogger(cfg.Log.LevelApp, cfg.Log.Color, cfg.Log.IsProd, cfg.Log.JSON, mainLogFilePath)
	if err != nil {
		return err
	}

	appLog := log.Named("APP")

	tcpLog, err := lib.NewLogger(cfg.Log.LevelTCP, cfg.Log.Color, cfg.Log.IsProd, cfg.Log.JSON, mainLogFilePath)
	if err != nil {
		return err
	}

	contractLogStorage := lib.NewCollection[*interfaces.LogStorage]()

	rpcLog, err := lib.NewLogger(cfg.Log.LevelEthRPC, cfg.Log.Color, cfg.Log.IsProd, cfg.Log.JSON, mainLogFilePath)
	if err != nil {
		return err
	}

	storageLog, err := lib.NewLogger(cfg.Log.LevelStorage, cfg.Log.Color, cfg.Log.IsProd, cfg.Log.JSON, mainLogFilePath)
	if err != nil {
		return err
	}

	defer func() {
		_ = tcpLog.Close()
		_ = log.Close()
		_ = rpcLog.Close()
		_ = storageLog.Close()
	}()

	appLog.Infof("proxy-router %s", config.BuildVersion)

	sysConfig := system.CreateConfigurator(log)

	if cfg.System.Enable {
		if err != nil {
			return err
		}

		err = sysConfig.ApplyConfig(&system.Config{
			LocalPortRange:   cfg.System.LocalPortRange,
			TcpMaxSynBacklog: cfg.System.TcpMaxSynBacklog,
			Somaxconn:        cfg.System.Somaxconn,
			NetdevMaxBacklog: cfg.System.NetdevMaxBacklog,
			RlimitSoft:       cfg.System.RlimitSoft,
			RlimitHard:       cfg.System.RlimitHard,
		})
		if err != nil {
			appLog.Warnf("failed to apply system config, try using sudo or set SYS_ENABLE to false to disable\n%s", err)
			return err
		}

		defer func() {
			err = sysConfig.RestoreConfig()
			if err != nil {
				appLog.Warnf("failed to restore system config\n%s", err)
				return
			}
		}()
	}

	// graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shutdownChan := make(chan os.Signal, 1)
	signal.Notify(shutdownChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		s := <-shutdownChan
		appLog.Warnf("Received signal: %s", s)
		cancel()

		s = <-shutdownChan

		appLog.Warnf("Received signal: %s. \n", s)

		appLog.Warnf("Forcing exit...")
		os.Exit(1)
	}()

	keychainStorage := keychain.NewKeychain()

	if cfg.App.ResetKeychain {
		appLog.Warnf("Resetting keychain...")
		wallet := wlt.NewKeychainWallet(keychainStorage)
		err = wallet.DeleteWallet()
		if err != nil {
			appLog.Warnf("Failed to delete wallet\n%s", err)
		} else {
			appLog.Info("Wallet deleted")
		}

		ethNodeStorage := ethclient.NewRPCClientStoreKeychain(keychainStorage, nil, rpcLog.Named("RPC"))
		err = ethNodeStorage.RemoveURLs()
		if err != nil {
			appLog.Warnf("Failed to remove eth node urls\n%s", err)
		} else {
			appLog.Info("Eth node urls removed")
		}
		return nil
	}

	appLog.Infof("Auth config file: %s", cfg.Proxy.AuthConfigFilePath)
	appLog.Infof("Cookie file: %s", cfg.Proxy.CookieFilePath)

	storage, err := storages.NewStorage(storageLog, cfg.Proxy.StoragePath)
	if err != nil {
		return fmt.Errorf("failed to initialize storage: %w", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			appLog.Errorf("error closing storage: %s", err)
		}
	}()

	authStorage := storages.NewAuthStorage(storage)
	authCfg := system.NewAuthConfig(cfg.Proxy.AuthConfigFilePath, cfg.Proxy.CookieFilePath, cfg.Proxy.CookieContent, authStorage)

	if err := authCfg.ReadConfig(); err != nil {
		return err
	}

	// Ensure cookie file with admin credentials exists and proxy.config file exists
	if err := authCfg.EnsureConfigFilesExist(); err != nil {
		return err
	}

	if err := authCfg.CheckFilePermissions(); err != nil {
		appLog.Warnf("Config file permissions: %s", err)
	}

	adminUser, adminPass, err := authCfg.ReadCookieFile()
	if err != nil {
		appLog.Errorf("Failed to read cookie file: %s", err)
	} else {
		valid := authCfg.ValidatePassword(adminUser, adminPass)
		appLog.Infof("Admin user: %s, valid: %t", adminUser, valid)
	}

	var ethNodeAddresses []string
	if cfg.Blockchain.EthNodeAddress != "" {
		ethNodeAddresses = []string{cfg.Blockchain.EthNodeAddress}
	}
	rpcClientStore, err := ethclient.ConfigureRPCClientStore(keychainStorage, ethNodeAddresses, cfg.Blockchain.ChainID, rpcLog.Named("RPC"))
	if err != nil {
		return lib.WrapError(ErrConnectToEthNode, err)
	}

	ethClient := ethclient.NewClient(rpcClientStore.GetClient())
	chainID, err := ethClient.ChainID(ctx)
	if err != nil {
		return lib.WrapError(ErrConnectToEthNode, err)
	}
	if cfg.Blockchain.ChainID != 0 && int(chainID.Uint64()) != cfg.Blockchain.ChainID {
		return lib.WrapError(ErrConnectToEthNode, fmt.Errorf("configured chainID (%d) does not match eth node chain ID (%s)", cfg.Blockchain.ChainID, chainID))
	}
	appLog.Infof("connected to ethereum node: %s, chainID: %d", cfg.Blockchain.EthNodeAddress, chainID)

	sessionStorage := storages.NewSessionStorage(storage)

	var wallet interfaces.Wallet
	if len(*cfg.Marketplace.WalletPrivateKey) > 0 {
		wallet = wlt.NewEnvWallet(*cfg.Marketplace.WalletPrivateKey)
		appLog.Warnf("Using env wallet. Private key persistance unavailable")
	} else {
		wallet = wlt.NewKeychainWallet(keychainStorage)
		appLog.Infof("Using keychain wallet")
	}

	var logWatcher contracts.LogWatcher
	if cfg.Blockchain.UseSubscriptions {
		logWatcher = contracts.NewLogWatcherSubscription(ethClient, cfg.Blockchain.MaxReconnects, rpcLog)
		appLog.Infof("using websocket log subscription for blockchain events")
	} else {
		logWatcher = contracts.NewLogWatcherPolling(ethClient, cfg.Blockchain.PollingInterval, cfg.Blockchain.MaxReconnects, rpcLog)
		appLog.Infof("using polling for blockchain events")
	}

	scorer, err := config.LoadRating(cfg.Proxy.RatingConfigPath, cfg.Proxy.RatingConfigContent, appLog)
	if err != nil {
		return err
	}

	chatStoragePath := filepath.Join(cfg.Proxy.StoragePath, "chats")
	chatStorage := chatstorage.NewChatStorage(chatStoragePath)

	multicallBackend := multicall.NewMulticall3Custom(ethClient, *cfg.Blockchain.Multicall3Addr)
	sessionRouter := registries.NewSessionRouter(*cfg.Marketplace.DiamondContractAddress, ethClient, multicallBackend, rpcLog)
	marketplace := registries.NewMarketplace(*cfg.Marketplace.DiamondContractAddress, ethClient, multicallBackend, rpcLog)
	sessionRepo := sessionrepo.NewSessionRepositoryCached(sessionStorage, sessionRouter, marketplace, appLog)
	proxyRouterApi := proxyapi.NewProxySender(chainID, wallet, contractLogStorage, sessionStorage, sessionRepo, cfg.Proxy.CNodePNodeTimeout, cfg.Proxy.CNodePNodeMaxRetries, cfg.Proxy.CNodePNodeAudioMaxRetries, appLog)
	// Authenticate contract providers (e.g. custody contracts) by their on-chain
	// owner(), matching SessionSettlement._isValidProviderReceipt's contract-owner branch.
	providerAuthResolver := proxyapi.NewProviderAuthResolver(ethClient)
	proxyRouterApi.SetProviderAuthResolver(providerAuthResolver)
	explorer := blockchainapi.NewBlockscoutApiV2Client(cfg.Blockchain.BlockscoutApiUrl, log.Named("INDEXER"))
	var teeVerifier *attestation.Verifier
	if cfg.TEE.PortalURL != "" || cfg.TEE.ImageRepo != "" {
		teeVerifier = attestation.NewVerifier(cfg.TEE.PortalURL, cfg.TEE.ImageRepo, appLog.Named("TEE"))
	}

	// -1 → unlimited (nil cap). MaxGasPriceFromGwei maps that to nil; a negative
	// big.Int is never produced, so the service's Sign() check is belt and braces.
	maxGasPriceWei := lib.MaxGasPriceFromGwei(cfg.Blockchain.EthMaxGasPriceGwei)
	if maxGasPriceWei == nil {
		maxGasPriceWei = big.NewInt(0) // explicit "no cap" for the constructor
	}
	blockchainApi := blockchainapi.NewBlockchainService(ethClient, multicallBackend, *cfg.Marketplace.DiamondContractAddress, *cfg.Marketplace.MorTokenAddress, explorer, wallet, proxyRouterApi, sessionRepo, scorer, authCfg, appLog, rpcLog, cfg.Blockchain.EthLegacyTx, maxGasPriceWei, teeVerifier)
	blockchainApi.SetSessionHealthPolicy(cfg.Proxy.SessionHealthPolicy)
	sessionRepo.SetModelTagsProvider(blockchainApi)
	proxyRouterApi.SetSessionService(blockchainApi)
	proxyRouterApi.SetAttestationVerifier(teeVerifier)
	if teeVerifier != nil {
		teeVerifier.SetPingFunc(func(ctx context.Context, providerEndpoint string, providerAddr string) (string, error) {
			_, version, _, err := proxyRouterApi.Ping(ctx, providerEndpoint, common.HexToAddress(providerAddr))
			return version, err
		})
	}

	modelConfigLoader := config.NewModelConfigLoader(cfg.Proxy.ModelsConfigPath, cfg.Proxy.ModelsConfigContent, valid, blockchainApi, &aiengine.ConnectionChecker{}, appLog)
	err = modelConfigLoader.Init()
	if err != nil {
		appLog.Warnf("failed to load model config, running with empty: %s", err)
	}

	agentConfigLoader := config.NewAgentConfigLoader(cfg.Proxy.AgentConfigPath, cfg.Proxy.AgentConfigContent, valid, blockchainApi, appLog)
	err = agentConfigLoader.Init()
	if err != nil {
		appLog.Warnf("failed to load agent config, running with empty: %s", err)
	}

	aiEngine := aiengine.NewAiEngine(proxyRouterApi, chatStorage, modelConfigLoader, agentConfigLoader, cfg.Proxy.LLMTimeout, appLog)

	// TEE: create artifact registries and backend verifier
	artifactRegistry := attestation.NewArtifactRegistry(
		cfg.TEE.ArtifactRegistryURL,
		cfg.TEE.ArtifactRegistryRefreshInterval,
		appLog.Named("ARTIFACT_REGISTRY"),
	)
	artifactRegistry.Start(context.Background())

	sevArtifactRegistry := attestation.NewSevArtifactRegistry(
		cfg.TEE.SevArtifactRegistryURL,
		cfg.TEE.ArtifactRegistryRefreshInterval,
		appLog.Named("ARTIFACT_REGISTRY_SEV"),
	)
	sevArtifactRegistry.Start(context.Background())

	backendVerifier := attestation.NewBackendVerifier(
		cfg.TEE.PortalURL,
		&attestation.NoopGoldenSource{},
		artifactRegistry,
		sevArtifactRegistry,
		appLog.Named("BACKEND_TEE"),
	)

	// NEAR AI Cloud backends are verified by their own scheme. Both resolvers
	// read the live models config with the same lookup the adapter uses, so a
	// config reload takes effect on the next call and the scheme is always
	// chosen for the URL the request will go to.
	nearVerifier := nearai.NewVerifier(nearai.Options{
		Log: appLog.Named("NEAR_TEE"),
		Models: func(modelID string) (nearai.ModelInfo, bool) {
			mc := modelConfigLoader.ModelConfigFromID(modelID)
			if mc.ApiURL == "" {
				return nearai.ModelInfo{}, false
			}
			return nearai.ModelInfo{UpstreamModel: mc.ModelName, APIURL: mc.ApiURL, APIKey: mc.ApiKey}, true
		},
	})
	// The dispatcher stands in for the single verifier everywhere below. It is
	// passed as the pointer the constructor returned, never as a nil of its
	// type, which would get past the consumers' "is a verifier set" checks.
	backendDispatcher := attestation.NewBackendDispatcher(
		backendVerifier,
		[]attestation.BackendScheme{nearVerifier},
		func(modelID string) string {
			return modelConfigLoader.ModelConfigFromID(modelID).ApiURL
		},
		appLog.Named("BACKEND_TEE"),
	)
	// Every adapter the engine builds takes its HTTP client from the
	// dispatcher, so the only way from an adapter to a NEAR backend is the
	// NEAR client.
	aiEngine.SetBackendHTTPClientProvider(backendDispatcher)

	// Startup pre-flight: attest models that have "tee" tag on-chain
	modelIDs, modelConfigs := modelConfigLoader.GetAll()
	for i, mc := range modelConfigs {
		tags, err := blockchainApi.GetModelTags(context.Background(), modelIDs[i])
		if err != nil {
			appLog.Debugf("cannot fetch model %s tags from blockchain: %s", modelIDs[i].Hex(), err)
			continue
		}
		if !blockchainapi.IsTeeModel(tags) {
			continue
		}
		if err := backendDispatcher.ReattestBackend(context.Background(), modelIDs[i].Hex(), mc.ApiURL); err != nil {
			appLog.Warnf("startup backend attestation failed for model %s (%s): %s", modelIDs[i].Hex(), mc.ModelName, err)
		}
	}

	eventListener := blockchainapi.NewEventsListener(sessionRepo, sessionRouter, wallet, logWatcher, appLog)

	sessionExpiryHandler := blockchainapi.NewSessionExpiryHandler(blockchainApi, sessionStorage, wallet, appLog)
	blockchainController := blockchainapi.NewBlockchainController(blockchainApi, *authCfg, appLog)

	ethConnectionValidator := system.NewEthConnectionValidator(*big.NewInt(int64(cfg.Blockchain.ChainID)))
	var ipfsManager *proxyapi.IpfsManager
	if cfg.IPFS.Disabled {
		ipfsManager = proxyapi.NewIpfsManagerDisabled(appLog)
	} else {
		ipfsManager = proxyapi.NewIpfsManager(cfg.IPFS.Address, appLog)
	}
	proxyController := proxyapi.NewProxyController(proxyRouterApi, aiEngine, chatStorage, *cfg.Proxy.StoreChatContext.Bool, *cfg.Proxy.ForwardChatContext.Bool, *authCfg, ipfsManager, log)
	proxyController.SetBackendAttestationStatus(backendDispatcher)
	proxyController.SetIPFSAllowedDirs(cfg.IPFS.AllowedDirs)
	// Video job watchers live on the app context, not the proxy run loop, so
	// a wallet key change does not drop them.
	videoJobs := proxyapi.NewVideoJobService(ctx, proxyRouterApi, blockchainApi, sessionStorage, cfg.Proxy.VideoJobPollInterval, cfg.Proxy.VideoJobMaxWatch, appLog)
	videoJobs.Resume()
	defer func() {
		// the deferred cancel above runs after this one: stop the watchers first
		cancel()
		videoJobs.Wait()
	}()
	proxyController.SetVideoJobService(videoJobs)
	walletController := walletapi.NewWalletController(wallet, *authCfg)
	var modelHealthChecker *modelhealth.Checker
	// keep the interface nil when the checker is disabled to avoid a typed-nil
	// passing the nil check in the healthcheck handler
	var modelHealthReporter system.ModelHealthReporter
	if !cfg.Proxy.ModelHealthCheckDisabled {
		// interface, not *apidetect.Detector: a typed nil would pass the checker's
		// nil check
		var apiDetect modelhealth.ApiDetector
		if cfg.Proxy.ModelApiDetectEnabled.Bool != nil && *cfg.Proxy.ModelApiDetectEnabled.Bool {
			detectOpts := apidetect.DefaultOptions()
			detectOpts.CacheTTL = cfg.Proxy.ModelApiDetectTTL
			apiDetect = apidetect.NewDetector(appLog, detectOpts)
		} else {
			appLog.Info("model API auto-detection disabled (MODEL_API_DETECT_ENABLED=false); models without apiStack advertise no api block")
		}

		modelHealthChecker = modelhealth.NewChecker(modelhealth.Deps{
			Adapters:     aiEngine,
			Bids:         blockchainApi,
			Models:       blockchainApi,
			ModelConfigs: modelConfigLoader,
			TeeStatus:    backendDispatcher,
			ApiDetect:    apiDetect,
			ApiDetectTTL: cfg.Proxy.ModelApiDetectTTL,
			// Inference-traffic probes (design contract §5): opt-in, they
			// cost tokens on the provider's backend.
			VerifyBindings:    cfg.Proxy.ModelApiVerifyBindings,
			ProbeCapabilities: cfg.Proxy.ModelApiProbeCapabilities,
		}, cfg.Proxy.ModelHealthCheckInterval, cfg.Proxy.ModelHealthCheckTimeout, cfg.Proxy.ModelHealthCheckProbeDelay, cfg.Proxy.ModelHealthMaxConsecErrors, appLog)
		modelHealthReporter = modelHealthChecker

		// A failed receipt is found after the response was delivered, outside
		// any request, so the verifier reports it to the checker itself.
		nearVerifier.SetTeeFailureReporter(func(modelID string) {
			modelHealthChecker.ReportTeeFailure(common.HexToHash(modelID))
		})
	}

	systemController := system.NewSystemController(&cfg, wallet, rpcClientStore, sysConfig, appStartTime, chainID, appLog, ethConnectionValidator, *authCfg, storage, modelHealthReporter)
	systemController.SetModelConfigReloader(modelConfigLoader)
	authController := authapi.NewAuthController(authCfg, cfg.Environment, appLog)

	apiBus := apibus.NewApiBus(blockchainController, proxyController, walletController, systemController, authController)
	httpHandler := httphandlers.CreateHTTPServer(appLog, *authCfg, apiBus)
	httpServer := transport.NewServer(cfg.Web.Address, httpHandler, appLog.Named("HTTP"))

	// http server should shut down latest to keep pprof running
	serverErrCh := make(chan error, 1)
	serverCtx, cancelServer := context.WithCancel(context.Background())
	go func() {
		serverErrCh <- httpServer.Run(serverCtx)
		cancel()
	}()

	appLog.Infof("API docs available at %s/swagger/index.html", cfg.Web.PublicUrl)

	proxy := proxyctl.NewProxyCtl(eventListener, wallet, chainID, appLog, tcpLog, cfg.Proxy.Address, sessionStorage, modelConfigLoader, valid, aiEngine, blockchainApi, sessionRepo, sessionExpiryHandler, backendDispatcher, modelHealthChecker)
	// Same resolver the consumer side uses: lets a contract-provider node
	// (signing as owner()) accept sessions opened against the contract address.
	proxy.SetProviderAuthResolver(providerAuthResolver)
	err = proxy.Run(ctx)

	cancelServer()
	<-serverErrCh

	appLog.Warnf("App exited due to %s", err)
	return err
}
