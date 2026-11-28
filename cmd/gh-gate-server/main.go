// Command gh-gate-server runs the gh-gate approval service.
package main

import (
	"os"

	"github.com/langsjo/gh-gate/internal/server"
)

func main() {
	os.Exit(server.Main(os.Args, os.Stdin, os.Stdout, os.Stderr))
}
