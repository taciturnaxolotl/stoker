package main

import (
	"os"

	"tangled.org/dunkirk.sh/stoker/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
