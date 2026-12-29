package blockchainapi

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/interfaces/mocks"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/registries"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type revertError struct {
	msg  string
	data []byte
}

func (e revertError) Error() string          { return e.msg }
func (e revertError) ErrorData() interface{} { return hexutil.Encode(e.data) }

func packSelectorNotRegistered() []byte {
	stringType, _ := abi.NewType("string", "", nil)
	reason, _ := abi.Arguments{{Type: stringType}}.Pack("Diamond: selector is not registered")
	return append(common.FromHex("0x08c379a0"), reason...)
}

func packMinSessionDuration(val uint32) []byte {
	uint32Type, _ := abi.NewType("uint32", "", nil)
	out, _ := abi.Arguments{{Type: uint32Type}}.Pack(val)
	return out
}

func packMaxSessionDuration(val *big.Int) []byte {
	uint128Type, _ := abi.NewType("uint128", "", nil)
	out, _ := abi.Arguments{{Type: uint128Type}}.Pack(val)
	return out
}

const testSessionDiamondAddr = "0x0000000000000000000000000000000000000001"

func newTestSessionService(client *mocks.EthClientMock) *BlockchainService {
	addr := common.HexToAddress(testSessionDiamondAddr)
	sr := registries.NewSessionRouter(addr, client, nil, lib.NewTestLogger())
	return &BlockchainService{
		sessionRouter: sr,
	}
}

func TestGetSessionDurationBounds_Normal(t *testing.T) {
	client := mocks.NewEthClientMock(t)
	client.EXPECT().CallContract(mock.Anything, mock.AnythingOfType("ethereum.CallMsg"), mock.Anything).
		Return(packMinSessionDuration(600), nil).Once()
	client.EXPECT().CallContract(mock.Anything, mock.AnythingOfType("ethereum.CallMsg"), mock.Anything).
		Return(packMaxSessionDuration(big.NewInt(604800)), nil).Once()

	svc := newTestSessionService(client)
	bounds, err := svc.GetSessionDurationBounds(context.Background())
	require.NoError(t, err)
	require.Equal(t, "600", bounds.MinSeconds)
	require.Equal(t, "604800", bounds.MaxSeconds)
}

func TestGetSessionDurationBounds_MinSelectorNotRegistered(t *testing.T) {
	client := mocks.NewEthClientMock(t)
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(nil, revertError{msg: "execution reverted", data: packSelectorNotRegistered()}).Once()
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(packMaxSessionDuration(big.NewInt(604800)), nil).Once()

	svc := newTestSessionService(client)
	bounds, err := svc.GetSessionDurationBounds(context.Background())
	require.NoError(t, err)
	require.Equal(t, "300", bounds.MinSeconds)
	require.Equal(t, "604800", bounds.MaxSeconds)
}

func TestGetSessionDurationBounds_MinOtherError(t *testing.T) {
	client := mocks.NewEthClientMock(t)
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(nil, errors.New("network error")).Once()

	svc := newTestSessionService(client)
	_, err := svc.GetSessionDurationBounds(context.Background())
	require.ErrorContains(t, err, "network error")
}

func TestGetSessionDurationBounds_MaxError(t *testing.T) {
	client := mocks.NewEthClientMock(t)
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(packMinSessionDuration(600), nil).Once()
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(nil, errors.New("max read error")).Once()

	svc := newTestSessionService(client)
	_, err := svc.GetSessionDurationBounds(context.Background())
	require.ErrorContains(t, err, "max read error")
}

func TestGetSessionDurationBounds_MaxSelectorNotRegistered(t *testing.T) {
	client := mocks.NewEthClientMock(t)
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(packMinSessionDuration(600), nil).Once()
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(nil, revertError{msg: "execution reverted", data: packSelectorNotRegistered()}).Once()

	svc := newTestSessionService(client)
	bounds, err := svc.GetSessionDurationBounds(context.Background())
	require.Error(t, err)
	require.Nil(t, bounds)
}

func TestVideoSessionBounds_Normal(t *testing.T) {
	client := mocks.NewEthClientMock(t)
	client.EXPECT().CallContract(mock.Anything, mock.AnythingOfType("ethereum.CallMsg"), mock.Anything).
		Return(packMinSessionDuration(600), nil).Once()
	client.EXPECT().CallContract(mock.Anything, mock.AnythingOfType("ethereum.CallMsg"), mock.Anything).
		Return(packMaxSessionDuration(big.NewInt(604800)), nil).Once()

	svc := newTestSessionService(client)
	min, max, err := svc.VideoSessionBounds(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(600), min)
	require.Equal(t, int64(604800), max)
}

func TestVideoSessionBounds_MinSelectorNotRegistered(t *testing.T) {
	client := mocks.NewEthClientMock(t)
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(nil, revertError{msg: "execution reverted", data: packSelectorNotRegistered()}).Once()
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(packMaxSessionDuration(big.NewInt(604800)), nil).Once()

	svc := newTestSessionService(client)
	min, max, err := svc.VideoSessionBounds(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(300), min)
	require.Equal(t, int64(604800), max)
}

func TestVideoSessionBounds_MinOtherError(t *testing.T) {
	client := mocks.NewEthClientMock(t)
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(nil, errors.New("network error")).Once()

	svc := newTestSessionService(client)
	_, _, err := svc.VideoSessionBounds(context.Background())
	require.ErrorContains(t, err, "network error")
}

func TestVideoSessionBounds_MaxMissing(t *testing.T) {
	client := mocks.NewEthClientMock(t)
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(packMinSessionDuration(600), nil).Once()
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(nil, revertError{msg: "execution reverted", data: packSelectorNotRegistered()}).Once()

	svc := newTestSessionService(client)
	min, max, err := svc.VideoSessionBounds(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(600), min)
	require.Equal(t, int64(0), max)
}

func TestVideoSessionBounds_MaxOtherError(t *testing.T) {
	client := mocks.NewEthClientMock(t)
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(packMinSessionDuration(600), nil).Once()
	client.EXPECT().CallContract(mock.Anything, mock.Anything, mock.Anything).
		Return(nil, errors.New("max error")).Once()

	svc := newTestSessionService(client)
	_, _, err := svc.VideoSessionBounds(context.Background())
	require.ErrorContains(t, err, "max error")
}
