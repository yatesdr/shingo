package engine

// logRelease writes a "release" entry to the engine's debug log
// (debuglog.Logger.Log: the ring buffer, and the stderr mirror and file where
// configured), so the subsystem tag is spelled once. It does nothing on an
// Engine built without a debug logger, as test fixtures are.
func (e *Engine) logRelease(format string, args ...any) {
	if e.debugLogger != nil {
		e.debugLogger.Log("release", format, args...)
	}
}
