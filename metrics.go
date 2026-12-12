package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Metrics are process-wide and label values are fixed enums. Query text, ids
// and tag values never become labels, so cardinality stays bounded.
var (
	opDurationBuckets = []float64{
		0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5,
	}
	phaseDurationBuckets = []float64{
		0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1,
	}
	digestDurationBuckets = []float64{
		0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5,
	}
	searchResultBuckets    = []float64{0, 1, 2, 3, 4, 5, 6, 8, 12, 20}
	searchCandidateBuckets = []float64{0, 6, 12, 24, 36, 60, 120}
)

const metricKeySep = "\x1f"

type histogram struct {
	mu      sync.Mutex
	buckets []float64
	counts  []uint64
	sum     float64
	count   uint64
}

func newHistogram(buckets []float64) *histogram {
	return &histogram{buckets: buckets, counts: make([]uint64, len(buckets))}
}

func (h *histogram) observeDuration(d time.Duration) {
	h.observeValue(d.Seconds())
}

func (h *histogram) observeValue(v float64) {
	h.mu.Lock()
	h.sum += v
	h.count++
	for i, bound := range h.buckets {
		if v <= bound {
			h.counts[i]++
			break
		}
	}
	h.mu.Unlock()
}

func (h *histogram) snapshot() ([]float64, []uint64, float64, uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	counts := make([]uint64, len(h.counts))
	copy(counts, h.counts)
	buckets := make([]float64, len(h.buckets))
	copy(buckets, h.buckets)
	return buckets, counts, h.sum, h.count
}

type counterVec struct {
	mu sync.Mutex
	m  map[string]uint64
}

func newCounterVec() *counterVec { return &counterVec{m: map[string]uint64{}} }

func (c *counterVec) add(key string, n uint64) {
	c.mu.Lock()
	c.m[key] += n
	c.mu.Unlock()
}

type counterSample struct {
	key   string
	value uint64
}

func (c *counterVec) snapshot() []counterSample {
	c.mu.Lock()
	out := make([]counterSample, 0, len(c.m))
	for k, v := range c.m {
		out = append(out, counterSample{key: k, value: v})
	}
	c.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out
}

type histogramVec struct {
	mu      sync.RWMutex
	buckets []float64
	m       map[string]*histogram
}

func newHistogramVec(buckets []float64) *histogramVec {
	return &histogramVec{buckets: buckets, m: map[string]*histogram{}}
}

func (v *histogramVec) observe(key string, d time.Duration) {
	v.mu.RLock()
	h := v.m[key]
	v.mu.RUnlock()
	if h == nil {
		v.mu.Lock()
		if h = v.m[key]; h == nil {
			h = newHistogram(v.buckets)
			v.m[key] = h
		}
		v.mu.Unlock()
	}
	h.observeDuration(d)
}

type histSample struct {
	key string
	h   *histogram
}

func (v *histogramVec) snapshot() []histSample {
	v.mu.RLock()
	out := make([]histSample, 0, len(v.m))
	for k, h := range v.m {
		out = append(out, histSample{key: k, h: h})
	}
	v.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out
}

type metricsRegistry struct {
	opDur        *histogramVec
	opTotal      *counterVec
	phaseDur     *histogramVec
	digestDur    *histogramVec
	digestTotal  *counterVec
	httpDur      *histogramVec
	httpTotal    *counterVec
	httpInFlight atomic.Int64

	via         *counterVec
	saveOutcome *counterVec

	searchResults    *histogram
	searchCandidates *histogram
	searchTruncated  atomic.Uint64
	searchZero       atomic.Uint64

	start time.Time
}

var metrics = newMetrics()

func newMetrics() *metricsRegistry {
	return &metricsRegistry{
		opDur:            newHistogramVec(opDurationBuckets),
		opTotal:          newCounterVec(),
		phaseDur:         newHistogramVec(phaseDurationBuckets),
		digestDur:        newHistogramVec(digestDurationBuckets),
		digestTotal:      newCounterVec(),
		httpDur:          newHistogramVec(opDurationBuckets),
		httpTotal:        newCounterVec(),
		via:              newCounterVec(),
		saveOutcome:      newCounterVec(),
		searchResults:    newHistogram(searchResultBuckets),
		searchCandidates: newHistogram(searchCandidateBuckets),
		start:            time.Now(),
	}
}

func metricKey(parts ...string) string {
	return strings.Join(parts, metricKeySep)
}

func splitMetricKey(key string) []string {
	return strings.Split(key, metricKeySep)
}

// observeOp records an operation latency and count. scope is a fixed enum such
// as search, profile, tags or ids; outcome is ok, error or duplicate.
func (m *metricsRegistry) observeOp(op, scope, outcome string, d time.Duration) {
	key := metricKey(op, scope, outcome)
	m.opDur.observe(key, d)
	m.opTotal.add(key, 1)
}

func (m *metricsRegistry) observePhase(phase string, d time.Duration) {
	m.phaseDur.observe(phase, d)
}

func (m *metricsRegistry) observeDigest(d time.Duration, result string) {
	if result == "miss" {
		m.digestDur.observe("digest", d)
	}
	m.digestTotal.add(result, 1)
}

func (m *metricsRegistry) observeHTTP(method, route, class string, d time.Duration) {
	key := metricKey(method, route, class)
	m.httpDur.observe(key, d)
	m.httpTotal.add(key, 1)
}

func (m *metricsRegistry) incVia(via string) {
	if via != "" {
		m.via.add(via, 1)
	}
}

func (m *metricsRegistry) incSaveOutcome(outcome string) {
	m.saveOutcome.add(outcome, 1)
}

func (m *metricsRegistry) observeSearch(candidates, returned int, truncated, zero bool) {
	m.searchCandidates.observeValue(float64(candidates))
	m.searchResults.observeValue(float64(returned))
	if truncated {
		m.searchTruncated.Add(1)
	}
	if zero {
		m.searchZero.Add(1)
	}
}

func labelPairs(parts []string) []string {
	if len(parts) == 0 || len(parts)%2 != 0 {
		return nil
	}
	out := make([]string, 0, len(parts))
	for i := 0; i < len(parts); i += 2 {
		out = append(out, parts[i]+`="`+escapeLabel(parts[i+1])+`"`)
	}
	return out
}

func escapeLabel(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return s
}

func withLabel(pairs []string, name, value string) []string {
	out := make([]string, len(pairs), len(pairs)+1)
	copy(out, pairs)
	return append(out, name+`="`+escapeLabel(value)+`"`)
}

func labelText(pairs []string) string {
	if len(pairs) == 0 {
		return ""
	}
	return "{" + strings.Join(pairs, ",") + "}"
}

func formatBucket(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func writeHistogram(w *strings.Builder, name string, keys []string, h *histogram) {
	buckets, counts, sum, count := h.snapshot()
	var cumulative uint64
	for i, bound := range buckets {
		cumulative += counts[i]
		fmt.Fprintf(w, "%s_bucket%s %d\n", name, labelText(withLabel(labelPairs(keys), "le", formatBucket(bound))), cumulative)
	}
	fmt.Fprintf(w, "%s_bucket%s %d\n", name, labelText(withLabel(labelPairs(keys), "le", "+Inf")), count)
	fmt.Fprintf(w, "%s_sum%s %s\n", name, labelText(labelPairs(keys)), strconv.FormatFloat(sum, 'g', -1, 64))
	fmt.Fprintf(w, "%s_count%s %d\n", name, labelText(labelPairs(keys)), count)
}

func writeCounter(w *strings.Builder, name string, pairs []string, value uint64) {
	fmt.Fprintf(w, "%s%s %d\n", name, labelText(labelPairs(pairs)), value)
}

func opLabels(key string) []string {
	p := splitMetricKey(key)
	if len(p) != 3 {
		return nil
	}
	return []string{"op", p[0], "scope", p[1], "outcome", p[2]}
}

func httpLabels(key string) []string {
	p := splitMetricKey(key)
	if len(p) != 3 {
		return nil
	}
	return []string{"method", p[0], "route", p[1], "status", p[2]}
}

func (m *metricsRegistry) render(w *strings.Builder) {
	if samples := m.opDur.snapshot(); len(samples) > 0 {
		fmt.Fprintf(w, "# HELP memvault_operation_duration_seconds Duration of memory operations in seconds\n")
		fmt.Fprintf(w, "# TYPE memvault_operation_duration_seconds histogram\n")
		for _, s := range samples {
			writeHistogram(w, "memvault_operation_duration_seconds", opLabels(s.key), s.h)
		}
	}
	if samples := m.opTotal.snapshot(); len(samples) > 0 {
		fmt.Fprintf(w, "# HELP memvault_operation_total Total number of memory operations\n")
		fmt.Fprintf(w, "# TYPE memvault_operation_total counter\n")
		for _, s := range samples {
			writeCounter(w, "memvault_operation_total", opLabels(s.key), s.value)
		}
	}
	if samples := m.phaseDur.snapshot(); len(samples) > 0 {
		fmt.Fprintf(w, "# HELP memvault_phase_duration_seconds Duration of internal recall phases\n")
		fmt.Fprintf(w, "# TYPE memvault_phase_duration_seconds histogram\n")
		for _, s := range samples {
			writeHistogram(w, "memvault_phase_duration_seconds", []string{"phase", s.key}, s.h)
		}
	}
	if samples := m.digestDur.snapshot(); len(samples) > 0 {
		fmt.Fprintf(w, "# HELP memvault_digest_duration_seconds Time to rebuild a tenant tag digest\n")
		fmt.Fprintf(w, "# TYPE memvault_digest_duration_seconds histogram\n")
		for _, s := range samples {
			writeHistogram(w, "memvault_digest_duration_seconds", nil, s.h)
		}
	}
	if samples := m.digestTotal.snapshot(); len(samples) > 0 {
		fmt.Fprintf(w, "# HELP memvault_digest_cache_total Tag digest cache lookups by result\n")
		fmt.Fprintf(w, "# TYPE memvault_digest_cache_total counter\n")
		for _, s := range samples {
			writeCounter(w, "memvault_digest_cache_total", []string{"result", s.key}, s.value)
		}
	}
	if samples := m.httpDur.snapshot(); len(samples) > 0 {
		fmt.Fprintf(w, "# HELP memvault_http_request_duration_seconds Duration of HTTP requests in seconds\n")
		fmt.Fprintf(w, "# TYPE memvault_http_request_duration_seconds histogram\n")
		for _, s := range samples {
			writeHistogram(w, "memvault_http_request_duration_seconds", httpLabels(s.key), s.h)
		}
	}
	if samples := m.httpTotal.snapshot(); len(samples) > 0 {
		fmt.Fprintf(w, "# HELP memvault_http_requests_total Total HTTP requests by route and status class\n")
		fmt.Fprintf(w, "# TYPE memvault_http_requests_total counter\n")
		for _, s := range samples {
			writeCounter(w, "memvault_http_requests_total", httpLabels(s.key), s.value)
		}
	}
	if samples := m.via.snapshot(); len(samples) > 0 {
		fmt.Fprintf(w, "# HELP memvault_search_via_total Recall hits by why they matched\n")
		fmt.Fprintf(w, "# TYPE memvault_search_via_total counter\n")
		for _, s := range samples {
			writeCounter(w, "memvault_search_via_total", []string{"via", s.key}, s.value)
		}
	}
	if samples := m.saveOutcome.snapshot(); len(samples) > 0 {
		fmt.Fprintf(w, "# HELP memvault_save_outcome_total Save outcomes by result\n")
		fmt.Fprintf(w, "# TYPE memvault_save_outcome_total counter\n")
		for _, s := range samples {
			writeCounter(w, "memvault_save_outcome_total", []string{"outcome", s.key}, s.value)
		}
	}

	fmt.Fprintf(w, "# HELP memvault_http_in_flight HTTP requests currently being processed\n")
	fmt.Fprintf(w, "# TYPE memvault_http_in_flight gauge\nmemvault_http_in_flight %d\n", m.httpInFlight.Load())

	writeCountHistogram(w, "memvault_search_results", "Recall hits returned per request", m.searchResults)
	writeCountHistogram(w, "memvault_search_candidates", "Recall candidates before the page budget", m.searchCandidates)

	fmt.Fprintf(w, "# HELP memvault_search_truncated_total Recall pages cut by the response budget\n")
	fmt.Fprintf(w, "# TYPE memvault_search_truncated_total counter\nmemvault_search_truncated_total %d\n", m.searchTruncated.Load())
	fmt.Fprintf(w, "# HELP memvault_search_zero_total Recall requests that returned no hits\n")
	fmt.Fprintf(w, "# TYPE memvault_search_zero_total counter\nmemvault_search_zero_total %d\n", m.searchZero.Load())
}

func writeCountHistogram(w *strings.Builder, name, help string, h *histogram) {
	buckets, counts, sum, count := h.snapshot()
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	var cumulative uint64
	for i, bound := range buckets {
		cumulative += counts[i]
		fmt.Fprintf(w, "%s_bucket{le=\"%s\"} %d\n", name, formatBucket(bound), cumulative)
	}
	fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n", name, count)
	fmt.Fprintf(w, "%s_sum %s\n", name, strconv.FormatFloat(sum, 'g', -1, 64))
	fmt.Fprintf(w, "%s_count %d\n", name, count)
}
