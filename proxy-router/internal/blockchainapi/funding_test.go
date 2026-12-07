package blockchainapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"testing"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/blockchainapi/structs"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	morrpc "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/proxyapi/morrpcmessage"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/contracts/bindings/delegatestakingfunding"
	r "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/registries"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// An automatic open skips the pool step without an error when the diamond has
// no Stage 1 cut or the wallet has no pool, and fails on any other read error.
// A pool with nothing available but stake still locked is a pool, not "none".
func TestAutomaticPoolStake(t *testing.T) {
	zero := func(locked int64) *delegatestakingfunding.IDelegateStakingStoragePoolBalances {
		return &delegatestakingfunding.IDelegateStakingStoragePoolBalances{Free: big.NewInt(0), InSession: big.NewInt(0), Locked: big.NewInt(locked), PendingTotal: big.NewInt(0)}
	}
	cases := []struct {
		name      string
		available *big.Int
		balances  *delegatestakingfunding.IDelegateStakingStoragePoolBalances
		readErr   error
		want      *big.Int
		wantErr   bool
	}{
		{"no Stage 1 cut", nil, nil, lib.WrapError(r.ErrStage1NotDeployed, errors.New("execution reverted: Diamond: selector is not registered")), nil, false},
		{"revert without data", nil, nil, errors.New("execution reverted"), nil, false},
		{"network error", nil, nil, errors.New("dial tcp: connection refused"), nil, true},
		{"no pool", big.NewInt(0), zero(0), nil, nil, false},
		{"pool stake all locked", big.NewInt(0), zero(5), nil, big.NewInt(0), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := automaticPoolStake(tc.available, tc.balances, tc.readErr)
			require.Equal(t, tc.wantErr, err != nil, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// An automatic open takes the pool only when it covers the whole stake, never
// splits it, and fails with both shortfalls named when neither covers.
func TestAutoFundingSource(t *testing.T) {
	stake, hot := big.NewInt(100), common.HexToAddress("0x1")
	cases := []struct {
		name               string
		available, balance *big.Int
		want               structs.FundingSource
	}{
		{"pool step skipped", nil, nil, structs.FundingSourceWallet},
		{"pool covers the whole stake", big.NewInt(100), nil, structs.FundingSourcePool},
		{"pool short, wallet covers", big.NewInt(99), big.NewInt(100), structs.FundingSourceWallet},
		{"both short", big.NewInt(60), big.NewInt(70), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := autoFundingSource(tc.available, tc.balance, stake, hot)
			require.Equal(t, tc.want, got)
			if tc.want != "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrFundingShortfall)
			require.Contains(t, err.Error(), "needs 100, the pool of "+hot.Hex()+" can stake 60 and the wallet holds 70")
		})
	}
}

// A pool open the router chose falls back to the wallet only when the pool
// could not draw the stake at send time and no pool tx can still land.
func TestFallBackToWallet(t *testing.T) {
	revert := func(name string) error { return lib.EVMError{Abi: abi.Error{Name: name}} }
	// sent wraps a build error the way sendOpenTx returns it.
	sent := func(err error) error {
		return lib.WrapError(ErrSendTx, classifyOpenSessionError("open session failed", err))
	}
	shortfall := fmt.Errorf("failed to build transaction: %w", revert("DelegateStakingInsufficientLiquidity"))
	cases := []struct {
		name string
		auto bool
		err  error
		want bool
	}{
		{"pool drains between read and send", true, sent(shortfall), true},
		{"pool drains before the pool tx is mined", true, lib.WrapError(ErrSendTx, fmt.Errorf("open session tx 0x1: %w: %w", errOpenTxReverted, ErrPoolCapacity)), true},
		{"open tx reverted for another reason", true, lib.WrapError(ErrSendTx, fmt.Errorf("open session tx 0x1: %w", errOpenTxReverted)), false},
		{"fromPool true", false, sent(shortfall), false},
		{"provider error", true, sent(fmt.Errorf("failed to build transaction: %w", revert("SessionProviderSignatureMismatch"))), false},
		{"pool tx may still land", true, sent(fmt.Errorf("%w; %w: %w", shortfall, lib.ErrEscalationFailed, lib.ErrTxStillPending)), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, fallBackToWallet(tc.auto, tc.err))
		})
	}
}

// A failed pool open whose revert the router could not decode counts as a
// pool shortfall only when nothing can still land and a fresh read shows the
// pool cannot cover the stake; a decoded revert names its own cause.
func TestUndecodedPoolShortfall(t *testing.T) {
	undecoded := errors.New("failed to build transaction: Error: VM Exception while processing transaction: reverted with an unrecognized custom error (return data: 0x2d656e3e)")
	decoded := fmt.Errorf("failed to build transaction: %w", lib.EVMError{Abi: abi.Error{Name: "SessionProviderSignatureMismatch"}})
	stake := big.NewInt(100)
	cases := []struct {
		name      string
		err       error
		mayLand   bool
		available *big.Int
		want      bool
	}{
		{"pool drained", undecoded, false, big.NewInt(99), true},
		{"pool still covers", undecoded, false, big.NewInt(100), false},
		{"pool tx may still land", undecoded, true, big.NewInt(99), false},
		{"decoded provider revert", decoded, false, big.NewInt(99), false},
		{"pool read failed", undecoded, false, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, undecodedPoolShortfall(tc.err, tc.mayLand, tc.available, stake))
		})
	}
}

// A shortfall is a final 409, but an open whose tx may still be mined is not
// final, even when a rebuild reverted for the pool: a client that took it for
// final could retry with a new approval and open a second session.
func TestOpenErrorStatus(t *testing.T) {
	shortfall := fmt.Errorf("failed to build transaction: %w", lib.EVMError{Abi: abi.Error{Name: "DelegateStakingInsufficientLiquidity"}})
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"neither source covers", fmt.Errorf("%w: the session needs 100", ErrFundingShortfall), http.StatusConflict},
		{"pool-only open short", lib.WrapError(ErrPoolCapacity, errors.New("no provider accepting session")), http.StatusConflict},
		{"pool tx may still land", lib.WrapError(ErrSendTx, fmt.Errorf("%w; %w: %w", shortfall, lib.ErrEscalationFailed, lib.ErrTxStillPending)), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, stage1ErrorStatus(tc.err))
		})
	}
}

// openSessionFromPool rejects an approval for another user while openSession
// accepts it, so only an approval naming the node wallet is sent from the pool.
func TestApprovalNamesUser(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	wallet := common.HexToAddress("0x2")
	res, err := morrpc.NewMorRpc().InitiateSessionResponse(crypto.FromECDSAPub(&key.PublicKey), wallet, common.Hash{1}, crypto.FromECDSA(key), "1", big.NewInt(8453))
	require.NoError(t, err)
	var session morrpc.SessionRes
	require.NoError(t, json.Unmarshal(*res.Result, &session))

	require.True(t, approvalNamesUser(session.Approval, wallet))
	require.False(t, approvalNamesUser(session.Approval, common.HexToAddress("0x3")))
}
