package blockchainapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/attestation"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/blockchainapi/structs"
	i "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/interfaces"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/proxyapi"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/rating"
	m "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/contracts/bindings/marketplace"
	pr "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/contracts/bindings/providerregistry"
	s "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/contracts/bindings/sessionrouter"
	sr "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/contracts/bindings/sessionrouter"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/multicall"
	r "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/registries"
	sessionrepo "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/session"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/system"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// basefeeWiggleMultiplier is a multiplier for the basefee to set the maxFeePerGas
const basefeeWiggleMultiplier = 2

// allowanceReserveMultiplier — skip increaseAllowance when the on-chain
// allowance already exceeds stake * this factor (avoids unnecessary tx).
const allowanceReserveMultiplier = 3

// supplyBudgetCacheTTL bounds duplicate contract reads during session open / model flows.
const supplyBudgetCacheTTL = 55 * time.Second

// sessionTxMaxRetries is the number of attempts to submit a session tx
// (open or close) before giving up. Retries only apply to "execution reverted"
// errors, which are typically transient when prior state changes haven't fully
// propagated across RPC nodes.
const sessionTxMaxRetries = 3

var maxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

// Consumer-side model health strictness policies applied when opening a
// session by model ID (SESSION_HEALTH_POLICY). They control how provider
// model health self-reports (read from the healthcheck pong) gate the
// failover loop. Single-bid opens always force permissive
// (healthPolicySingleBid is fixed to "permissive") so single-provider models
// remain usable.
const (
	// HealthPolicyPermissive is the default: skip only providers that
	// self-report the model as unhealthy, tee_unverified or
	// no_model_configured. Unknown or missing reports are allowed.
	HealthPolicyPermissive = "permissive"
	// HealthPolicyPreferred: when any provider reports the model healthy or
	// degraded, skip providers with unknown/missing reports; when none does,
	// fall back to permissive for that open (don't black-hole the model).
	HealthPolicyPreferred = "preferred"
	// HealthPolicyStrict: only try providers that report the model healthy.
	HealthPolicyStrict = "strict"
)

type BlockchainService struct {
	ethClient           i.EthClient
	providerRegistry    *r.ProviderRegistry
	modelRegistry       *r.ModelRegistry
	marketplace         *r.Marketplace
	sessionRouter       *r.SessionRouter
	morToken            *r.MorToken
	morTokenAddr        common.Address
	explorerClient      ExplorerClientInterface
	sessionRepo         *sessionrepo.SessionRepositoryCached
	proxyService        *proxyapi.ProxyServiceSender
	authConfig          *system.HTTPAuthConfig
	diamonContractAddr  common.Address
	rating              *rating.Rating
	minStake            *big.Int
	attestationVerifier *attestation.Verifier
	// sessionHealthPolicy is the consumer-side model health strictness for
	// OpenSessionByModelId; empty means HealthPolicyPermissive.
	sessionHealthPolicy string

	// Stage 1 facets. On a diamond without the Stage 1 cut their calls fail
	// with registries.ErrStage1NotDeployed, and IsPoolSession is false.
	providerPayouts        *r.ProviderPayouts
	delegateStaking        *r.DelegateStaking
	delegateStakingFunding *r.DelegateStakingFunding

	supplyBudgetMu   sync.Mutex
	cachedSupply     *big.Int
	cachedSupplyAt   time.Time
	cachedBudget     *big.Int
	cachedBudgetAt   time.Time
	allModelsCache   modelListCache
	modelPricesCache modelPriceIndexCache
	sessionOpenLocks keyedLockSet

	legacyTx    bool
	privateKey  i.PrKeyProvider
	log         lib.ILogger
	txEscalator *lib.TransactionEscalator
}

type ExplorerClientInterface interface {
	GetLastTransactions(ctx context.Context, address common.Address) ([]structs.MappedTransaction, error)
}

var (
	ErrPrKey                = errors.New("cannot get private key")
	ErrTxOpts               = errors.New("failed to get transactOpts")
	ErrNonce                = errors.New("failed to get nonce")
	ErrEstimateGas          = errors.New("failed to estimate gas")
	ErrSignTx               = errors.New("failed to sign transaction")
	ErrSendTx               = errors.New("failed to send transaction")
	ErrSessionAlreadyClosed = errors.New("session is already closed")
	ErrWaitMined            = errors.New("failed to wait for transaction to be mined")
	ErrSessionStore         = errors.New("failed to store session")
	ErrSessionReport        = errors.New("failed to get session report from provider")
	ErrSessionUserReport    = errors.New("failed to get session report from user")
	ErrAgentUserAllowance   = errors.New("low agent user allowance")

	ErrBid         = errors.New("failed to get bid")
	ErrProvider    = errors.New("failed to get provider")
	ErrTokenSupply = errors.New("failed to parse token supply")
	ErrBudget      = errors.New("failed to parse token budget")
	ErrMyAddress   = errors.New("failed to get my address")
	ErrInitSession = errors.New("failed to initiate session")
	ErrApprove     = errors.New("failed to approve funds")
	ErrMarshal     = errors.New("failed to marshal open session payload")
	ErrOpenOwnBid  = errors.New("cannot open session with own bid")

	ErrNoBid = errors.New("no bids available")
	ErrModel = errors.New("can't get model")

	ErrProviderUnreachable    = errors.New("provider healthcheck ping failed")
	ErrProviderModelUnhealthy = errors.New("provider self-reports model as not serviceable")

	ErrPoolStakeOnly = errors.New("pool sessions are stake-only")
	ErrPoolCapacity  = errors.New("the pool cannot cover the session stake")
)

func NewBlockchainService(
	ethClient i.EthClient,
	mc multicall.MulticallBackend,
	diamonContractAddr common.Address,
	morTokenAddr common.Address,
	explorer ExplorerClientInterface,
	privateKey i.PrKeyProvider,
	proxyService *proxyapi.ProxyServiceSender,
	sessionRepo *sessionrepo.SessionRepositoryCached,
	scorerAlgo *rating.Rating,
	authConfig *system.HTTPAuthConfig,
	log lib.ILogger,
	logEthRpc lib.ILogger,
	legacyTx bool,
	maxGasPriceWei *big.Int,
	attestationVerifier *attestation.Verifier,
) *BlockchainService {
	providerRegistry := r.NewProviderRegistry(diamonContractAddr, ethClient, mc, logEthRpc)
	modelRegistry := r.NewModelRegistry(diamonContractAddr, ethClient, mc, logEthRpc)
	marketplace := r.NewMarketplace(diamonContractAddr, ethClient, mc, logEthRpc)
	sessionRouter := r.NewSessionRouter(diamonContractAddr, ethClient, mc, logEthRpc)
	providerPayouts := r.NewProviderPayouts(diamonContractAddr, ethClient, logEthRpc)
	delegateStaking := r.NewDelegateStaking(diamonContractAddr, ethClient, logEthRpc)
	delegateStakingFunding := r.NewDelegateStakingFunding(diamonContractAddr, ethClient, logEthRpc)
	morToken := r.NewMorToken(morTokenAddr, ethClient, logEthRpc)

	// Gas-price ceiling for our own txs. nil keeps the library default (1 gwei);
	// callers pass an explicit value from ETH_NODE_MAX_GAS_PRICE_GWEI (-1 → unlimited).
	escalationCfg := lib.DefaultEscalationConfig()
	if maxGasPriceWei != nil {
		if maxGasPriceWei.Sign() > 0 {
			escalationCfg.MaxGasPrice = maxGasPriceWei
		} else {
			escalationCfg.MaxGasPrice = nil
		}
	}
	txEscalator := lib.NewTransactionEscalator(ethClient, log, escalationCfg)

	return &BlockchainService{
		ethClient:           ethClient,
		providerRegistry:    providerRegistry,
		modelRegistry:       modelRegistry,
		marketplace:         marketplace,
		sessionRouter:       sessionRouter,
		legacyTx:            legacyTx,
		privateKey:          privateKey,
		morToken:            morToken,
		explorerClient:      explorer,
		proxyService:        proxyService,
		diamonContractAddr:  diamonContractAddr,
		morTokenAddr:        morTokenAddr,
		sessionRepo:         sessionRepo,
		rating:              scorerAlgo,
		log:                 log,
		authConfig:          authConfig,
		txEscalator:         txEscalator,
		attestationVerifier: attestationVerifier,

		providerPayouts:        providerPayouts,
		delegateStaking:        delegateStaking,
		delegateStakingFunding: delegateStakingFunding,
	}
}

// SetSessionHealthPolicy sets the consumer-side model health strictness used
// by OpenSessionByModelId (one of HealthPolicyPermissive, HealthPolicyPreferred,
// HealthPolicyStrict). An empty value means permissive.
func (s *BlockchainService) SetSessionHealthPolicy(policy string) {
	s.sessionHealthPolicy = policy
}

func (s *BlockchainService) requestLog(ctx context.Context) lib.ILogger {
	if id := lib.RequestIDFromContext(ctx); id != "" {
		return s.log.With("request_id", id)
	}
	return s.log
}

func (s *BlockchainService) GetLatestBlock(ctx context.Context) (uint64, error) {
	return s.ethClient.BlockNumber(ctx)
}

func (s *BlockchainService) GetAllProviders(ctx context.Context) ([]*structs.Provider, error) {
	addrs, providers, err := s.providerRegistry.GetAllProviders(ctx)
	if err != nil {
		return nil, err
	}

	return mapProviders(addrs, providers), nil
}

func (s *BlockchainService) GetProviders(ctx context.Context, offset *big.Int, limit uint8, order r.Order) ([]*structs.Provider, error) {
	addrs, providers, err := s.providerRegistry.GetProviders(ctx, offset, limit, order)
	if err != nil {
		return nil, err
	}

	return mapProviders(addrs, providers), nil
}

// GetMyAddress returns the provider by its wallet address, returns nil if provider is not registered
func (s *BlockchainService) GetProvider(ctx context.Context, providerAddr common.Address) (*structs.Provider, error) {
	provider, err := s.providerRegistry.GetProviderById(ctx, providerAddr)
	if err != nil {
		return nil, err
	}

	if provider.IsDeleted {
		return nil, nil
	}

	if provider.CreatedAt.Cmp(big.NewInt(0)) == 0 {
		return nil, nil
	}

	return mapProvider(providerAddr, *provider), nil
}

func (s *BlockchainService) GetAllModels(ctx context.Context) ([]*structs.Model, error) {
	return s.allModelsCache.get(ctx, func(fetchCtx context.Context) ([]*structs.Model, error) {
		ids, models, err := s.modelRegistry.GetAllModels(fetchCtx)
		if err != nil {
			return nil, err
		}

		return mapModels(ids, models), nil
	})
}

func (s *BlockchainService) GetModels(ctx context.Context, offset *big.Int, limit uint8, order r.Order) ([]*structs.Model, error) {
	ids, models, err := s.modelRegistry.GetModels(ctx, offset, limit, order)
	if err != nil {
		return nil, err
	}

	return mapModels(ids, models), nil
}

func (s *BlockchainService) GetBidsByProvider(ctx context.Context, providerAddr common.Address, offset *big.Int, limit uint8, order r.Order) ([]*structs.Bid, error) {
	ids, bids, err := s.marketplace.GetBidsByProvider(ctx, providerAddr, offset, limit, order)
	if err != nil {
		return nil, err
	}

	return mapBids(ids, bids), nil
}

func (s *BlockchainService) GetBidsByModelAgent(ctx context.Context, modelId [32]byte, offset *big.Int, limit uint8, order r.Order) ([]*structs.Bid, error) {
	ids, bids, err := s.marketplace.GetBidsByModelAgent(ctx, modelId, offset, limit, order)
	if err != nil {
		return nil, err
	}

	return mapBids(ids, bids), nil
}

func (s *BlockchainService) GetActiveBidsByModel(ctx context.Context, modelId common.Hash, offset *big.Int, limit uint8, order r.Order) ([]*structs.Bid, error) {
	ids, bids, err := s.marketplace.GetActiveBidsByModel(ctx, modelId, offset, limit, order)
	if err != nil {
		return nil, err
	}

	return mapBids(ids, bids), nil
}

func (s *BlockchainService) GetActiveBidsByProviderCount(ctx context.Context, provider common.Address) (*big.Int, error) {
	return s.marketplace.GetActiveBidsByProviderCount(ctx, provider)
}

func (s *BlockchainService) GetActiveBidsByProvider(ctx context.Context, provider common.Address, offset *big.Int, limit uint8, order r.Order) ([]*structs.Bid, error) {
	ids, bids, err := s.marketplace.GetActiveBidsByProvider(ctx, provider, offset, limit, order)
	if err != nil {
		return nil, err
	}

	return mapBids(ids, bids), nil
}

func (s *BlockchainService) GetBidByID(ctx context.Context, ID common.Hash) (*structs.Bid, error) {
	bid, err := s.marketplace.GetBidById(ctx, ID)
	if err != nil {
		return nil, err
	}

	return mapBid(ID, *bid), nil
}

func (s *BlockchainService) GetRatedBids(ctx context.Context, modelID common.Hash) ([]structs.ScoredBid, error) {
	modelStats, err := s.sessionRouter.GetModelStats(ctx, modelID)
	if err != nil {
		return nil, err
	}

	bidIDs, bids, providerModelStats, provider, err := s.GetAllBidsWithRating(ctx, modelID)
	if err != nil {
		return nil, err
	}
	minStake, err := s.getMinStakeCached(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get min stake: %w", err)
	}

	ratedBids := s.rateBids(bidIDs, bids, providerModelStats, provider, modelStats, minStake, s.log)

	return ratedBids, nil
}

func (s *BlockchainService) rateBids(bidIds [][32]byte, bids []m.IBidStorageBid, pmStats []s.IStatsStorageProviderModelStats, provider []pr.IProviderStorageProvider, mStats *s.IStatsStorageModelStats, minStake *big.Int, log lib.ILogger) []structs.ScoredBid {
	// These five slices are assembled from separate on-chain reads and are only
	// index-aligned if every read returned the same number of rows. A short
	// provider or stats slice used to panic the whole daemon with an
	// index-out-of-range inside this loop — an unrecoverable crash triggered by
	// remote data we do not control. Rate only the prefix we can safely align,
	// and say loudly when we had to truncate.
	n := len(bids)
	for _, l := range []int{len(bidIds), len(pmStats), len(provider)} {
		if l < n {
			n = l
		}
	}
	if n < len(bids) {
		log.Warnf("rateBids: inconsistent input lengths (bids=%d bidIds=%d pmStats=%d providers=%d); rating first %d",
			len(bids), len(bidIds), len(pmStats), len(provider), n)
	}

	ratingInputs := make([]rating.RatingInput, n)
	bidIDIndexMap := make(map[common.Hash]int)

	for i := 0; i < n; i++ {
		ratingInputs[i] = rating.RatingInput{
			ScoreInput: rating.ScoreInput{
				ProviderModel:  &pmStats[i],
				Model:          mStats,
				ProviderStake:  provider[i].Stake,
				PricePerSecond: bids[i].PricePerSecond,
				MinStake:       minStake,
			},
			BidID:      bidIds[i],
			ModelID:    bids[i].ModelId,
			ProviderID: bids[i].Provider,
		}
		bidIDIndexMap[bidIds[i]] = i
	}

	result := s.rating.RateBids(ratingInputs, log)
	scoredBids := make([]structs.ScoredBid, len(result))

	for i, score := range result {
		inputBidIndex := bidIDIndexMap[score.BidID]
		scoredBid := structs.ScoredBid{
			Bid: structs.Bid{
				Id:             bidIds[inputBidIndex],
				Provider:       bids[inputBidIndex].Provider,
				ModelAgentId:   bids[inputBidIndex].ModelId,
				PricePerSecond: &lib.BigInt{Int: *(bids[inputBidIndex].PricePerSecond)},
				Nonce:          &lib.BigInt{Int: *(bids[inputBidIndex].Nonce)},
				CreatedAt:      &lib.BigInt{Int: *(bids[inputBidIndex].CreatedAt)},
				DeletedAt:      &lib.BigInt{Int: *(bids[inputBidIndex].DeletedAt)},
			},
			Score: score.Score,
		}
		scoredBids[i] = scoredBid
	}

	sort.Slice(scoredBids, func(i, j int) bool {
		return scoredBids[i].Score > scoredBids[j].Score
	})

	return scoredBids
}

// OpenSession opens a session from a provider approval. fromPool true draws
// the stake only from the delegate-staking pool of this wallet as the hot
// wallet, so the approval must name this wallet. Otherwise a stake-only open
// is funded by the pool when its available stake covers the stake and the
// approval names this wallet, and by the wallet's own MOR when not.
func (s *BlockchainService) OpenSession(ctx context.Context, approval, approvalSig []byte, stake *big.Int, directPayment bool, fromPool bool, agentUsername string, isTee bool) (common.Hash, structs.FundingSource, error) {
	if fromPool && directPayment {
		return common.Hash{}, "", ErrPoolStakeOnly
	}

	source := structs.FundingSourcePool
	if !fromPool {
		hot, err := s.GetMyAddress(ctx)
		if err != nil {
			return common.Hash{}, "", lib.WrapError(ErrMyAddress, err)
		}
		funding, err := s.newSessionFunding(ctx, hot, false, directPayment)
		if err != nil {
			return common.Hash{}, "", err
		}
		if funding.available != nil && !approvalNamesUser(approval, hot) {
			s.requestLog(ctx).Debugf("the approval does not name %s, skipping its pool", hot.Hex())
			funding.available = nil
		}
		if source, err = s.fundingSourceFor(ctx, funding, hot, stake); err != nil {
			return common.Hash{}, "", err
		}
	}
	return s.openSessionFunded(ctx, approval, approvalSig, stake, directPayment, source, !fromPool, agentUsername, isTee, s.proxyService.ApprovalTeeMode(approval))
}

// openSessionFunded sends an open from source under one wallet lock and one
// agent hold. auto marks a source the router chose itself: when a pool open
// finds at send time that the pool can no longer draw the stake, the open is
// sent again from the wallet with the same approval, which the contract marks
// used only on success. teeMode is how the session is opened (see storages.Session).
func (s *BlockchainService) openSessionFunded(ctx context.Context, approval, approvalSig []byte, stake *big.Int, directPayment bool, source structs.FundingSource, auto bool, agentUsername string, isTee bool, teeMode string) (common.Hash, structs.FundingSource, error) {
	unlock, lockErr := lib.GatewayWalletLock(ctx)
	if lockErr != nil {
		return common.Hash{}, "", lockErr
	}
	defer unlock()

	log := s.requestLog(ctx)

	// A pool open is held too: the agent cap limits the stake an agent puts
	// into sessions, whatever funds it, so one agent cannot take the whole pool.
	held, holdAmount, err := s.holdAgentAllowance(agentUsername, s.morTokenAddr.Hex(), stake)
	if err != nil {
		return common.Hash{}, "", err
	}
	keepHold := false
	defer func() {
		if held && !keepHold {
			s.releaseAgentAllowance(agentUsername, s.morTokenAddr.Hex(), holdAmount)
		}
	}()
	isAgent := held

	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return common.Hash{}, "", lib.WrapError(ErrPrKey, err)
	}

	addr, err := lib.PrivKeyBytesToAddr(prKey)
	if err != nil {
		return common.Hash{}, "", err
	}

	// The agent debit stays in place for an open tx that may still land, and,
	// as for any broadcast tx, for one that was mined and reverted.
	sessionReceipt, mayLand, err := s.sendOpenTx(ctx, prKey, addr, approval, approvalSig, stake, directPayment, source, isAgent, agentUsername)
	keepHold = mayLand || errors.Is(err, errOpenTxReverted)
	if err != nil && fallBackToWallet(auto && source == structs.FundingSourcePool, err) {
		log.Warnf("the pool of %s could not draw the %s stake when the open was sent, opening from the wallet: %s", addr.Hex(), stake, err)
		balance, balanceErr := s.morToken.GetBalance(ctx, addr)
		if balanceErr != nil {
			return common.Hash{}, "", fmt.Errorf("failed to get MOR balance: %w", balanceErr)
		}
		if balance.Cmp(stake) < 0 {
			return common.Hash{}, "", fmt.Errorf("%w: the session needs %s, the pool of %s could not draw it when the open was sent and the wallet holds %s", ErrFundingShortfall, stake, addr.Hex(), balance)
		}
		source = structs.FundingSourceWallet
		sessionReceipt, mayLand, err = s.sendOpenTx(ctx, prKey, addr, approval, approvalSig, stake, directPayment, source, isAgent, agentUsername)
		keepHold = keepHold || mayLand || errors.Is(err, errOpenTxReverted)
	}
	if err != nil {
		return common.Hash{}, "", err
	}

	// Broadcast succeeded. Keep the agent debit even if receipt parsing fails.
	keepHold = true

	// Parse session info from receipt
	sessionID, _, _, err := s.sessionRouter.ParseOpenSessionReceipt(ctx, sessionReceipt)
	if err != nil {
		return common.Hash{}, "", lib.WrapError(ErrSendTx, fmt.Errorf("parse session receipt failed: %w", err))
	}
	log.Infof("opened session %s, funded by the %s", sessionID.Hex(), source)

	lib.GatewaySession(ctx, sessionID)
	// Poll until the session is visible on-chain (handles RPC propagation lag).
	var session *sessionrepo.SessionModel
	for attempt := 0; attempt < 10; attempt++ {
		session, err = s.sessionRepo.GetSession(ctx, sessionID)
		if err == nil {
			break
		}
		s.log.Warnf("session %s not yet visible (attempt %d/10): %s", sessionID.Hex(), attempt+1, err)
		select {
		case <-ctx.Done():
			return sessionID, source, fmt.Errorf("context cancelled waiting for session visibility: %w", ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
	if err != nil {
		return sessionID, source, fmt.Errorf("session created on-chain (tx mined) but not yet visible after retries: %s", err.Error())
	}

	session.SetAgentUsername(agentUsername)
	session.SetIsTee(isTee)
	session.SetTeeMode(teeMode)

	err = s.sessionRepo.SaveSession(ctx, session)
	if err != nil {
		return sessionID, source, fmt.Errorf("failed to store session: %s", err.Error())
	}

	return sessionID, source, err
}

// sendOpenTx sends one open from source. From the wallet it first raises the
// MOR allowance when needed; a pool open takes no MOR from this wallet, so it
// needs none. mayLand reports a failed open whose tx can still be mined.
func (s *BlockchainService) sendOpenTx(ctx context.Context, prKey lib.HexString, addr common.Address, approval, approvalSig []byte, stake *big.Int, directPayment bool, source structs.FundingSource, isAgent bool, agentUsername string) (receipt *types.Receipt, mayLand bool, err error) {
	log := s.requestLog(ctx)
	fromPool := source == structs.FundingSourcePool

	// Step 1: Approve MOR tokens with escalation (skip if allowance is already sufficient).
	needsApproval := false
	if !fromPool {
		currentAllowance, err := s.morToken.GetAllowance(ctx, addr, s.diamonContractAddr)
		if err != nil {
			return nil, false, fmt.Errorf("failed to get current MOR allowance: %w", err)
		}

		stakeReserve := new(big.Int).Mul(stake, big.NewInt(allowanceReserveMultiplier))
		needsApproval = currentAllowance.Cmp(stakeReserve) < 0
		wouldOverflow := new(big.Int).Sub(maxUint256, currentAllowance).Cmp(stake) < 0

		if wouldOverflow {
			log.Warnf("skipping increaseAllowance: current allowance %s + stake %s would overflow uint256", currentAllowance.String(), stake.String())
			needsApproval = false
		}
	}

	if needsApproval {
		approveBaseOpts, err := s.getTransactOpts(ctx, prKey)
		if err != nil {
			return nil, false, lib.WrapError(ErrTxOpts, err)
		}

		approveReceipt, err := s.txEscalator.SendWithEscalation(
			ctx,
			approveBaseOpts,
			func(opts *bind.TransactOpts) (*types.Transaction, error) {
				if err := lib.GatewayAttempt(ctx, "approval"); err != nil {
					return nil, err
				}
				tx, err := s.morToken.IncreaseAllowanceTx(opts, s.diamonContractAddr, stake)
				if opts.NoSend && err != nil && tx == nil {
					lib.GatewayBuildFailure(ctx, "approval")
				}
				lib.GatewayRecord(ctx, "approval", tx)
				return tx, err
			},
			s.legacyTx,
		)
		if err != nil {
			s.handleTxError(ctx, addr, err)
			return nil, false, lib.WrapError(ErrSendTx, classifyOpenSessionError("approve MOR allowance failed", err))
		}

		if approveReceipt.Status != 1 {
			return nil, false, lib.WrapError(ErrSendTx, fmt.Errorf("approve tx failed with status %d", approveReceipt.Status))
		}

		if isAgent && s.authConfig != nil {
			err = s.authConfig.AuthStorage.SetAgentTx(approveReceipt.TxHash.Hex(), agentUsername, approveReceipt.BlockNumber)
			if err != nil {
				log.Errorf("failed to set agent tx: %s", err)
			}
		}
	}

	// Step 2: Open session with escalation.
	// Retry on "execution reverted" — the approval tx may have been mined but
	// not yet visible to the RPC node serving the simulation/estimate call.
	// A pool open retries the pool's own shortfall reverts for the same reason:
	// the close or top-up that freed the stake may not be visible there yet.
	openTx := func(opts *bind.TransactOpts) (*types.Transaction, error) {
		return s.sessionRouter.OpenSessionTx(opts, approval, approvalSig, stake, directPayment)
	}
	if fromPool {
		openTx = func(opts *bind.TransactOpts) (*types.Transaction, error) {
			return s.delegateStaking.OpenSessionFromPoolTx(opts, opts.From, stake, approval, approvalSig)
		}
	}
	var sessionReceipt *types.Receipt
	var lastOpenErr error
	for attempt := 0; attempt < sessionTxMaxRetries; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt*3) * time.Second
			log.Warnf("openSession reverted (attempt %d/%d), retrying in %s", attempt, sessionTxMaxRetries, backoff)
			select {
			case <-ctx.Done():
				return nil, false, fmt.Errorf("context cancelled during openSession retry: %w", ctx.Err())
			case <-time.After(backoff):
			}
		}

		sessionBaseOpts, err := s.getTransactOpts(ctx, prKey)
		if err != nil {
			return nil, false, lib.WrapError(ErrTxOpts, err)
		}

		sessionReceipt, lastOpenErr = s.txEscalator.SendWithEscalation(
			ctx,
			sessionBaseOpts,
			func(opts *bind.TransactOpts) (*types.Transaction, error) {
				if err := lib.GatewayAttempt(ctx, "open"); err != nil {
					return nil, err
				}
				tx, err := openTx(opts)
				if opts.NoSend && err != nil && tx == nil {
					lib.GatewayBuildFailure(ctx, "open")
				}
				lib.GatewayRecord(ctx, "open", tx)
				return tx, err
			},
			s.legacyTx,
		)
		if lastOpenErr == nil {
			break
		}
		// A diamond without the Stage 1 cut rejects every pool open the same way.
		if errors.Is(lastOpenErr, r.ErrStage1NotDeployed) {
			break
		}
		// An open tx of this call may still land: another attempt could open a
		// second session.
		if errors.Is(lastOpenErr, lib.ErrEscalationFailed) || errors.Is(lastOpenErr, lib.ErrTxStillPending) {
			break
		}
		if !isExecutionReverted(lastOpenErr) && !(fromPool && isPoolShortfall(lastOpenErr)) {
			break
		}
	}
	if lastOpenErr != nil {
		mayLand = errors.Is(lastOpenErr, lib.ErrEscalationFailed) || errors.Is(lastOpenErr, lib.ErrTxStillPending)
		s.handleTxError(ctx, addr, lastOpenErr)
		openErr := classifyOpenSessionError("open session failed", lastOpenErr)
		// Some RPCs return revert data the router cannot decode, so a pool
		// shortfall can show as a bare revert: a pool that now cannot cover
		// the stake makes it one. The pool is read only when that can matter.
		if fromPool && !mayLand && isUndecodedRevert(lastOpenErr) {
			available, _ := s.delegateStakingFunding.GetAvailablePoolStake(ctx, addr, nil)
			if undecodedPoolShortfall(lastOpenErr, mayLand, available, stake) {
				openErr = fmt.Errorf("%w: %w: the session needs %s, the pool of %s can stake %s", openErr, ErrPoolCapacity, stake, addr.Hex(), available)
			}
		}
		return nil, mayLand, lib.WrapError(ErrSendTx, openErr)
	}

	if isAgent && s.authConfig != nil {
		err = s.authConfig.AuthStorage.SetAgentTx(sessionReceipt.TxHash.Hex(), agentUsername, sessionReceipt.BlockNumber)
		if err != nil {
			log.Errorf("failed to set agent tx: %s", err)
		}
	}

	// A mined open that reverted can no longer land. A pool open can pass its
	// gas estimate and still revert when another open draws the pool, or a
	// funder leaves, before it is included: a pool that cannot cover the stake
	// at that block makes it a shortfall like a revert at the estimate.
	if sessionReceipt.Status != types.ReceiptStatusSuccessful {
		reverted := fmt.Errorf("open session tx %s: %w", sessionReceipt.TxHash.Hex(), errOpenTxReverted)
		if fromPool {
			if available, err := s.delegateStakingFunding.GetAvailablePoolStake(ctx, addr, sessionReceipt.BlockNumber); err == nil && available.Cmp(stake) < 0 {
				reverted = fmt.Errorf("%w: %w: the session needs %s, the pool of %s can stake %s", reverted, ErrPoolCapacity, stake, addr.Hex(), available)
			}
		}
		return nil, false, lib.WrapError(ErrSendTx, reverted)
	}
	return sessionReceipt, false, nil
}

func (s *BlockchainService) CreateNewProvider(ctx context.Context, stake *lib.BigInt, endpoint string) (*structs.Provider, error) {
	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return nil, lib.WrapError(ErrPrKey, err)
	}

	transactOpt, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return nil, lib.WrapError(ErrTxOpts, err)
	}

	// First increase allowance for the stake (safe for concurrent use)
	_, err = s.increaseAllowance(ctx, s.diamonContractAddr, &stake.Int)
	if err != nil {
		return nil, lib.WrapError(ErrApprove, err)
	}

	err = s.providerRegistry.CreateNewProvider(transactOpt, stake, endpoint)
	if err != nil {
		s.handleTxError(ctx, transactOpt.From, err)
		return nil, lib.WrapError(ErrSendTx, err)
	}

	provider, err := s.providerRegistry.GetProviderById(ctx, transactOpt.From)
	if err != nil {
		return nil, lib.WrapError(ErrProvider, err)
	}

	return &structs.Provider{
		Address:   transactOpt.From,
		Endpoint:  provider.Endpoint,
		Stake:     &lib.BigInt{Int: *provider.Stake},
		IsDeleted: provider.IsDeleted,
		CreatedAt: &lib.BigInt{Int: *provider.CreatedAt},
	}, nil
}

func (s *BlockchainService) CreateNewModel(ctx context.Context, modelID common.Hash, ipfsID common.Hash, fee *lib.BigInt, stake *lib.BigInt, name string, tags []string) (*structs.Model, error) {
	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return nil, lib.WrapError(ErrPrKey, err)
	}

	transactOpt, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return nil, lib.WrapError(ErrTxOpts, err)
	}

	// First increase allowance for the stake (safe for concurrent use)
	_, err = s.increaseAllowance(ctx, s.diamonContractAddr, &stake.Int)
	if err != nil {
		return nil, lib.WrapError(ErrApprove, err)
	}

	err = s.modelRegistry.CreateNewModel(transactOpt, modelID, ipfsID, fee, stake, name, tags)
	if err != nil {
		return nil, lib.WrapError(ErrSendTx, err)
	}
	s.allModelsCache.invalidate()

	ID, err := s.modelRegistry.GetModelId(ctx, transactOpt.From, modelID)
	if err != nil {
		return nil, lib.WrapError(ErrModel, err)
	}

	model, err := s.modelRegistry.GetModelById(ctx, ID)
	if err != nil {
		return nil, lib.WrapError(ErrModel, err)
	}

	modelType := DetectModelType(model.Tags)

	return &structs.Model{
		Id:        ID,
		IpfsCID:   model.IpfsCID,
		Fee:       model.Fee,
		Stake:     model.Stake,
		Owner:     model.Owner,
		Name:      model.Name,
		Tags:      model.Tags,
		CreatedAt: model.CreatedAt,
		IsDeleted: model.IsDeleted,
		ModelType: modelType,
	}, nil
}

func (s *BlockchainService) DeregisterModel(ctx context.Context, modelId common.Hash) (common.Hash, error) {
	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrPrKey, err)
	}

	transactOpt, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrTxOpts, err)
	}

	tx, err := s.modelRegistry.DeregisterModel(transactOpt, modelId)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrSendTx, err)
	}
	s.allModelsCache.invalidate()

	return tx, nil
}

func (s *BlockchainService) GetModelTags(ctx context.Context, modelID common.Hash) ([]string, error) {
	m, err := s.modelRegistry.GetModelById(ctx, modelID)
	if err != nil {
		return nil, err
	}
	return m.Tags, nil
}

// GetModelNameAndTags returns the public on-chain name and tags of a model
// in a single registry read.
func (s *BlockchainService) GetModelNameAndTags(ctx context.Context, modelID common.Hash) (string, []string, error) {
	m, err := s.modelRegistry.GetModelById(ctx, modelID)
	if err != nil {
		return "", nil, err
	}
	return m.Name, m.Tags, nil
}

func (s *BlockchainService) ModelExists(ctx context.Context, modelID common.Hash) (bool, error) {
	m, err := s.modelRegistry.GetModelById(ctx, modelID)

	// cannot pull blockchain data
	if err != nil {
		return false, err
	}

	// model never existed
	if m.CreatedAt.Cmp(big.NewInt(0)) == 0 {
		return false, nil
	}

	// model was deleted
	if m.IsDeleted {
		return false, nil
	}

	return true, nil
}

func (s *BlockchainService) CreateNewBid(ctx context.Context, modelID common.Hash, pricePerSecond *lib.BigInt) (*structs.Bid, error) {
	fee, err := s.marketplace.GetBidFee(ctx)
	if err != nil {
		return nil, err
	}

	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return nil, lib.WrapError(ErrPrKey, err)
	}

	transactOpt, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return nil, lib.WrapError(ErrTxOpts, err)
	}

	// Increase allowance for the fee (safe for concurrent use)
	_, err = s.increaseAllowance(ctx, s.diamonContractAddr, fee)
	if err != nil {
		return nil, lib.WrapError(ErrApprove, err)
	}

	newBidId, err := s.marketplace.PostModelBid(transactOpt, modelID, &pricePerSecond.Int)
	if err != nil {
		return nil, lib.WrapError(ErrSendTx, err)
	}

	bid, err := s.GetBidByID(ctx, newBidId)
	if err != nil {
		return nil, lib.WrapError(ErrBid, err)
	}

	return bid, nil
}

func (s *BlockchainService) DeleteBid(ctx context.Context, bidId common.Hash) (common.Hash, error) {
	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrPrKey, err)
	}

	transactOpt, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrTxOpts, err)
	}

	tx, err := s.marketplace.DeleteBid(transactOpt, bidId)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrSendTx, err)
	}

	return tx, nil
}

func (s *BlockchainService) DeregisterProdiver(ctx context.Context) (common.Hash, error) {
	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrPrKey, err)
	}

	transactOpt, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrTxOpts, err)
	}

	tx, err := s.providerRegistry.DeregisterProvider(transactOpt)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrSendTx, err)
	}

	return tx, nil
}

func (s *BlockchainService) CloseSession(ctx context.Context, sessionID common.Hash) (common.Hash, error) {
	txHash, _, err := s.CloseSessionReportingPool(ctx, sessionID)
	return txHash, err
}

// CloseSessionReportingPool closes the session like CloseSession and reports
// whether the close the chain accepted was the pool close. A failover reopens
// with that answer, so the new session is funded the way the closed one was.
func (s *BlockchainService) CloseSessionReportingPool(ctx context.Context, sessionID common.Hash) (common.Hash, bool, error) {
	// Pre-flight: when the session is already closed on chain no close can
	// succeed, so return before taking the wallet lock instead of holding it
	// through the retry window (~9s) for a transaction that can only revert.
	if ses, err := s.sessionRouter.GetSession(ctx, sessionID); err == nil && ses != nil {
		if !ses.IsActive || (ses.ClosedAt != nil && ses.ClosedAt.Sign() > 0) {
			return common.Hash{}, false, lib.WrapError(ErrSendTx, ErrSessionAlreadyClosed)
		}
	}

	unlock, lockErr := lib.GatewayWalletLock(ctx)
	if lockErr != nil {
		return common.Hash{}, false, lockErr
	}
	defer unlock()

	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return common.Hash{}, false, lib.WrapError(ErrPrKey, err)
	}

	addr, err := lib.PrivKeyBytesToAddr(prKey)
	if err != nil {
		return common.Hash{}, false, err
	}

	var reportMessage []byte
	var signedReport []byte

	report, err := s.proxyService.GetSessionReportFromProvider(ctx, sessionID)
	if err != nil {
		s.log.Warnf("failed to get provider's report: %s", err)

		s.log.Info("using user report")
		reportMessage, signedReport, err = s.proxyService.GetSessionReportFromUser(ctx, sessionID)
		if err != nil {
			return common.Hash{}, false, lib.WrapError(ErrSessionUserReport, err)
		}
	} else {
		reportMessage = report.Message
		signedReport = report.SignedReport
	}

	// SessionRouter.closeSession rejects pool sessions and closePoolSession
	// rejects the others; a diamond without the Stage 1 cut has no pool
	// sessions. The lookup only picks the close to try first. When it fails,
	// or the node answering it has not seen the open yet, the regular close
	// is tried, and its SessionPoolSessionCannotBeClosed revert switches to
	// closePoolSession: the close the chain accepts decides.
	closeTx := s.sessionRouter.CloseSessionTx
	isPool, err := s.delegateStakingFunding.IsPoolSession(ctx, sessionID)
	if err != nil {
		s.log.Warnf("cannot tell whether session %s is a pool session, trying the regular close first: %s", sessionID.Hex(), err)
	}
	if isPool {
		closeTx = s.delegateStaking.ClosePoolSessionTx
	}

	var receipt *types.Receipt
	var lastCloseErr error
	for attempt := 0; attempt < sessionTxMaxRetries; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt*3) * time.Second
			s.log.Warnf("closeSession reverted (attempt %d/%d), retrying in %s", attempt, sessionTxMaxRetries, backoff)
			select {
			case <-ctx.Done():
				return common.Hash{}, false, fmt.Errorf("context cancelled during closeSession retry: %w", ctx.Err())
			case <-time.After(backoff):
			}
		}

		baseOpts, err := s.getTransactOpts(ctx, prKey)
		if err != nil {
			return common.Hash{}, false, lib.WrapError(ErrTxOpts, err)
		}

		receipt, lastCloseErr = s.txEscalator.SendWithEscalation(
			ctx,
			baseOpts,
			func(opts *bind.TransactOpts) (*types.Transaction, error) {
				if err := lib.GatewayAttempt(ctx, "close"); err != nil {
					return nil, err
				}
				tx, err := closeTx(opts, reportMessage, signedReport)
				if opts.NoSend && err != nil && tx == nil {
					lib.GatewayBuildFailure(ctx, "close")
				}
				lib.GatewayRecord(ctx, "close", tx)
				return tx, err
			},
			s.legacyTx,
		)
		if lastCloseErr == nil {
			break
		}
		// SessionAlreadyClosed is terminal: every retry reverts identically and
		// only extends the wallet-lock hold.
		if contractErrorName(lastCloseErr) == "SessionAlreadyClosed" || isSessionAlreadyClosed(lastCloseErr) {
			break
		}
		if !isPool && contractErrorName(lastCloseErr) == "SessionPoolSessionCannotBeClosed" {
			s.log.Warnf("session %s is a pool session, closing it with closePoolSession", sessionID.Hex())
			isPool = true
			closeTx = s.delegateStaking.ClosePoolSessionTx
			// Switching closes is not a retry of the same close.
			attempt--
			continue
		}
		if !isExecutionReverted(lastCloseErr) {
			break
		}
	}
	if lastCloseErr != nil {
		s.handleTxError(ctx, addr, lastCloseErr)
		return common.Hash{}, false, lib.WrapError(ErrSendTx, classifyCloseSessionError(lastCloseErr))
	}

	if receipt.Status != 1 {
		return receipt.TxHash, false, lib.WrapError(ErrSendTx, fmt.Errorf("close session tx failed with status %d", receipt.Status))
	}

	return receipt.TxHash, isPool, nil
}

func (s *BlockchainService) GetSession(ctx context.Context, sessionID common.Hash) (*structs.Session, error) {
	ses, err := s.sessionRouter.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	bid, err := s.marketplace.GetBidById(ctx, ses.BidId)
	if err != nil {
		return nil, err
	}
	return mapSession(sessionID, *ses, *bid), nil
}

func (s *BlockchainService) GetBalance(ctx context.Context) (eth *big.Int, mor *big.Int, err error) {
	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return nil, nil, lib.WrapError(ErrPrKey, err)
	}

	transactOpt, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return nil, nil, lib.WrapError(ErrTxOpts, err)
	}

	ethBalance, err := s.ethClient.BalanceAt(ctx, transactOpt.From, nil)
	if err != nil {
		return nil, nil, err
	}

	morBalance, err := s.morToken.GetBalance(ctx, transactOpt.From)
	if err != nil {
		return nil, nil, err
	}

	return ethBalance, morBalance, nil
}

func (s *BlockchainService) GetUserStakesOnHold(ctx context.Context, iterations uint8) (available, hold *big.Int, err error) {
	user, err := s.GetMyAddress(ctx)
	if err != nil {
		return nil, nil, err
	}

	return s.sessionRouter.GetUserStakesOnHold(ctx, user, iterations)
}

func (s *BlockchainService) WithdrawUserStakes(ctx context.Context, iterations uint8) (common.Hash, error) {
	unlock, lockErr := lib.GatewayWalletLock(ctx)
	if lockErr != nil {
		return common.Hash{}, lockErr
	}
	defer unlock()

	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrPrKey, err)
	}

	transactOpts, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrTxOpts, err)
	}

	txHash, err := s.sessionRouter.WithdrawUserStakes(transactOpts, transactOpts.From, iterations)
	if err != nil {
		s.handleTxError(ctx, transactOpts.From, err)
		return common.Hash{}, lib.WrapError(ErrSendTx, err)
	}

	return txHash, nil
}

func (s *BlockchainService) SendETH(ctx context.Context, to common.Address, amount *big.Int, agentUsername string) (common.Hash, error) {
	held, holdAmount, err := s.holdAgentAllowance(agentUsername, "eth", amount)
	if err != nil {
		return common.Hash{}, err
	}
	keepHold := false
	defer func() {
		if held && !keepHold {
			s.releaseAgentAllowance(agentUsername, "eth", holdAmount)
		}
	}()

	signedTx, err := s.createSignedTransaction(ctx, &types.DynamicFeeTx{
		To:    &to,
		Value: amount,
	})
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrSendTx, err)
	}

	err = s.ethClient.SendTransaction(ctx, signedTx)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrSendTx, err)
	}

	keepHold = true

	// Wait for tx to be mined with timeout
	receipt, err := lib.WaitMinedWithTimeout(ctx, s.ethClient, signedTx, lib.DefaultTxMineTimeout)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrWaitMined, err)
	}

	if held && s.authConfig != nil {
		s.authConfig.AuthStorage.SetAgentTx(signedTx.Hash().Hex(), agentUsername, receipt.BlockNumber)
	}

	return signedTx.Hash(), nil
}

func (s *BlockchainService) createSignedTransaction(ctx context.Context, txdata *types.DynamicFeeTx) (*types.Transaction, error) {
	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return nil, lib.WrapError(ErrPrKey, err)
	}
	addr, err := lib.PrivKeyBytesToAddr(prKey)
	if err != nil {
		return nil, err
	}

	gasTipCap, err := s.ethClient.SuggestGasTipCap(ctx)
	if err != nil {
		return nil, err
	}

	head, err := s.ethClient.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, err
	}

	// Get the pending nonce from the chain
	nonce, err := s.ethClient.PendingNonceAt(ctx, addr)
	if err != nil {
		return nil, lib.WrapError(ErrNonce, err)
	}

	gasFeeCap := new(big.Int).Add(
		gasTipCap,
		new(big.Int).Mul(head.BaseFee, big.NewInt(basefeeWiggleMultiplier)),
	)

	gas, err := s.ethClient.EstimateGas(ctx, ethereum.CallMsg{
		From:  addr,
		To:    txdata.To,
		Value: txdata.Value,
	})

	chainID, err := s.ethClient.ChainID(ctx)
	if err != nil {
		return nil, err
	}

	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       gas,
		To:        txdata.To,
		Value:     txdata.Value,
	})

	privateKey, err := crypto.ToECDSA(prKey)
	if err != nil {
		return nil, err
	}

	signedTx, err := types.SignTx(tx, types.LatestSignerForChainID(tx.ChainId()), privateKey)
	if err != nil {
		return nil, lib.WrapError(ErrSignTx, err)
	}

	return signedTx, nil
}

func (s *BlockchainService) SendMOR(ctx context.Context, to common.Address, amount *big.Int, agentUsername string) (common.Hash, error) {
	held, holdAmount, err := s.holdAgentAllowance(agentUsername, s.morTokenAddr.Hex(), amount)
	if err != nil {
		return common.Hash{}, err
	}
	keepHold := false
	defer func() {
		if held && !keepHold {
			s.releaseAgentAllowance(agentUsername, s.morTokenAddr.Hex(), holdAmount)
		}
	}()

	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrPrKey, err)
	}

	transactOpt, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrTxOpts, err)
	}

	tx, receipt, err := s.morToken.Transfer(transactOpt, to, amount)
	if tx != nil {
		keepHold = true
	}
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrSendTx, err)
	}

	if held && s.authConfig != nil {
		err = s.authConfig.AuthStorage.SetAgentTx(tx.Hash().Hex(), agentUsername, receipt.BlockNumber)
		if err != nil {
			s.log.Errorf("failed to set agent tx: %s", err)
		}
	}

	return tx.Hash(), nil
}

func (s *BlockchainService) holdAgentAllowance(username string, token string, amount *big.Int) (bool, lib.BigInt, error) {
	var holdAmount lib.BigInt
	if s.authConfig == nil {
		return false, holdAmount, nil
	}
	enough, err := s.authConfig.IsAllowanceEnough(username, token, amount)
	if err != nil {
		return false, holdAmount, lib.WrapError(ErrAgentUserAllowance, err)
	}
	if !enough {
		return false, holdAmount, nil
	}
	holdAmount = lib.BigInt{Int: *new(big.Int).Set(amount)}
	if err := s.authConfig.DecreaseAllowance(username, token, holdAmount); err != nil {
		return false, holdAmount, lib.WrapError(ErrAgentUserAllowance, err)
	}
	return true, holdAmount, nil
}

func (s *BlockchainService) releaseAgentAllowance(username string, token string, amount lib.BigInt) {
	if s.authConfig == nil {
		return
	}
	if err := s.authConfig.IncreaseAllowance(username, token, amount); err != nil {
		s.log.Errorf("failed to restore agent allowance: %s", err)
	}
}

func (s *BlockchainService) GetAllowance(ctx context.Context, spender common.Address) (*big.Int, error) {
	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return nil, lib.WrapError(ErrPrKey, err)
	}

	transactOpt, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return nil, lib.WrapError(ErrTxOpts, err)
	}

	allowance, err := s.morToken.GetAllowance(ctx, transactOpt.From, spender)
	if err != nil {
		return nil, err
	}

	return allowance, nil
}

// Approve sets the allowance for a spender to the given amount.
// For public API use only. Internal operations should use increaseAllowance.
func (s *BlockchainService) Approve(ctx context.Context, spender common.Address, amount *big.Int) (common.Hash, error) {
	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrPrKey, err)
	}

	transactOpt, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrTxOpts, err)
	}

	tx, _, err := s.morToken.Approve(transactOpt, spender, amount)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrSendTx, err)
	}

	return tx.Hash(), nil
}

// increaseAllowance adds to the allowance for a spender.
// Safe for concurrent use - each call adds to existing allowance.
func (s *BlockchainService) increaseAllowance(ctx context.Context, spender common.Address, amount *big.Int) (common.Hash, error) {
	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrPrKey, err)
	}

	transactOpt, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrTxOpts, err)
	}

	tx, _, err := s.morToken.IncreaseAllowance(transactOpt, spender, amount)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrSendTx, err)
	}

	return tx.Hash(), nil
}

// ClaimProviderBalance sends claimForProvider for the session. On a diamond
// with the Stage 1 cut anyone may send it: the reward and any debt of the
// provider are paid to the provider's payout target, never to the sender.
func (s *BlockchainService) ClaimProviderBalance(ctx context.Context, sessionID [32]byte) (common.Hash, error) {
	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrPrKey, err)
	}

	transactOpt, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrTxOpts, err)
	}

	txHash, err := s.sessionRouter.ClaimProviderBalance(transactOpt, sessionID)
	if err != nil {
		return common.Hash{}, err
	}

	return txHash, nil
}

func (s *BlockchainService) GetTokenSupply(ctx context.Context) (*big.Int, error) {
	now := time.Now()
	s.supplyBudgetMu.Lock()
	if s.cachedSupply != nil && now.Sub(s.cachedSupplyAt) < supplyBudgetCacheTTL {
		v := new(big.Int).Set(s.cachedSupply)
		s.supplyBudgetMu.Unlock()
		return v, nil
	}
	s.supplyBudgetMu.Unlock()

	supply, err := s.sessionRouter.GetTotalMORSupply(ctx, big.NewInt(now.Unix()))
	if err != nil {
		return nil, err
	}

	s.supplyBudgetMu.Lock()
	s.cachedSupply = new(big.Int).Set(supply)
	s.cachedSupplyAt = now
	s.supplyBudgetMu.Unlock()
	return supply, nil
}

func (s *BlockchainService) GetTodaysBudget(ctx context.Context) (*big.Int, error) {
	now := time.Now()
	s.supplyBudgetMu.Lock()
	if s.cachedBudget != nil && now.Sub(s.cachedBudgetAt) < supplyBudgetCacheTTL {
		v := new(big.Int).Set(s.cachedBudget)
		s.supplyBudgetMu.Unlock()
		return v, nil
	}
	s.supplyBudgetMu.Unlock()

	budget, err := s.sessionRouter.GetTodaysBudget(ctx, big.NewInt(now.Unix()))
	if err != nil {
		return nil, err
	}

	s.supplyBudgetMu.Lock()
	s.cachedBudget = new(big.Int).Set(budget)
	s.cachedBudgetAt = now
	s.supplyBudgetMu.Unlock()
	return budget, nil
}

func (s *BlockchainService) GetSessions(ctx context.Context, user, provider common.Address, offset *big.Int, limit uint8, order r.Order) ([]*structs.Session, error) {
	var (
		ids      [][32]byte
		sessions []sr.ISessionStorageSession
		err      error
	)
	if (user != common.Address{}) {
		ids, sessions, err = s.sessionRouter.GetSessionsByUser(ctx, user, offset, limit, order)
	} else {
		// hasProvider
		ids, sessions, err = s.sessionRouter.GetSessionsByProvider(ctx, provider, offset, limit, order)
	}
	if err != nil {
		return nil, err
	}

	bidIDs := make([][32]byte, len(sessions))
	for i := 0; i < len(sessions); i++ {
		bidIDs[i] = sessions[i].BidId
	}

	_, bids, err := s.marketplace.GetMultipleBids(ctx, bidIDs)
	if err != nil {
		return nil, err
	}

	return mapSessions(ids, sessions, bids), nil
}

// GetUnclosedUserSessions fetches a page of sessions for a user and returns
// only those that are still open on-chain (ClosedAt == 0). Bids are fetched
// only for the unclosed subset, avoiding unnecessary RPC calls for the
// (typically much larger) set of already-closed sessions.
func (s *BlockchainService) GetUnclosedUserSessions(ctx context.Context, user common.Address, offset *big.Int, limit uint8, order r.Order) (unclosed []*structs.Session, closedCount int, totalFetched int, err error) {
	ids, sessions, err := s.sessionRouter.GetSessionsByUser(ctx, user, offset, limit, order)
	if err != nil {
		return nil, 0, 0, err
	}

	totalFetched = len(sessions)

	var unclosedIDs [][32]byte
	var unclosedSes []sr.ISessionStorageSession
	for i, ses := range sessions {
		if ses.ClosedAt.Int64() == 0 {
			unclosedIDs = append(unclosedIDs, ids[i])
			unclosedSes = append(unclosedSes, ses)
		} else {
			closedCount++
		}
	}

	if len(unclosedIDs) == 0 {
		return nil, closedCount, totalFetched, nil
	}

	bidIDs := make([][32]byte, len(unclosedSes))
	for i, ses := range unclosedSes {
		bidIDs[i] = ses.BidId
	}
	_, bids, err := s.marketplace.GetMultipleBids(ctx, bidIDs)
	if err != nil {
		return nil, closedCount, totalFetched, err
	}

	return mapSessions(unclosedIDs, unclosedSes, bids), closedCount, totalFetched, nil
}

func (s *BlockchainService) GetSessionsIds(ctx context.Context, user, provider common.Address, offset *big.Int, limit uint8, order r.Order) ([]common.Hash, error) {
	ids, err := s.sessionRouter.GetSessionsIdsByUser(ctx, user, offset, limit, order)

	if err != nil {
		return nil, err
	}

	bidIDs := make([]common.Hash, len(ids))
	for i := 0; i < len(ids); i++ {
		bidIDs[i] = ids[i]
	}

	return bidIDs, nil
}

func (s *BlockchainService) GetTransactions(ctx context.Context, page uint64, limit uint8) ([]structs.MappedTransaction, error) {
	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return nil, lib.WrapError(ErrPrKey, err)
	}

	transactOpt, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return nil, lib.WrapError(ErrTxOpts, err)
	}
	address := transactOpt.From

	allTrxs, err := s.explorerClient.GetLastTransactions(ctx, address)
	if err != nil {
		s.log.Errorf("failed to get  transactions: %s", err.Error())
		return nil, err
	}

	return allTrxs, nil
}

// OpenSessionByBidId opens a session against a specific bid (no provider failover).
func (s *BlockchainService) OpenSessionByBidId(ctx context.Context, bidID common.Hash, duration *big.Int, directPayment bool, fromPool bool, agentUsername string) (common.Hash, error) {
	hash, _, err := s.openSessionByBid(ctx, bidID, duration, directPayment, fromPool, agentUsername, nil)
	return hash, err
}

// beforeOpen, when set, runs after the wallet and the bid have been resolved but
// before any transaction is prepared. It mirrors the hook on openSessionByModelID
// and exists for the same reason: the guarded desktop flow has to decide whether
// a session already exists while holding the wallet/model lock, and it cannot
// know the model until the bid has been read.
func (s *BlockchainService) openSessionByBid(ctx context.Context, bidID common.Hash, duration *big.Int, directPayment bool, fromPool bool, agentUsername string, beforeOpen func(context.Context, common.Address, common.Hash) error) (common.Hash, structs.FundingSource, error) {
	if fromPool && directPayment {
		return common.Hash{}, "", ErrPoolStakeOnly
	}

	supply, err := s.GetTokenSupply(ctx)
	if err != nil {
		return common.Hash{}, "", lib.WrapError(ErrTokenSupply, err)
	}

	budget, err := s.GetTodaysBudget(ctx)
	if err != nil {
		return common.Hash{}, "", lib.WrapError(ErrBudget, err)
	}

	bid, err := s.GetBidByID(ctx, bidID)
	if err != nil {
		return common.Hash{}, "", lib.WrapError(ErrBid, err)
	}

	userAddr, err := s.GetMyAddress(ctx)
	if err != nil {
		return common.Hash{}, "", lib.WrapError(ErrMyAddress, err)
	}

	if bid.Provider == userAddr {
		return common.Hash{}, "", ErrOpenOwnBid
	}

	funding, err := s.newSessionFunding(ctx, userAddr, fromPool, directPayment)
	if err != nil {
		return common.Hash{}, "", err
	}

	if beforeOpen != nil {
		if err := beforeOpen(ctx, userAddr, bid.ModelAgentId); err != nil {
			return common.Hash{}, "", err
		}
	}

	isTee := false
	if s.attestationVerifier != nil {
		model, err := s.modelRegistry.GetModelById(ctx, bid.ModelAgentId)
		if err == nil {
			isTee = IsTeeModel(model.Tags)
		}
	}

	hash, source, _, err := s.tryOpenSession(ctx, bid, duration, supply, budget, userAddr, directPayment, funding, false, agentUsername, isTee)
	return hash, source, err
}

// OpenSessionByModelId opens a session with the best-rated provider of a
// model that accepts it.
func (s *BlockchainService) OpenSessionByModelId(ctx context.Context, modelID common.Hash, duration *big.Int, directPayment bool, fromPool bool, isFailoverEnabled bool, omitProvider common.Address, agentUsername string) (common.Hash, error) {
	hash, _, err := s.openSessionByModelID(ctx, modelID, duration, directPayment, fromPool, isFailoverEnabled, omitProvider, agentUsername, nil)
	return hash, err
}

func (s *BlockchainService) openSessionByModelID(ctx context.Context, modelID common.Hash, duration *big.Int, directPayment bool, fromPool bool, isFailoverEnabled bool, omitProvider common.Address, agentUsername string, beforeOpen func(context.Context, common.Address) error) (common.Hash, structs.FundingSource, error) {
	if fromPool && directPayment {
		return common.Hash{}, "", ErrPoolStakeOnly
	}

	userAddr, err := s.GetMyAddress(ctx)
	if err != nil {
		return common.Hash{}, "", lib.WrapError(ErrMyAddress, err)
	}
	funding, err := s.newSessionFunding(ctx, userAddr, fromPool, directPayment)
	if err != nil {
		return common.Hash{}, "", err
	}
	if beforeOpen != nil {
		// Guarded desktop opens check for a resumable session before provider
		// discovery and health probes. The caller holds the wallet/model lock,
		// so other guarded opens for this pair cannot race this decision.
		if err := beforeOpen(ctx, userAddr); err != nil {
			return common.Hash{}, "", err
		}
	}

	supply, err := s.GetTokenSupply(ctx)
	if err != nil {
		return common.Hash{}, "", lib.WrapError(ErrTokenSupply, err)
	}

	budget, err := s.GetTodaysBudget(ctx)
	if err != nil {
		return common.Hash{}, "", lib.WrapError(ErrBudget, err)
	}

	modelStats, err := s.sessionRouter.GetModelStats(ctx, modelID)
	if err != nil {
		return common.Hash{}, "", lib.WrapError(ErrModel, err)
	}

	isTee := false
	if s.attestationVerifier != nil {
		model, err := s.modelRegistry.GetModelById(ctx, modelID)
		if err == nil {
			isTee = IsTeeModel(model.Tags)
		}
	}

	bidIDs, bids, providerStats, providers, err := s.GetAllBidsWithRating(ctx, modelID)
	if err != nil {
		return common.Hash{}, "", lib.WrapError(ErrBid, err)
	}

	if len(bids) == 0 {
		return common.Hash{}, "", ErrNoBid
	}

	minStake, err := s.getMinStakeCached(ctx)
	if err != nil {
		return common.Hash{}, "", fmt.Errorf("failed to get min stake: %w", err)
	}

	type providerFailure struct {
		Provider string `json:"provider"`
		Reason   string `json:"reason"`
	}
	var failures []providerFailure

	log := s.requestLog(ctx)
	scoredBids := s.rateBids(bidIDs, bids, providerStats, providers, modelStats, minStake, log)

	// Hard filters (omitted provider, own bids) come first so the health
	// policy below only sees bids that are actually attemptable.
	candidates := make([]structs.ScoredBid, 0, len(scoredBids))
	distinctProviders := make(map[common.Address]struct{}, len(scoredBids))
	for _, bid := range scoredBids {
		providerAddr := bid.Bid.Provider
		if providerAddr == omitProvider {
			log.Infof("skipping omitted provider %s", providerAddr.String())
			failures = append(failures, providerFailure{Provider: providerAddr.String(), Reason: "skipped: omitted provider"})
			continue
		}

		if providerAddr == userAddr {
			log.Infof("skipping own bid %s", bid.Bid.Id)
			continue
		}

		candidates = append(candidates, bid)
		distinctProviders[providerAddr] = struct{}{}
	}

	policy := s.sessionHealthPolicy
	if policy == "" {
		policy = HealthPolicyPermissive
	}
	// Single-bid caveat (healthPolicySingleBid: permissive): when the hard
	// filters leave a single bid — or a single provider for the model —
	// preferred/strict must not yield zero attempts, so the open is forced
	// permissive and the sole provider can still be tried.
	if policy != HealthPolicyPermissive && len(distinctProviders) <= 1 {
		log.Infof("health policy %q forced to permissive for this open: single candidate provider for model %s", policy, modelID)
		policy = HealthPolicyPermissive
	}

	if policy != HealthPolicyPermissive {
		classes, details := s.candidateModelHealth(ctx, candidates, modelID, isTee)
		keep, permissiveFallback := applyHealthPolicy(policy, classes)
		if permissiveFallback {
			log.Infof("health policy preferred: no provider reports model %s as healthy or degraded, falling back to permissive for this open", modelID)
		}

		kept := make([]structs.ScoredBid, 0, len(candidates))
		for i, bid := range candidates {
			if keep[i] {
				kept = append(kept, bid)
				continue
			}
			reason := fmt.Sprintf("skipped by health policy %s: %s", policy, details[i])
			log.Infof("provider %s %s", bid.Bid.Provider.String(), reason)
			failures = append(failures, providerFailure{Provider: bid.Bid.Provider.String(), Reason: reason})
		}
		candidates = kept
	}
	if beforeOpen != nil {
		// Recheck at the transaction boundary as well. Legacy/API callers do not
		// opt into the keyed guarded path and may have opened this model while
		// provider discovery was running after the fast check above.
		if err := beforeOpen(ctx, userAddr); err != nil {
			return common.Hash{}, "", err
		}
	}
	// Verifying NEAR through a provider can take minutes, so one through which it
	// has just failed goes last.
	sort.SliceStable(candidates, func(i, j int) bool {
		return !s.proxyService.RelayFailedRecently(candidates[i].Bid.Provider, modelID) &&
			s.proxyService.RelayFailedRecently(candidates[j].Bid.Provider, modelID)
	})
	// short stays true while every provider tried failed because no funding
	// source can cover its stake; the open then fails as a shortfall rather
	// than as an unreachable market.
	short := len(candidates) > 0
	for i, bid := range candidates {
		log.Infof("trying to open session with provider #%d %s", i, bid.Bid.Provider.String())
		durationCopy := new(big.Int).Set(duration)

		hash, source, tryNext, err := s.tryOpenSession(ctx, &bid.Bid, durationCopy, supply, budget, userAddr, directPayment, funding, isFailoverEnabled, agentUsername, isTee)
		if err != nil {
			log.Errorf("failed to open session with provider %s: %s", bid.Bid.Provider.String(), err.Error())
			failures = append(failures, providerFailure{Provider: bid.Bid.Provider.String(), Reason: err.Error()})
			short = short && isFundingShortfall(err)
			if tryNext {
				continue
			} else {
				return common.Hash{}, "", err
			}
		}

		return hash, source, nil
	}

	failuresJSON, _ := json.Marshal(failures)
	err = fmt.Errorf("no provider accepting session: %s", string(failuresJSON))
	if short && funding.pool != nil {
		return common.Hash{}, "", lib.WrapError(ErrPoolCapacity, err)
	}
	if short {
		return common.Hash{}, "", lib.WrapError(ErrFundingShortfall, err)
	}
	return common.Hash{}, "", err
}

func (s *BlockchainService) GetAllBidsWithRating(ctx context.Context, modelAgentID [32]byte) ([][32]byte, []m.IBidStorageBid, []sr.IStatsStorageProviderModelStats, []pr.IProviderStorageProvider, error) {
	batchSize := uint8(255)
	offset := big.NewInt(0)
	bids := make([]m.IBidStorageBid, 0)
	ids := make([][32]byte, 0)
	providerModelStats := make([]sr.IStatsStorageProviderModelStats, 0)
	providers := make([]pr.IProviderStorageProvider, 0)

	for {
		if ctx.Err() != nil {
			return nil, nil, nil, nil, ctx.Err()
		}

		idsBatch, bidsBatch, err := s.marketplace.GetActiveBidsByModel(ctx, modelAgentID, offset, batchSize, r.OrderASC)
		if err != nil {
			return nil, nil, nil, nil, err
		}

		ids = append(ids, idsBatch...)
		bids = append(bids, bidsBatch...)

		for _, bid := range bidsBatch {
			//TODO: replace with multicall
			providerModelStat, err := s.sessionRouter.GetProviderModelStats(ctx, modelAgentID, bid.Provider)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			provider, err := s.providerRegistry.GetProviderById(ctx, bid.Provider)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			providerModelStats = append(providerModelStats, *providerModelStat)
			providers = append(providers, *provider)
		}

		if len(bidsBatch) < int(batchSize) {
			break
		}

		offset.Add(offset, big.NewInt(int64(batchSize)))
	}

	return ids, bids, providerModelStats, providers, nil
}

// useGatewayStakeHeadroom is true only for GATE managed/gateway mode:
// GATEWAY_JOURNAL_PATH set, or an explicit max-stake limit on the request ctx.
// Unmanaged consumer opens keep the stock stake formula (no +0.01% / 300s floor).
func useGatewayStakeHeadroom(ctx context.Context) bool {
	if lib.GatewayManaged() {
		return true
	}
	if ctx == nil {
		return false
	}
	limit, _ := ctx.Value(lib.GatewayMaxStakeKey).(*big.Int)
	return limit != nil
}

// sessionDurationHeadroomSeconds pads the amount by one second of compute.
//
// stakeToStipend floors when it converts the amount to a stipend, and
// getSessionEnd floors again when it divides that stipend by the price, so an
// amount computed to land exactly on the requested duration can come out one
// second short. A second of headroom removes both truncations for a cost of
// well under a tenth of a percent on any session length the UI offers.
var sessionDurationHeadroomSeconds = big.NewInt(1)

// computeSessionTokenAmount returns the MOR amount openSession pulls for a
// session of the requested length.
//
// The amount does not depend on the payment method. SessionRouter.getSessionEnd
// prices every session as stakeToStipend(amount) / pricePerSecond, whether or
// not it is direct pay; direct pay changes only who the provider is paid by at
// close (the user's escrowed amount rather than the emissions pool). Returning
// price × duration for direct pay, as this did, bought roughly
// duration × budget ÷ supply seconds — currently about a three-hundredth of
// what was asked for — and reverted as SessionTooShort. The desktop app hid
// that by pre-inflating the duration it sent; the inflation has been removed
// along with this branch, so router and app now agree on one number.
//
// In gateway-managed mode (useGatewayStakeHeadroom), a companion gateway may
// be capping stake via MaxStakeWei, so the amount instead comes from
// lib.GatewaySessionStake, which enforces that cap.
func computeSessionTokenAmount(ctx context.Context, bid *structs.Bid, duration, supply, budget *big.Int, directPayment bool) (*big.Int, error) {
	if bid == nil || bid.PricePerSecond == nil {
		return nil, fmt.Errorf("invalid bid")
	}
	if duration == nil || duration.Sign() <= 0 {
		return nil, fmt.Errorf("invalid session duration")
	}
	if supply == nil || supply.Sign() <= 0 {
		return nil, fmt.Errorf("invalid token supply")
	}
	if budget == nil || budget.Sign() <= 0 {
		return nil, fmt.Errorf("invalid emissions budget")
	}
	if useGatewayStakeHeadroom(ctx) {
		return lib.GatewaySessionStake(&bid.PricePerSecond.Int, duration, supply, budget)
	}
	paidDuration := new(big.Int).Add(duration, sessionDurationHeadroomSeconds)
	cost := new(big.Int).Mul(&bid.PricePerSecond.Int, paidDuration)
	amount := new(big.Int).Mul(supply, cost)
	// Round up: rounding down is the other way a session lands short.
	amount.Add(amount, new(big.Int).Sub(budget, big.NewInt(1)))
	return amount.Div(amount, budget), nil
}

// EstimateOpenSessionStake reports the MOR amount an open would move, along
// with every input it was derived from, so a caller can show the user the real
// cost next to the amount being locked up.
//
// bidID selects the bid to quote. The zero hash quotes the highest-scored bid,
// which is the one an unattended open tries first. The quote names the source
// the open would draw the stake from, and the stake the pool of this wallet
// can draw now whenever the pool was read.
func (s *BlockchainService) EstimateOpenSessionStake(ctx context.Context, modelID common.Hash, bidID common.Hash, duration *big.Int, directPayment bool, fromPool bool) (*structs.OpenSessionStakeEstimate, error) {
	if fromPool && directPayment {
		return nil, ErrPoolStakeOnly
	}

	// The pool is read before the bids are rated, so a pool-only quote on a
	// diamond without the Stage 1 cut answers at once.
	var available *big.Int
	switch {
	case fromPool:
		hot, err := s.GetMyAddress(ctx)
		if err != nil {
			return nil, lib.WrapError(ErrMyAddress, err)
		}
		if available, err = s.delegateStakingFunding.GetAvailablePoolStake(ctx, hot, nil); err != nil {
			return nil, err
		}
	case !directPayment:
		// Without a wallet there is no pool to read, and the quote does not
		// need one otherwise.
		if hot, err := s.GetMyAddress(ctx); err == nil {
			if available, err = s.probePool(ctx, hot); err != nil {
				return nil, err
			}
		}
	}

	rated, err := s.GetRatedBids(ctx, modelID)
	if err != nil {
		return nil, err
	}
	if len(rated) == 0 {
		return nil, ErrNoBid
	}

	quoted := &rated[0]
	if bidID != (common.Hash{}) {
		quoted = nil
		for i := range rated {
			if rated[i].Bid.Id == bidID {
				quoted = &rated[i]
				break
			}
		}
		if quoted == nil {
			return nil, lib.WrapError(ErrBid, fmt.Errorf("bid %s is not among the rated bids for model %s", bidID.Hex(), modelID.Hex()))
		}
	}

	bid := &quoted.Bid
	supply, err := s.GetTokenSupply(ctx)
	if err != nil {
		return nil, err
	}
	budget, err := s.GetTodaysBudget(ctx)
	if err != nil {
		return nil, err
	}
	stake, err := computeSessionTokenAmount(ctx, bid, duration, supply, budget, directPayment)
	if err != nil {
		return nil, err
	}
	sessionCost := new(big.Int).Mul(&bid.PricePerSecond.Int, duration)
	settlement := "Staking returns the whole amount when the session closes; the provider is paid from emissions."
	if directPayment {
		settlement = "Direct payment pays the provider out of this amount at close and refunds the remainder."
	}
	source := structs.FundingSourceWallet
	if fromPool || (available != nil && available.Cmp(stake) >= 0) {
		source = structs.FundingSourcePool
	}
	poolAvailableStake := ""
	if available != nil {
		poolAvailableStake = available.String()
	}
	funding := " The app raises its MOR allowance for the diamond when the allowance is below ~3× stake_wei, then the diamond pulls it in openSession."
	switch {
	case fromPool:
		funding = " A pool open draws it from this wallet's delegate-staking pool instead, needs no MOR allowance, and fails when pool_available_stake_wei is below stake_wei."
	case source == structs.FundingSourcePool:
		funding = " pool_available_stake_wei covers it, so the open draws it from this wallet's delegate-staking pool instead and needs no MOR allowance."
	case available != nil:
		funding = " pool_available_stake_wei does not cover it, so the open draws it from the wallet's own MOR and fails when the wallet holds less than stake_wei." + funding
	}
	return &structs.OpenSessionStakeEstimate{
		StakeWei:           stake.String(),
		SessionCostWei:     sessionCost.String(),
		MorSupplyWei:       supply.String(),
		EmissionsBudgetWei: budget.String(),
		PricePerSecondWei:  bid.PricePerSecond.String(),
		DurationSeconds:    duration.String(),
		DirectPayment:      directPayment,
		BidID:              bid.Id.Hex(),
		TopBidProvider:     bid.Provider.Hex(),
		TopBidScore:        quoted.Score,
		Explanation: "stake_wei ≈ (total MOR supply × price_per_second × duration) ÷ today's emissions budget, rounded up. " +
			"It is not price_per_second × duration; that is session_cost_wei, the compute this session actually buys. " +
			settlement + funding,
		FromPool:              fromPool,
		FundingSource:         source,
		PoolAvailableStakeWei: poolAvailableStake,
	}, nil
}

// GetSessionDurationBounds reports the shortest and longest session the
// deployed contract accepts.
func (s *BlockchainService) GetSessionDurationBounds(ctx context.Context) (*structs.SessionDurationBounds, error) {
	minSeconds, err := s.sessionRouter.GetMinSessionDuration(ctx)
	if err != nil {
		return nil, err
	}
	maxSeconds, err := s.sessionRouter.GetMaxSessionDuration(ctx)
	if err != nil {
		return nil, err
	}
	return &structs.SessionDurationBounds{
		MinSeconds: minSeconds.String(),
		MaxSeconds: maxSeconds.String(),
	}, nil
}

// tryOpenSession opens a session on one bid, funded as funding allows, and
// reports the source that funded it.
func (s *BlockchainService) tryOpenSession(ctx context.Context, bid *structs.Bid, duration, supply, budget *big.Int, userAddr common.Address, directPayment bool, funding sessionFunding, failoverEnabled bool, agentUsername string, isTeeSession bool) (common.Hash, structs.FundingSource, bool, error) {
	log := s.requestLog(ctx)

	provider, err := s.providerRegistry.GetProviderById(ctx, bid.Provider)
	if err != nil {
		return common.Hash{}, "", false, lib.WrapError(ErrProvider, err)
	}

	// Healthcheck ping before opening the session: verifies the provider is
	// reachable and inspects its model health self-report from the pong. A
	// provider that answers but reports the bid's model as not serviceable
	// is skipped the same way an unreachable one is.
	pingCtx, cancelPing := context.WithTimeout(ctx, proxyapi.TimeoutPingDefault)
	_, _, models, err := s.proxyService.Ping(pingCtx, provider.Endpoint, bid.Provider)
	cancelPing()
	if err != nil {
		log.Warnf("provider %s healthcheck ping failed: %s", bid.Provider, err)
		return common.Hash{}, "", true, lib.WrapError(ErrProviderUnreachable, err)
	}
	canRelay := s.proxyService.CanRelay(bid.Provider, bid.ModelAgentId, isTeeSession)
	if status := blockingModelHealthStatus(models, bid.ModelAgentId, canRelay); status != "" {
		log.Warnf("provider %s reports model %s as %s, skipping", bid.Provider, bid.ModelAgentId, status)
		return common.Hash{}, "", true, lib.WrapError(ErrProviderModelUnhealthy, fmt.Errorf("model %s status: %s", bid.ModelAgentId, status))
	}

	relay, teeMode := "", ""
	recorded := s.proxyService.CanRelay(bid.Provider, bid.ModelAgentId, false)
	if canRelay {
		relayed, err := s.proxyService.PrepareRelay(ctx, provider.Endpoint, bid.Provider, bid.ModelAgentId, relayStatusIn(models, bid.ModelAgentId) != "")
		if err != nil {
			log.Warnf("NEAR relay of provider %s cannot be used: %s", bid.Provider, err)
			return common.Hash{}, "", true, fmt.Errorf("NEAR relay: %w", err)
		}
		if relayed {
			log.Infof("NEAR verified through the relay of provider %s", bid.Provider)
			isTeeSession = true
			relay, teeMode = nearrelay.Scheme, nearrelay.Scheme
		} else {
			// The caller reads the tags only when it attests, so a model that is
			// not known as tee has them read here.
			var tags []string
			var tagsErr error
			if !isTeeSession {
				model, err := s.modelRegistry.GetModelById(ctx, bid.ModelAgentId)
				if err == nil {
					tags = model.Tags
				}
				tagsErr = err
			}
			isTeeSession, teeMode = notRelayedTeeMode(isTeeSession, tags, tagsErr)
		}
	}

	if isTeeSession && relay == "" && s.attestationVerifier != nil {
		if err := s.attestationVerifier.VerifyProviderQuick(ctx, provider.Endpoint, bid.Provider.Hex(), true); err != nil {
			log.Warnf("TEE attestation failed for provider %s: %s", bid.Provider, err)
			return common.Hash{}, "", true, fmt.Errorf("TEE attestation failed: %w", err)
		}
		log.Infof("TEE attestation passed for provider %s", bid.Provider)
	}

	// Refresh supply/budget only in managed/gateway mode (Alan #889 review).
	// Unmanaged opens already fetched these once in the caller; avoid per-bid
	// failover RPC churn.
	if !directPayment && useGatewayStakeHeadroom(ctx) {
		timestamp := big.NewInt(time.Now().Unix())
		var refreshErr error
		supply, refreshErr = s.sessionRouter.GetTotalMORSupply(ctx, timestamp)
		if refreshErr != nil {
			return common.Hash{}, "", false, fmt.Errorf("failed to parse token supply: %w", refreshErr)
		}
		budget, refreshErr = s.sessionRouter.GetTodaysBudget(ctx, timestamp)
		if refreshErr != nil {
			return common.Hash{}, "", false, fmt.Errorf("failed to parse token budget: %w", refreshErr)
		}
	}
	amountTransferred, err := computeSessionTokenAmount(ctx, bid, duration, supply, budget, directPayment)
	if err != nil {
		return common.Hash{}, "", false, err
	}

	if err := lib.CheckGatewayStake(ctx, amountTransferred); err != nil {
		return common.Hash{}, "", false, err
	}
	// The source is chosen before the provider is asked for an approval, so a
	// stake no source can cover costs no approval. The stake follows the bid's
	// price, so the next bid may still fit: only a shortfall tries it, not a
	// diamond without the Stage 1 cut or a failed read.
	source, err := s.fundingSourceFor(ctx, funding, userAddr, amountTransferred)
	if err != nil {
		return common.Hash{}, "", isFundingShortfall(err), err
	}
	log.Infof("attempting to initiate session %s", map[string]string{
		"provider":          bid.Provider.String(),
		"directPayment":     strconv.FormatBool(directPayment),
		"funding":           string(source),
		"duration":          duration.String(),
		"bid":               bid.Id.String(),
		"endpoint":          provider.Endpoint,
		"amountTransferred": amountTransferred.String(),
	})

	initRes, err := s.proxyService.InitiateSession(ctx, userAddr, bid.Provider, amountTransferred, bid.Id, provider.Endpoint, relay)
	if err != nil {
		return common.Hash{}, "", true, lib.WrapError(ErrInitSession, err)
	}
	// Another open may have learned meanwhile that the provider relays the model.
	// Then this approval can be one for that open, which someone has held back.
	if relay == "" && !recorded && s.proxyService.CanRelay(bid.Provider, bid.ModelAgentId, false) {
		return common.Hash{}, "", true, errors.New("NEAR relay: the provider has meanwhile signed that it relays this model, open the session again")
	}

	// An automatic pool open falls back to the wallet with this approval; it
	// never asks the provider again, so one approval opens at most one session.
	hash, source, err := s.openSessionFunded(ctx, initRes.Approval, initRes.ApprovalSig, amountTransferred, directPayment, source, funding.pool == nil, agentUsername, isTeeSession, teeMode)
	if err != nil {
		return common.Hash{}, "", false, err
	}

	return hash, source, false, nil
}

// notRelayedTeeMode decides how a session is opened when the provider does not
// relay a model that it may relay: a TEE one, or one it relayed before. tags and
// tagsErr are a fresh read of the model's tags. A model with the tee tag, or
// whose tags cannot be read, is attested. One without the tag is an ordinary
// session, and its mode keeps the relay record from forcing its prompts through
// a relay.
func notRelayedTeeMode(isTeeSession bool, tags []string, tagsErr error) (bool, string) {
	if isTeeSession || tagsErr != nil || IsTeeModel(tags) {
		return true, sessionrepo.TeeModeSecretVM
	}
	return false, sessionrepo.TeeModeNone
}

// modelHealthClass is the consumer-side classification of a provider's model
// health self-report, used by the session health policy.
type modelHealthClass int

const (
	// modelHealthUnknown: no report at all (pre-upgrade provider or health
	// checks disabled), the model is absent from the report, or the reported
	// status carries no serviceability signal (skipped, no_bid).
	modelHealthUnknown modelHealthClass = iota
	// modelHealthHealthy: the provider reports the model as healthy.
	modelHealthHealthy
	// modelHealthDegraded: serving at reduced capacity. Serviceable under
	// permissive and preferred (capacity risk is not "don't open"); only
	// strict excludes it.
	modelHealthDegraded
	// modelHealthBlocked: the report says a session for the model would not
	// be serviceable (unhealthy, tee_unverified, no_model_configured);
	// skipped under every policy.
	modelHealthBlocked
	// modelHealthUnreachable: the healthcheck ping itself failed.
	modelHealthUnreachable
)

// classifyModelHealth maps the provider's model health self-report (from the
// healthcheck pong) to its consumer-side class for the given model, along
// with the raw reported status (empty when the model has no report).
//
// A model that the provider serves only through a NEAR relay carries a relay
// mark. canRelay makes its status count; without it the model is blocked as
// tee_unverified.
func classifyModelHealth(models []system.ModelHealthReport, modelID common.Hash, canRelay bool) (modelHealthClass, string) {
	for _, report := range models {
		if !strings.EqualFold(report.ModelID, modelID.Hex()) {
			continue
		}
		status := report.Status
		if report.RelayStatus != "" {
			if !canRelay {
				return modelHealthBlocked, system.ModelHealthStatusTeeUnverified
			}
			status = report.RelayStatus
		}
		switch status {
		case system.ModelHealthStatusHealthy:
			return modelHealthHealthy, status
		case system.ModelHealthStatusDegraded:
			return modelHealthDegraded, status
		case system.ModelHealthStatusUnhealthy, system.ModelHealthStatusTeeUnverified, system.ModelHealthStatusNoModel:
			return modelHealthBlocked, status
		}
		return modelHealthUnknown, status
	}
	return modelHealthUnknown, ""
}

// relayStatusIn returns the NEAR relay mark that a provider's pong carries for
// modelID, empty if there is none.
func relayStatusIn(models []system.ModelHealthReport, modelID common.Hash) string {
	for _, report := range models {
		if strings.EqualFold(report.ModelID, modelID.Hex()) {
			return report.RelayStatus
		}
	}
	return ""
}

// blockingModelHealthStatus inspects the provider's model health self-report
// (from the healthcheck pong) and returns the reported status when it means a
// session for the model would not be serviceable: the model backend is
// unhealthy, its backend TEE attestation failed, or the provider has a bid
// but no backend configured for the model. An empty result means the session
// open may proceed — including when the report is absent (pre-upgrade
// provider or health checks disabled), since absence of data is not evidence
// of failure. This is the permissive baseline gate applied on every attempt
// regardless of the configured session health policy.
func blockingModelHealthStatus(models []system.ModelHealthReport, modelID common.Hash, canRelay bool) string {
	class, status := classifyModelHealth(models, modelID, canRelay)
	if class == modelHealthBlocked {
		return status
	}
	return ""
}

// applyHealthPolicy decides, per candidate provider, whether the session open
// loop should attempt it under the given health policy (classes[i] is the
// health class of candidate i for the model being opened). It returns keep
// flags aligned with classes and whether the preferred policy fell back to
// permissive because no candidate reported the model healthy or degraded.
// The single-bid caveat (forcing permissive when only one candidate remains)
// is handled by the caller before this point.
func applyHealthPolicy(policy string, classes []modelHealthClass) (keep []bool, permissiveFallback bool) {
	anyServiceable := false
	for _, c := range classes {
		if c == modelHealthHealthy || c == modelHealthDegraded {
			anyServiceable = true
			break
		}
	}

	keep = make([]bool, len(classes))
	for i, c := range classes {
		switch policy {
		case HealthPolicyStrict:
			keep[i] = c == modelHealthHealthy
		case HealthPolicyPreferred:
			if anyServiceable {
				keep[i] = c == modelHealthHealthy || c == modelHealthDegraded
			} else {
				keep[i] = c == modelHealthUnknown
			}
		default:
			keep[i] = c != modelHealthBlocked && c != modelHealthUnreachable
		}
	}

	return keep, policy == HealthPolicyPreferred && !anyServiceable
}

// candidateModelHealth pings every candidate provider concurrently and
// classifies its self-reported health for the model. It returns classes and
// human-readable details (reported status or ping error) aligned with
// candidates. Used only for the preferred and strict policies; permissive
// keeps relying on the per-attempt ping inside tryOpenSession.
func (s *BlockchainService) candidateModelHealth(ctx context.Context, candidates []structs.ScoredBid, modelID common.Hash, isTee bool) ([]modelHealthClass, []string) {
	classes := make([]modelHealthClass, len(candidates))
	details := make([]string, len(candidates))

	var wg sync.WaitGroup
	for i := range candidates {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			providerAddr := candidates[i].Bid.Provider
			provider, err := s.providerRegistry.GetProviderById(ctx, providerAddr)
			if err != nil {
				classes[i] = modelHealthUnreachable
				details[i] = fmt.Sprintf("failed to get provider: %s", err)
				return
			}

			pingCtx, cancel := context.WithTimeout(ctx, proxyapi.TimeoutPingDefault)
			_, _, models, err := s.proxyService.Ping(pingCtx, provider.Endpoint, providerAddr)
			cancel()
			if err != nil {
				classes[i] = modelHealthUnreachable
				details[i] = fmt.Sprintf("healthcheck ping failed: %s", err)
				return
			}

			class, status := classifyModelHealth(models, modelID, s.proxyService.CanRelay(providerAddr, modelID, isTee))
			classes[i] = class
			if status == "" {
				status = "no health report for model"
			}
			details[i] = status
		}(i)
	}
	wg.Wait()

	return classes, details
}

func (s *BlockchainService) GetMyAddress(ctx context.Context) (common.Address, error) {
	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return common.Address{}, lib.WrapError(ErrPrKey, err)
	}

	return lib.PrivKeyBytesToAddr(prKey)
}

func (s *BlockchainService) CheckConnectivity(ctx context.Context, url string, addr common.Address) (time.Duration, error) {
	dur, _, _, err := s.proxyService.Ping(ctx, url, addr)
	return dur, err
}

func (s *BlockchainService) CheckPortOpen(ctx context.Context, urlStr string) (bool, error) {
	host, port, err := net.SplitHostPort(urlStr)
	if err != nil {
		return false, err
	}
	portInt, err := strconv.ParseInt(port, 10, 0)
	if err != nil {
		return false, err
	}

	body, _ := json.Marshal(struct {
		Host  string  `json:"host"`
		Ports []int64 `json:"ports"`
	}{
		Host:  host,
		Ports: []int64{portInt},
	})

	req, err := http.NewRequestWithContext(ctx, "POST", "https://portchecker.io/api/query", bytes.NewBuffer(body))
	if err != nil {
		return false, err
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("unexpected status code: %d", res.StatusCode)
	}

	var response struct {
		Error bool
		Msg   string
		Check []struct {
			Port   int
			Status bool
		}
		Host string
	}

	err = json.NewDecoder(res.Body).Decode(&response)
	if err != nil {
		return false, err
	}

	if response.Error {
		return false, fmt.Errorf("portchecker.io error: %s", response.Msg)
	}

	if len(response.Check) != 1 {
		return false, fmt.Errorf("unexpected response from portchecker.io")
	}

	return response.Check[0].Status, nil
}

func (s *BlockchainService) getTransactOpts(ctx context.Context, privKey lib.HexString) (*bind.TransactOpts, error) {
	privateKey, err := crypto.ToECDSA(privKey)
	if err != nil {
		return nil, err
	}

	chainId, err := s.ethClient.ChainID(ctx)
	if err != nil {
		return nil, err
	}

	transactOpts, err := bind.NewKeyedTransactorWithChainID(privateKey, chainId)
	if err != nil {
		return nil, err
	}

	// NOTE: We intentionally don't set Nonce here. When Nonce is nil,
	// go-ethereum's bind library will automatically fetch the pending nonce
	// at transaction submission time, which handles most cases correctly.

	if s.legacyTx {
		gasPrice, err := s.ethClient.SuggestGasPrice(ctx)
		if err != nil {
			return nil, err
		}
		transactOpts.GasPrice = gasPrice
	}

	transactOpts.Value = big.NewInt(0)
	transactOpts.Context = ctx

	return transactOpts, nil
}

// sendWalletTx sends one transaction from the node wallet the way CloseSession
// does: under the gateway wallet lock and through the escalator, with the
// attempt and the signed transaction journaled under kind before it is
// broadcast. build makes the transaction without sending it (opts.NoSend).
func (s *BlockchainService) sendWalletTx(ctx context.Context, kind string, build func(opts *bind.TransactOpts) (*types.Transaction, error)) (common.Hash, error) {
	unlock, lockErr := lib.GatewayWalletLock(ctx)
	if lockErr != nil {
		return common.Hash{}, lockErr
	}
	defer unlock()

	prKey, err := s.privateKey.GetPrivateKey()
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrPrKey, err)
	}

	baseOpts, err := s.getTransactOpts(ctx, prKey)
	if err != nil {
		return common.Hash{}, lib.WrapError(ErrTxOpts, err)
	}

	receipt, err := s.txEscalator.SendWithEscalation(
		ctx,
		baseOpts,
		func(opts *bind.TransactOpts) (*types.Transaction, error) {
			if err := lib.GatewayAttempt(ctx, kind); err != nil {
				return nil, err
			}
			tx, err := build(opts)
			if opts.NoSend && err != nil && tx == nil {
				lib.GatewayBuildFailure(ctx, kind)
			}
			lib.GatewayRecord(ctx, kind, tx)
			return tx, err
		},
		s.legacyTx,
	)
	if err != nil {
		s.handleTxError(ctx, baseOpts.From, err)
		return common.Hash{}, lib.WrapError(ErrSendTx, err)
	}

	if receipt.Status != 1 {
		return receipt.TxHash, lib.WrapError(ErrSendTx, fmt.Errorf("%s tx failed with status %d", kind, receipt.Status))
	}

	return receipt.TxHash, nil
}

func (s *BlockchainService) signTx(ctx context.Context, tx *types.Transaction, privKey lib.HexString) (*types.Transaction, error) {
	privateKey, err := crypto.ToECDSA(privKey)
	if err != nil {
		return nil, err
	}

	chainId, err := s.ethClient.ChainID(ctx)
	if err != nil {
		return nil, err
	}

	return types.SignTx(tx, types.NewEIP155Signer(chainId), privateKey)
}

func (s *BlockchainService) getMinStakeCached(ctx context.Context) (*big.Int, error) {
	if s.minStake != nil {
		return s.minStake, nil
	}

	minStake, err := s.providerRegistry.GetMinStake(ctx)
	if err != nil {
		return nil, err
	}
	s.minStake = minStake
	return minStake, nil
}

// handleTxError logs transaction errors for debugging.
func (s *BlockchainService) handleTxError(ctx context.Context, addr common.Address, err error) {
	if lib.IsNonceError(err) {
		s.log.Warnf("Nonce error for %s: %v", addr.Hex(), err)
	}
}

func isExecutionReverted(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "execution reverted") || strings.Contains(msg, "revert")
}

// contractErrorName is the name of the custom contract error err was decoded
// to, or "" when err is not a decoded revert. A decoded revert's message says
// "EVM error", so isExecutionReverted does not match it.
func contractErrorName(err error) string {
	evmErr := lib.EVMError{}
	if errors.As(err, &evmErr) {
		return evmErr.Abi.Name
	}
	return ""
}

// isSessionAlreadyClosed is the string fallback for nodes that surface a custom
// error only as "execution reverted" text. contractErrorName is authoritative
// when the ABI error decodes.
func isSessionAlreadyClosed(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sessionalreadyclosed") ||
		strings.Contains(msg, "session already closed")
}

// isPoolShortfall reports the reverts of a pool open whose stake the pool
// cannot draw: getAvailablePoolStake is the smaller of its liquidity and its
// funders' capacity, and openSessionFromPool checks both.
func isPoolShortfall(err error) bool {
	switch contractErrorName(err) {
	case "DelegateStakingInsufficientLiquidity", "DelegateStakingInsufficientCapacity":
		return true
	default:
		return false
	}
}

func isInsufficientAllowance(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "insufficient allowance")
}

func isInsufficientETH(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "insufficient funds for gas") ||
		strings.Contains(msg, "insufficient funds for intrinsic transaction cost")
}

func isInsufficientMOR(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "transfer amount exceeds balance") ||
		strings.Contains(msg, "erc20: transfer amount exceeds balance")
}

func isGasCapExceeded(err error) bool {
	return errors.Is(err, lib.ErrMaxGasExceeded)
}

func isTxNotMined(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not mined after all escalation") ||
		strings.Contains(msg, "transaction not mined")
}

// classifyOpenSessionError wraps a raw chain error from OpenSession with
// user-friendly context so the frontend can display actionable guidance.
func classifyOpenSessionError(stage string, err error) error {
	switch {
	case isInsufficientETH(err):
		return fmt.Errorf("%s: insufficient ETH for gas — add ETH to your wallet to cover transaction fees. Original: %w", stage, err)
	case isInsufficientMOR(err):
		return fmt.Errorf("%s: insufficient MOR balance — your wallet does not have enough MOR to stake for this session length. Original: %w", stage, err)
	case isGasCapExceeded(err):
		return fmt.Errorf("%s: gas price needed exceeds the configured cap — the network is not including transactions at a sane price. Wait for it to recover or raise ETH_NODE_MAX_GAS_PRICE_GWEI. Original: %w", stage, err)
	case isTxNotMined(err):
		return fmt.Errorf("%s: transaction was submitted but not confirmed within the wait window — it may still be mined. Check your sessions before retrying so a late confirmation does not open a second session. Original: %w", stage, err)
	default:
		return fmt.Errorf("%s: %w", stage, err)
	}
}

// classifyCloseSessionError wraps a raw chain error from CloseSession.
func classifyCloseSessionError(err error) error {
	switch {
	case contractErrorName(err) == "SessionAlreadyClosed" || isSessionAlreadyClosed(err):
		// Idempotent outcome: the session is already in the state the caller wanted.
		return fmt.Errorf("close session failed: session is already closed: %w", ErrSessionAlreadyClosed)
	case isInsufficientETH(err):
		return fmt.Errorf("close session failed: insufficient ETH for gas — add ETH to your wallet to cover the close transaction fee. Original: %w", err)
	// A diamond with the Stage 1 cut records an unpaid provider reward as debt
	// instead of reverting, so only a diamond without the cut gets here.
	case isInsufficientAllowance(err):
		return fmt.Errorf("close session failed: the protocol funding account does not have enough MOR allowance to pay the provider, "+
			"which only blocks a close on a diamond without the Stage 1 upgrade — "+
			"this is a network-level issue, not a wallet issue. The auto-close will keep retrying. Original: %w", err)
	case isGasCapExceeded(err):
		return fmt.Errorf("close session failed: gas price needed exceeds the configured cap — the network is not including transactions at a sane price. The auto-close will retry once it recovers, or raise ETH_NODE_MAX_GAS_PRICE_GWEI. Original: %w", err)
	case isTxNotMined(err):
		return fmt.Errorf("close session failed: transaction was submitted but not confirmed within the wait window — it may still be mined. Check the session state before retrying. Original: %w", err)
	default:
		return fmt.Errorf("close session failed: %w", err)
	}
}
