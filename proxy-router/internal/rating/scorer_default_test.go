package rating

import (
	"fmt"
	"math"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseConfig(t *testing.T) {
	cfg := `{"weights":{"tps":0.24,"ttft":0.08,"duration":0.24,"success":0.32,"stake":0.12}}`
	k, err := NewScorerDefaultFromJSON([]byte(cfg))
	require.NoError(t, err)
	fmt.Printf("%+v", k)
}

func TestZeroObservations(t *testing.T) {
	sc := NewScorerDefault(ScorerDefaultParamsMock())
	args := NewScoreArgs()
	args.PricePerSecond.SetUint64(1)

	score := sc.GetScore(args)

	require.False(t, math.IsNaN(score), "score should not be NaN")
	require.False(t, math.IsInf(score, 0), "score should not be Inf")
}

func TestPriceIncrease(t *testing.T) {
	sc := NewScorerDefault(ScorerDefaultParamsMock())
	args := NewScoreArgs()
	args.PricePerSecond.SetUint64(1)

	score1 := sc.GetScore(args)

	args.PricePerSecond.SetUint64(2)
	score2 := sc.GetScore(args)

	require.Greater(t, score1, score2)
}

func TestFirstTTFTObservation(t *testing.T) {
	// when there is only one observation, of in rare case few with same values
	// the score should be the same (because standard deviation is 0)
	sc := NewScorerDefault(ScorerDefaultParamsMock())
	args := NewScoreArgs()
	args.PricePerSecond.SetUint64(10000000000000000)

	args.ProviderModel.TtftMs.Mean = 100
	args.ProviderModel.TotalCount = 1
	args.ProviderModel.SuccessCount = 1
	args.Model.Count = 1
	score1 := sc.GetScore(args)

	args.ProviderModel.TtftMs.Mean = 200
	args.ProviderModel.TotalCount = 1
	args.ProviderModel.SuccessCount = 1
	args.Model.Count = 1
	score2 := sc.GetScore(args)

	require.Equal(t, score1, score2)
}

func TestTPSImpact(t *testing.T) {
	sc := NewScorerDefault(ScorerDefaultParamsMock())
	args := NewScoreArgs()
	args.PricePerSecond.SetUint64(10000000000000000)

	args.Model.Count = 2
	args.Model.TpsScaled1000.Mean = 100
	args.Model.TpsScaled1000.SqSum = 1000

	args.ProviderModel.TpsScaled1000.Mean = 100
	args.ProviderModel.TotalCount = 1
	args.ProviderModel.SuccessCount = 1
	score1 := sc.GetScore(args)

	args.ProviderModel.TpsScaled1000.Mean = 150
	args.ProviderModel.TotalCount = 1
	args.ProviderModel.SuccessCount = 1
	score2 := sc.GetScore(args)

	require.Less(t, score1, score2)
}

func TestTTFTImpact(t *testing.T) {
	// when there is more than one observation, larger ttft should produce lower score
	sc := NewScorerDefault(ScorerDefaultParamsMock())
	args := NewScoreArgs()
	args.PricePerSecond.SetUint64(10000000000000000)

	args.Model.Count = 2
	args.Model.TtftMs.Mean = 100
	args.Model.TtftMs.SqSum = 1000

	args.ProviderModel.TtftMs.Mean = 100
	args.ProviderModel.TotalCount = 1
	args.ProviderModel.SuccessCount = 1
	score1 := sc.GetScore(args)

	args.ProviderModel.TtftMs.Mean = 150
	args.ProviderModel.TotalCount = 1
	args.ProviderModel.SuccessCount = 1
	score2 := sc.GetScore(args)

	require.Greater(t, score1, score2)
}

func TestSuccessScoreImpact(t *testing.T) {
	sc := NewScorerDefault(ScorerDefaultParamsMock())
	args := NewScoreArgs()
	args.PricePerSecond.SetUint64(10000000000000000)
	args.Model.Count = 2

	args.ProviderModel.TotalCount = 2
	args.ProviderModel.SuccessCount = 1
	score1 := sc.GetScore(args)

	args.ProviderModel.SuccessCount = 2
	score2 := sc.GetScore(args)

	require.Less(t, score1, score2)
}

func TestStakeScoreImpact(t *testing.T) {
	sc := NewScorerDefault(ScorerDefaultParamsMock())
	args := NewScoreArgs()
	args.PricePerSecond.SetUint64(10000000000000000)
	args.MinStake.SetUint64(1)

	args.ProviderStake.SetUint64(2)
	score1 := sc.GetScore(args)

	args.ProviderStake.SetUint64(3)
	score2 := sc.GetScore(args)

	require.Less(t, score1, score2)
}

func TestStakeScoreImpactLimit(t *testing.T) {
	// stake score should be capped at 10x min stake
	sc := NewScorerDefault(ScorerDefaultParamsMock())
	args := NewScoreArgs()
	args.PricePerSecond.SetUint64(10000000000000000)
	minStake := uint64(10)
	args.MinStake.SetUint64(minStake)

	args.ProviderStake.SetUint64(10 * minStake)
	score1 := sc.GetScore(args)

	args.ProviderStake.SetUint64(11 * minStake)
	score2 := sc.GetScore(args)

	require.Equal(t, score1, score2)
}

func TestStakeScoreAboveInt64(t *testing.T) {
	// a stake above 2^63 wei must score as a large stake, not wrap to a negative int64
	sc := NewScorerDefault(ScorerDefaultParamsMock())
	args := NewScoreArgs()
	args.PricePerSecond.SetUint64(10000000000000000)
	args.MinStake.SetUint64(200000000000000000) // 0.2 MOR

	args.ProviderStake.Mul(args.MinStake, big.NewInt(10))
	saturated := sc.GetScore(args)

	for _, mor := range []int64{10, 19, 1214, 100000} {
		args.ProviderStake.Mul(big.NewInt(mor), big.NewInt(1000000000000000000))
		require.Equal(t, saturated, sc.GetScore(args), "stake of %d MOR", mor)
	}
}

func TestStakeScoreBigRatio(t *testing.T) {
	// inside the range the score is the same ratio as before for values that fit in int64
	min, max := big.NewInt(10), big.NewInt(100)
	for _, v := range []int64{0, 10, 55, 100, 101} {
		require.Equal(t, normMinMax(v, 10, 100), normMinMaxBig(big.NewInt(v), min, max), "value %d", v)
	}
}

func TestPriceImpact(t *testing.T) {
	sc := NewScorerDefault(ScorerDefaultParamsMock())
	args := NewScoreArgs()
	args.PricePerSecond.SetUint64(10000000000000000)

	score1 := sc.GetScore(args)

	args.PricePerSecond.SetUint64(20000000000000000)
	score2 := sc.GetScore(args)

	require.Greater(t, score1, score2)
}

func TestNegativeSqSumDoesNotProduceNaN(t *testing.T) {
	sc := NewScorerDefault(ScorerDefaultParamsMock())
	args := NewScoreArgs()
	args.PricePerSecond.SetUint64(10000000000)

	args.Model.Count = 5
	args.Model.TpsScaled1000.Mean = 500
	args.Model.TpsScaled1000.SqSum = -100000 // overflow from on-chain computation
	args.Model.TtftMs.Mean = 200
	args.Model.TtftMs.SqSum = -50000

	args.ProviderModel.TpsScaled1000.Mean = 0
	args.ProviderModel.TtftMs.Mean = 0
	args.ProviderModel.TotalCount = 0
	args.ProviderModel.SuccessCount = 0

	score := sc.GetScore(args)

	require.False(t, math.IsNaN(score), "negative SqSum should not produce NaN")
	require.False(t, math.IsInf(score, 0), "negative SqSum should not produce Inf")
}
