package orchestrator

// RequestIDFromContext lets the external tests (package orchestrator_test,
// which may import packages that import this one) read a call's request id.
var RequestIDFromContext = requestIDFromContext
