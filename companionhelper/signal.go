package companionhelper

import (
	"context"
	"os/signal"
	"syscall"
)

// signalContext ends on SIGTERM or SIGINT: what Docker sends when the runner
// removes the companion, and what a terminal sends.
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
}
