package monitor

import (
	"fmt"
	"io"
	"net/http"
)

// Handler serves /healthz (the process is up), /readyz (the machine is
// registered) and /metrics (the counters, in the Prometheus text format).
func (e *Engine) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !e.Ready() {
			http.Error(w, "not registered yet", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		e.writeMetrics(w)
	})
	return mux
}

func (e *Engine) writeMetrics(w io.Writer) {
	m := &e.Metrics
	counter := func(name, help string, v int64) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, v)
	}
	gauge := func(name, help string, v any) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n%s %v\n", name, help, name, name, v)
	}
	counter("node_monitor_signals_total", "Raw signals emitted by detectors.", m.Signals.Load())
	counter("node_monitor_events_emitted_total", "Events produced after burst dedupe.", m.EventsEmitted.Load())
	counter("node_monitor_events_written_total", "Events written to the store.", m.EventsWritten.Load())
	counter("node_monitor_events_dropped_total", "Events dropped: invalid, or pushed out of a full queue.", m.EventsDropped.Load())
	counter("node_monitor_write_errors_total", "Failed event writes.", m.WriteErrors.Load())
	counter("node_monitor_registrations_total", "Successful machine registrations.", m.Registrations.Load())
	counter("node_monitor_register_errors_total", "Failed machine registrations.", m.RegisterErrors.Load())
	counter("node_monitor_heartbeats_total", "Successful heartbeats.", m.Heartbeats.Load())
	counter("node_monitor_heartbeat_errors_total", "Failed heartbeats.", m.HeartbeatErrors.Load())
	counter("node_monitor_detector_errors_total", "Detector failures.", m.DetectorErrors.Load())
	gauge("node_monitor_events_queued", "Events waiting to be written.", m.Queued.Load())
	gauge("node_monitor_last_heartbeat_timestamp_seconds", "Unix time of the last successful heartbeat, 0 if none.",
		fmt.Sprintf("%.3f", float64(m.LastHeartbeat.Load())/1e9))
	ready := 0
	if e.Ready() {
		ready = 1
	}
	gauge("node_monitor_ready", "1 once the machine is registered.", ready)
}
