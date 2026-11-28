// Command fake-github serves fakegithub for the NixOS VM test.
package main

import (
	"flag"
	"log"
	"net/http"

	"github.com/langsjo/gh-gate/internal/fakegithub"
)

func main() {
	root := flag.String("root", "", "directory of bare repositories, <owner>/<name>.git")
	listen := flag.String("listen", "127.0.0.1:9000", "listen address")
	token := flag.String("token", "", "token the fake requires")
	flag.Parse()
	f := fakegithub.New(*root)
	f.Token = *token
	log.Fatal(http.ListenAndServe(*listen, f))
}
