//go:build windows

package main

import (
	"context"
	"os"
	"os/signal"
)

func setupSignals() (context.Context, func()) {
	return signal.NotifyContext(context.Background(), os.Interrupt)
}

// Windows has no SIGHUP. Restart the service to apply configuration changes.
func setupReloadSignal() (<-chan os.Signal, func()) {
	return make(chan os.Signal), func() {}
}
