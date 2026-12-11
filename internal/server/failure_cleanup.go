package server

// discardableFailure reports whether a failed request's newly created upstream
// conversation holds only an error or discarded answer and can be deleted.
func discardableFailure(errCode string) bool {
	switch errCode {
	case "upstream_error_reply",
		"model_substitution",
		"upstream_stalled",
		"upstream_timeout",
		"upstream_transient",
		"upstream_degraded",
		"empty_upstream_response",
		"incomplete_upstream_response":
		return true
	}
	return false
}
