package blockchainapi

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/interfaces/mocks"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// The claimable figure is measured at the head block's timestamp, read at the
// same block as the session and the provider, never at the node's clock.
func TestBlockTime(t *testing.T) {
	t.Run("returns the header time at the block", func(t *testing.T) {
		client := mocks.NewEthClientMock(t)
		block := big.NewInt(42)
		client.EXPECT().HeaderByNumber(mock.Anything, block).Return(&types.Header{Time: 1_700_000_123}, nil)

		got, err := blockTime(context.Background(), client, block)
		require.NoError(t, err)
		require.Equal(t, int64(1_700_000_123), got)
	})

	t.Run("wraps a header read error", func(t *testing.T) {
		client := mocks.NewEthClientMock(t)
		block := big.NewInt(100)
		readErr := errors.New("header unavailable")
		client.EXPECT().HeaderByNumber(mock.Anything, block).Return(nil, readErr)

		_, err := blockTime(context.Background(), client, block)
		require.ErrorIs(t, err, readErr)
	})
}
