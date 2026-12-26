// Command pgtestclean removes what ledger integration-test runs left on the
// test PostgreSQL server (DATABASE_URL, or pgtestenv.DefaultDatabaseURL):
// leftover test databases and test roles, and the shared ledger_owner /
// ledger_app / ledger_ro roles once nothing on the cluster depends on them.
// While any ledger test process holds the run lock it removes only what
// exited test processes left, and it never touches another project's
// databases or roles; see pgtestenv.Clean. Either way its last line counts
// the test databases and roles still on the server. `make test` runs it
// after `go test`.
//
// With -list it changes nothing and prints each ledger test database and
// test role on the server, with whether the test process that created it is
// still alive.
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
	list := flag.Bool("list", false, "only list leftover ledger test databases and roles; drop nothing")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if *list {
		objs, err := pgtestenv.List(ctx, pgtestenv.BaseURL())
		if err != nil {
			fmt.Fprintln(os.Stderr, "pgtestclean:", err)
			os.Exit(1)
		}
		for _, o := range objs {
			fmt.Printf("%s\t%s\t%s\n", o.Kind, o.Name, o.Owner)
		}
		fmt.Printf("pgtestclean: %d ledger test object(s) on the server\n", len(objs))
		return
	}
	if err := pgtestenv.Clean(ctx, pgtestenv.BaseURL(), os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "pgtestclean:", err)
		os.Exit(1)
	}
}
