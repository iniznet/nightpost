package ingest

import (
	"net/http"
	"strings"
)

// signalForPath maps a route to the six reported categories. A route that is
// none of them (the session beacon) reports "" and is not counted as a signal.
func signalForPath(path string) string {
	switch {
	case strings.Contains(path, "/profiler") || strings.HasSuffix(path, "/xhprof"):
		return SignalProfile
	case strings.HasSuffix(path, "/error") || strings.HasSuffix(path, "/sentry") ||
		strings.Contains(path, "/store") || strings.Contains(path, "/envelope"):
		return SignalError
	case strings.HasSuffix(path, "/profile") || strings.HasSuffix(path, "/traces"):
		return SignalProfile
	case strings.HasSuffix(path, "/query"):
		return SignalQuery
	case strings.HasSuffix(path, "/job"):
		return SignalJob
	case strings.HasSuffix(path, "/release"):
		return SignalRelease
	case strings.HasSuffix(path, "/logs") || strings.HasSuffix(path, "/log"):
		return SignalLog
	default:
		return ""
	}
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(code int) {
	s.code = code
	s.ResponseWriter.WriteHeader(code)
}

// Observe records one stored event and its signal. It sits INSIDE the gate and
// the shaper, so a refused request is never counted as accepted.
func Observe(project func(*http.Request) string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		next(rec, r)

		signal := signalForPath(r.URL.Path)
		if signal == "" {
			return
		}
		if rec.code < 400 {
			Metrics.Accepted(project(r), signal)
			return
		}
		// The gate, the CORS check and the shaper all answer BEFORE this
		// wrapper, so a refusal here is the handler rejecting the payload.
		Metrics.PayloadRejected(project(r))
	}
}
