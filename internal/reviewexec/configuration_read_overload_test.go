package reviewexec

// A saturated reader pool during the supervisor's configuration read must be
// retried, not surfaced as a fatal persistence failure (6 Dec 2026: that
// stopped the daemon and cancelled a running backup retention pass).
