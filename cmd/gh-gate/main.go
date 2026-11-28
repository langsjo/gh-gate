// Command gh-gate submits GitHub actions to a gh-gate server for approval.
package main

import (
	"os"

	"github.com/langsjo/gh-gate/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
