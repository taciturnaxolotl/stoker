package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"tangled.org/dunkirk.sh/stoker/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Execute(ctx)
	stop()
	os.Exit(code)
}
