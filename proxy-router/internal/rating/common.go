package rating

import (
	"math"
	"math/big"

	s "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/contracts/bindings/sessionrouter"
)

// ratioScore calculates the ratio of two numbers
func ratioScore(num, denom uint32) float64 {
	if denom == 0 {
		return 0
	}
	return float64(num) / float64(denom)
}

// normZIndex normalizes the value using z-index
func normZIndex(pmMean int64, mSD s.LibSDSD, obsNum int64) float64 {
	sd := getSD(mSD, obsNum)
	if sd == 0 {
		return 0
	}
	// TODO: consider variance(SD) of provider model stats
	return float64(pmMean-mSD.Mean) / sd
}

// normRange normalizes the incoming data within the range [-normRange, normRange]
// cutting off the values outside the range, and then shifts and scales to the range [0, 1]
func normRange(input float64, normRange float64) float64 {
	return cutRange01((input + normRange) / (2.0 * normRange))
}

// getSD calculates the standard deviation from the standard deviation struct
func getSD(sd s.LibSDSD, obsNum int64) float64 {
	return math.Sqrt(getVariance(sd, obsNum))
}

// getVariance calculates the variance from the standard deviation struct
func getVariance(sd s.LibSDSD, obsNum int64) float64 {
	if obsNum <= 1 {
		return 0
	}
	v := float64(sd.SqSum) / float64(obsNum-1)
	if v < 0 {
		// SqSum should never be negative (sum of squares), but can happen
		// due to integer overflow in on-chain computation or ABI truncation
		return 0
	}
	return v
}

// cutRange01 cuts the value to the range [0, 1]
func cutRange01(val float64) float64 {
	if val > 1 {
		return 1
	}
	if val < 0 {
		return 0
	}
	return val
}

// normMinMax normalizes the value within the range [min, max] to the range [0, 1]
func normMinMax(val, min, max int64) float64 {
	if max == min {
		return 0
	}
	if val < min {
		return 0
	}
	if val > max {
		return 1
	}
	return float64(val-min) / float64(max-min)
}

// normMinMaxBig normalizes the value within the range [min, max] to the range [0, 1] without converting to int64
func normMinMaxBig(val, min, max *big.Int) float64 {
	if max.Cmp(min) == 0 {
		return 0
	}
	if val.Cmp(min) < 0 {
		return 0
	}
	if val.Cmp(max) > 0 {
		return 1
	}
	num := new(big.Float).SetInt(new(big.Int).Sub(val, min))
	den := new(big.Float).SetInt(new(big.Int).Sub(max, min))
	ratio, _ := new(big.Float).Quo(num, den).Float64()
	return ratio
}
