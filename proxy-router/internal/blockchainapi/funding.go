package blockchainapi

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/blockchainapi/structs"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/contracts/bindings/delegatestakingfunding"
	r "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/registries"
	"github.com/ethereum/go-ethereum/common"
)

// ErrFundingShortfall fails an open the router funds on its own when neither
// the delegate-staking pool of the node wallet nor the wallet's own MOR covers
// the stake. The error names both shortfalls.
var ErrFundingShortfall = errors.New("neither the pool nor the wallet can cover the session stake")

// errOpenTxReverted marks an open whose tx was mined and reverted: it can no
// longer land, but like any broadcast tx it keeps the agent debit.
var errOpenTxReverted = errors.New("reverted on chain")

// sessionFunding is the funding of one open, fixed before any bid is tried.
//
// fromPool true sets pool: every stake must fit the pool and nothing falls
// back to the wallet. A direct-payment open leaves both fields unset and is
// funded by the wallet. Any other open is automatic: available is what the
// pool could stake when it was read, or nil when the pool step is skipped.
type sessionFunding struct {
	pool      *poolCapacity
	available *big.Int
}

// newSessionFunding fixes the funding of one open by hot. fromPool true reads
// the pool once, so a diamond without the Stage 1 cut fails the open before
// any bid is rated. An automatic open reads it once too and reuses the value
// for every bid: the send itself handles a pool that drains in between.
func (s *BlockchainService) newSessionFunding(ctx context.Context, hot common.Address, fromPool, directPayment bool) (sessionFunding, error) {
	switch {
	case fromPool:
		pool, err := s.newPoolCapacity(ctx, hot)
		return sessionFunding{pool: pool}, err
	case directPayment:
		s.requestLog(ctx).Debugf("a direct-payment session is funded by the wallet, skipping the pool of %s", hot.Hex())
		return sessionFunding{}, nil
	}
	available, err := s.probePool(ctx, hot)
	return sessionFunding{available: available}, err
}

// probePool reads what the pool of hot can stake for an automatic open, or nil
// when the pool step is skipped.
func (s *BlockchainService) probePool(ctx context.Context, hot common.Address) (*big.Int, error) {
	available, readErr := s.delegateStakingFunding.GetAvailablePoolStake(ctx, hot, nil)
	var balances *delegatestakingfunding.IDelegateStakingStoragePoolBalances
	if readErr == nil && available.Sign() == 0 {
		balances, readErr = s.delegateStakingFunding.GetPoolBalances(ctx, hot, nil)
	}
	stake, err := automaticPoolStake(available, balances, readErr)
	if err == nil && stake == nil {
		if readErr != nil {
			s.requestLog(ctx).Debugf("skipping the pool step, the diamond does not serve the delegate-staking pool: %s", readErr)
		} else {
			s.requestLog(ctx).Debugf("skipping the pool step, %s has no delegate-staking pool", hot.Hex())
		}
	}
	return stake, err
}

// automaticPoolStake is the pool side of an automatic open: what the pool can
// stake, or nil to skip the pool step. getAvailablePoolStake never reverts on
// a diamond with the Stage 1 cut, so a revert means a diamond without it, even
// when the RPC drops the revert data that names it. A pool that holds nothing
// at all means the wallet has no pool. Any other read error fails the open:
// only a capacity shortfall moves an open to the wallet.
func automaticPoolStake(available *big.Int, balances *delegatestakingfunding.IDelegateStakingStoragePoolBalances, readErr error) (*big.Int, error) {
	if readErr != nil {
		if errors.Is(readErr, r.ErrStage1NotDeployed) || isExecutionReverted(readErr) || contractErrorName(readErr) != "" {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read the delegate-staking pool: %w", readErr)
	}
	if available.Sign() == 0 && poolHoldsNothing(balances) {
		return nil, nil
	}
	return available, nil
}

func poolHoldsNothing(b *delegatestakingfunding.IDelegateStakingStoragePoolBalances) bool {
	return b != nil && b.Free.Sign() == 0 && b.InSession.Sign() == 0 && b.Locked.Sign() == 0 && b.PendingTotal.Sign() == 0
}

// fundingSourceFor picks what funds the stake of one bid. The stake follows
// the bid's price, so a shortfall (isFundingShortfall) lets the caller try the
// next bid; a failed read does not.
func (s *BlockchainService) fundingSourceFor(ctx context.Context, funding sessionFunding, hot common.Address, stake *big.Int) (structs.FundingSource, error) {
	if funding.pool != nil {
		if err := s.checkPoolCapacity(ctx, funding.pool, stake); err != nil {
			return "", err
		}
		return structs.FundingSourcePool, nil
	}

	var balance *big.Int
	if funding.available != nil && funding.available.Cmp(stake) < 0 {
		var err error
		if balance, err = s.morToken.GetBalance(ctx, hot); err != nil {
			return "", fmt.Errorf("failed to get MOR balance: %w", err)
		}
	}
	source, err := autoFundingSource(funding.available, balance, stake, hot)
	if err == nil && balance != nil {
		s.requestLog(ctx).Infof("the pool of %s can stake %s, less than the %s the session needs, opening from the wallet", hot.Hex(), funding.available, stake)
	}
	return source, err
}

// autoFundingSource picks the source of an automatic open: the pool when its
// available stake covers the whole stake, otherwise the wallet. available is
// nil when the pool step is skipped; balance, the wallet's MOR, is read only
// when the pool cannot cover. A stake is never split between the two.
func autoFundingSource(available, balance, stake *big.Int, hot common.Address) (structs.FundingSource, error) {
	switch {
	case available == nil:
		return structs.FundingSourceWallet, nil
	case available.Cmp(stake) >= 0:
		return structs.FundingSourcePool, nil
	case balance != nil && balance.Cmp(stake) >= 0:
		return structs.FundingSourceWallet, nil
	}
	return "", fmt.Errorf("%w: the session needs %s, the pool of %s can stake %s and the wallet holds %s", ErrFundingShortfall, stake, hot.Hex(), available, balance)
}

func isFundingShortfall(err error) bool {
	return errors.Is(err, ErrPoolCapacity) || errors.Is(err, ErrFundingShortfall)
}

// fallBackToWallet reports whether a failed pool open the router chose on its
// own (auto) is sent again from the wallet. Only a pool that could not draw
// the stake at send time qualifies: it drained after the capacity read, and
// the open reverted at its gas estimate or on chain (ErrPoolCapacity). A pool
// open that may still land never does, nor does any provider, approval,
// network or other error.
func fallBackToWallet(auto bool, err error) bool {
	return auto && (isPoolShortfall(err) || errors.Is(err, ErrPoolCapacity)) &&
		!errors.Is(err, lib.ErrTxStillPending) && !errors.Is(err, lib.ErrEscalationFailed)
}

// isUndecodedRevert reports a revert the router could not decode: the RPC
// returned its data in a shape the router does not read, or none at all.
func isUndecodedRevert(err error) bool {
	return isExecutionReverted(err) && contractErrorName(err) == ""
}

// undecodedPoolShortfall reports a failed pool open that counts as a pool
// shortfall although its revert was not decoded: nothing from it can still
// land, and a fresh read (available, nil when the read failed) shows the pool
// cannot cover the stake.
func undecodedPoolShortfall(err error, mayLand bool, available, stake *big.Int) bool {
	return !mayLand && isUndecodedRevert(err) && available != nil && available.Cmp(stake) < 0
}

// approvalNamesUser reports whether a provider approval,
// abi.encode(bidId, chainId, user, timestamp), names user. openSessionFromPool
// rejects an approval for another user; openSession ignores the field.
func approvalNamesUser(approval []byte, user common.Address) bool {
	return len(approval) == 128 && common.BytesToAddress(approval[64:96]) == user
}
