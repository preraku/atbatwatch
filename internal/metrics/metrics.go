package metrics

import (
	"log"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	// RedisStreamLength tracks current length of Redis streams.
	RedisStreamLength = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "redis_stream_length",
		Help: "Current length of Redis streams.",
	}, []string{"stream"})

	// RedisStreamPending tracks current pending entry count in Redis consumer groups.
	RedisStreamPending = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "redis_stream_pending",
		Help: "Current pending entry count in Redis consumer groups.",
	}, []string{"stream", "group"})
)

// StartServer starts the /metrics HTTP server on :9000 in a background goroutine.
// Call once from each service's main before entering its run loop.
func StartServer() {
	go func() {
		mux := http.NewServeMux()
		mux.Handle("/metrics", promhttp.Handler())
		log.Printf("Metrics server listening on :9000")
		if err := http.ListenAndServe(":9000", mux); err != nil {
			log.Printf("metrics server: %v", err)
		}
	}()
}
