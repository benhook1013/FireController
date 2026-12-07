package mcpadapter

import (
	"crypto/x509"
	"time"
)

// UseTestEventCallbacks lets remote MCP events reach a loopback TLS receiver
// with short burst timing.
func UseTestEventCallbacks(roots *x509.CertPool) {
	allowPrivateEventCallbacks, eventCallbackRoots = true, roots
	eventSettle, eventSettleCap, eventMinInterval = 100*time.Millisecond, 300*time.Millisecond, 0
}
