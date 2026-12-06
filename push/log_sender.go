package push

import (
	"context"
	"log"
)

// LogSender is the dev default: it logs each would-be push and sends
// nothing. It's used whenever APNs credentials aren't configured, so the
// whole flow (registration → order event → "push") can be tested locally.
type LogSender struct {
	// Logf defaults to log.Printf; tests capture output through it.
	Logf func(format string, args ...any)
}

// Send logs the notification and always succeeds.
func (s LogSender) Send(_ context.Context, n Notification) error {
	logf := s.Logf
	if logf == nil {
		logf = log.Printf
	}
	logf("🔔 [push log-only] to %s… (%s) type=%s title=%q body=%q",
		tokenPrefix(n.Token), n.Environment, n.Payload.Type, n.Payload.APS.Alert.Title, n.Payload.APS.Alert.Body)
	return nil
}

// tokenPrefix shortens a token for logs (tokens are effectively addresses,
// so we don't print them in full).
func tokenPrefix(token string) string {
	if len(token) > 8 {
		return token[:8]
	}
	return token
}
