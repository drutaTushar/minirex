// Command minirex is the Go build of minirex: the same commands as the Python one.
package main

import (
	"os"

	"github.com/drutaTushar/minirex/go/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
