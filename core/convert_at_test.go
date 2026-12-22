package core

import (
	"fmt"
	"math/big"
	"math/rand/v2"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var allRoundingModes = []RoundingMode{RoundHalfUp, RoundHalfEven, RoundDown, RoundUp}

// TestConvertAt_TwoHops: the result of one conversion can be converted again.
func TestConvertAt_TwoHops(t *testing.T) {
	for _, mode := range allRoundingModes {
		first, err := ConvertAt(decimal.NewFromInt(5), decimal.NewFromInt(2), 18, mode)
		require.NoError(t, err)
		// 19 fractional digits, one more than a currency can have.
		second, err := ConvertAt(first, decimal.RequireFromString("0.0012345678901234567"), 18, mode)
		require.NoErrorf(t, err, "mode %v", mode)
		assert.Equalf(t, "0.012345678901234567", second.String(), "mode %v", mode)
		third, err := ConvertAt(second, decimal.RequireFromString("1000.000000000000000000"), 18, mode)
		require.NoErrorf(t, err, "mode %v", mode)
		assert.Equalf(t, "12.345678901234567", third.String(), "mode %v", mode)
	}
}

func TestConvertAt_StillRejectsWhatIsOutOfRange(t *testing.T) {
	cases := map[string][2]string{
		"37 significant fractional digits":      {"0.000000000000000001", "0.0000000000000000001"},
		"13 integer digits":                     {"1000000", "1000000"},
		"13 integer digits, trailing zeros":     {"1000000.000", "1000000.000"},
		"amount written with 37 zeros":          {"1.0000000000000000000000000000000000000", "1"},
		"rate written with 37 zeros":            {"1", "1.0000000000000000000000000000000000000"},
		"zero written with 37 zeros":            {"0.0000000000000000000000000000000000000", "1"},
		"amount of 13 digits, small rate":       {"1000000000000", "0.001"},
		"rate of 13 digits, zero amount":        {"0", "1000000000000"},
		"amount beyond range, in exponent form": {"1E13", "1"},
	}
	for name, tc := range cases {
		for _, mode := range allRoundingModes {
			_, err := ConvertAt(decimal.RequireFromString(tc[0]), decimal.RequireFromString(tc[1]), 18, mode)
			require.ErrorIsf(t, err, ErrInvalidInput, "%s, mode %v", name, mode)
		}
	}
}

// TestConvertAt_NormalizingChangesNoResult compares ConvertAt with the same
// computation on the operands as given. Whatever that accepts must come out
// identical down to coefficient and exponent; what only ConvertAt accepts must
// be the exact product, rounded.
func TestConvertAt_NormalizingChangesNoResult(t *testing.T) {
	asGiven := func(amount, rate decimal.Decimal, exponent int32, mode RoundingMode) (decimal.Decimal, error) {
		if err := validateAmountIsRescalable("reference", "amount", amount); err != nil {
			return decimal.Decimal{}, err
		}
		if err := validateAmountIsRescalable("reference", "rate", rate); err != nil {
			return decimal.Decimal{}, err
		}
		return Round(amount.Mul(rate), exponent, mode)
	}
	var same, rejected, onlyNormalized int
	check := func(amount, rate decimal.Decimal, exponent int32) {
		for _, mode := range allRoundingModes {
			got, gotErr := ConvertAt(amount, rate, exponent, mode)
			want, wantErr := asGiven(amount, rate, exponent, mode)
			input := fmt.Sprintf("%sE%d * %sE%d to %d places, mode %v",
				amount.Coefficient(), amount.Exponent(), rate.Coefficient(), rate.Exponent(), exponent, mode)
			switch {
			case wantErr == nil:
				same++
				require.NoError(t, gotErr, input)
				require.Equal(t, want.Exponent(), got.Exponent(), input)
				require.Zero(t, want.Coefficient().Cmp(got.Coefficient()), input)
			case gotErr == nil:
				onlyNormalized++
				require.True(t, roundChecked(amount.Mul(rate), exponent, mode).Equal(got), input)
			default:
				rejected++
				require.ErrorIs(t, gotErr, ErrInvalidInput, input)
			}
		}
	}

	exponents := []int32{-3, 0, 2, 6, 18, 36}
	var edges []decimal.Decimal
	for _, s := range []string{
		"0", "0.00", "0.000000000000000000", "1", "10", "100.00", "5", "0.5", "0.50", "0.05", "0.005", "0.015", "2.5", "25",
		"0.000000000000000001", "0.000000000000000010", "999999999999", "999999999999.999999999999999999",
		"100000000000", "100000000000.000000000000000000", "1E11", "1E12", "1000000000000",
		"0.000000000000000000000000000000000001", "1.000000000000000000000000000000000000",
	} {
		d := decimal.RequireFromString(s)
		edges = append(edges, d, d.Neg())
	}
	for _, amount := range edges {
		for _, rate := range edges {
			for _, exponent := range exponents {
				check(amount, rate, exponent)
			}
		}
	}

	rng := rand.New(rand.NewPCG(20261222, 1)) //nolint:gosec // reproducible test input
	random := func() decimal.Decimal {
		coefficient := new(big.Int).SetUint64(rng.Uint64() >> rng.IntN(64))
		zeros := new(big.Int).Exp(big.NewInt(10), big.NewInt(rng.Int64N(20)), nil)
		coefficient.Mul(coefficient, zeros)
		if rng.IntN(2) == 0 {
			coefficient.Neg(coefficient)
		}
		return decimal.NewFromBigInt(coefficient, -rng.Int32N(38))
	}
	for range 50_000 {
		check(random(), random(), exponents[rng.IntN(len(exponents))])
	}
	t.Logf("identical: %d, accepted only when normalized: %d, rejected by both: %d", same, onlyNormalized, rejected)
	require.Greater(t, same, 50_000)
	require.Greater(t, onlyNormalized, 1_000)
	require.Greater(t, rejected, 1_000)
}
