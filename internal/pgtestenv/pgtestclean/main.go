// Command pgtestclean removes what ledger integration-test runs left on the
// test PostgreSQL server (DATABASE_URL, or pgtestenv.DefaultDatabaseURL):
// leftover test databases and test roles, and the shared ledger_owner /
// ledger_app / ledger_ro roles once nothing on the cluster depends on them.
// It does nothing while any ledger test process holds the run lock, and never
// touches another project's databases or roles; see pgtestenv.Clean. `make
// test` runs it after `go test`; it then keeps recent reusable databases for
// the next run. With -all (`make test-clean-db`) those go too.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/azex-ai/ledger/internal/pgtestenv"
)

func main() {
	all := flag.Bool("all", false, "also drop reusable databases and templates that are still fresh")
	flag.Parse()
	// Every DROP DATABASE waits for a checkpoint, minutes on a busy server.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := pgtestenv.Clean(ctx, pgtestenv.BaseURL(), *all, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "pgtestclean:", err)
		os.Exit(1)
	}
}
