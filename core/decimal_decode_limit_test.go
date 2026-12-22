package core

import (
	"math"

	"github.com/shopspring/decimal"
)

// Since decimal v1.5.0, NewFromString refuses exponents beyond
// decimal.MaxDecodeExponent (10,000 by default), so "1E999999999" no longer
// gets past parsing. The magnitude tests and fuzz targets in this package
// lift that limit: core cannot rely on it. A host may raise it, and
// decimal.New and decimal.NewFromBigInt never check it, so core's own bounds
// still have to refuse such a value without expanding it.
//
// init, not a per-test assignment: it is a package-level variable, and
// changing it while tests run in parallel would be a data race.
func init() { decimal.MaxDecodeExponent = math.MaxInt32 }
