package postgres_test

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"testing"
)

// maxParallelTests is how many tests of this package run at once unless
// -parallel says otherwise. go test's default, the CPU count, would only make
// more of them wait for one of the server-wide connection slots
// (internal/postgrestest), which other packages' tests need too.
const maxParallelTests = 4

// TestMain limits parallel tests. Which tests must not call t.Parallel():
// docs/TESTING.md, "Parallel tests".
func TestMain(m *testing.M) {
	flag.Parse()
	chosen := false
	flag.Visit(func(f *flag.Flag) { chosen = chosen || f.Name == "test.parallel" })
	if !chosen && runtime.GOMAXPROCS(0) > maxParallelTests {
		if err := flag.Set("test.parallel", fmt.Sprint(maxParallelTests)); err != nil {
			fmt.Fprintln(os.Stderr, "limit parallel tests:", err)
			os.Exit(2)
		}
	}
	os.Exit(m.Run())
}
