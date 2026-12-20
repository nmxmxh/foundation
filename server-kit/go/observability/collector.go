package observability

import (
	"maps"
	"sync"
	"time"
)

// Collector captures low-cost runtime metrics for HTTP, dispatch, and worker paths.
type Collector struct {
	mu sync.RWMutex

	httpRequests          map[httpRequestKey]int64
	dispatchCount         map[opStateKey]int64
	dispatchDurationMicro map[opStateKey]int64
	redisCount            map[opStateKey]int64
	redisDurationMicro    map[opStateKey]int64
	databaseCount         map[opStateKey]int64
	databaseDurationMicro map[opStateKey]int64
	databasePool          map[string]DatabasePoolPressure
	workerCount           map[tripleKey]int64
	workerQueueDepth      map[string]int64
	concurrencyCount      map[tripleKey]int64
	concurrencyGauge      map[opStateKey]int64
	concurrencyDuration   map[tripleKey]int64
	concurrencySamples    map[tripleKey]int64
	traceEvents           map[string]*traceBuffer
	traceOrder            []string
	maxTraceCorrelations  int
	maxTraceEvents        int
}

// httpRequestKey keys HTTP request counters without hot-path string formatting.
type httpRequestKey struct {
	method string
	path   string
	status int
}

func (k httpRequestKey) String() string {
	return k.method + " " + k.path + " " + itoa(k.status)
}

// opStateKey keys per-operation counters without allocating an
// "operation|state" string on every recorded call. Both components are
// bounded vocabularies; the string form is built only in Snapshot (cold path).
type opStateKey struct {
	operation string
	state     string
}

func (k opStateKey) String() string {
	return k.operation + "|" + k.state
}

// tripleKey keys three-part bounded counters without hot-path string allocation.
type tripleKey struct {
	first  string
	second string
	third  string
}

func (k tripleKey) String() string {
	return k.first + "|" + k.second + "|" + k.third
}

type traceBuffer struct {
	events []TraceEvent
	start  int
	count  int
}

// TraceEvent is one recorded stage of a request, keyed by correlation ID.
type TraceEvent struct {
	CorrelationID string            `json:"correlation_id"`
	Stage         string            `json:"stage"`
	EventType     string            `json:"event_type,omitempty"`
	State         string            `json:"state,omitempty"`
	Detail        string            `json:"detail,omitempty"`
	Fields        map[string]string `json:"fields,omitempty"`
	Timestamp     time.Time         `json:"timestamp"`
}

// DatabasePoolPressure is the last recorded state of one connection pool.
type DatabasePoolPressure struct {
	ActiveConns          int32 `json:"active_conns"`
	IdleConns            int32 `json:"idle_conns"`
	TotalConns           int32 `json:"total_conns"`
	MaxConns             int32 `json:"max_conns"`
	AcquireCount         int64 `json:"acquire_count"`
	AcquireDurationMicro int64 `json:"acquire_duration_micro"`
}

// Snapshot is a copy of every counter at one time, for the snapshot endpoint.
type Snapshot struct {
	Timestamp   string              `json:"timestamp"`
	HTTP        HTTPMetrics         `json:"http"`
	Dispatch    DurationMetrics     `json:"dispatch"`
	Redis       DurationMetrics     `json:"redis"`
	Database    DatabaseMetrics     `json:"database"`
	Worker      WorkerMetrics       `json:"worker"`
	Concurrency ConcurrencyMetrics  `json:"concurrency"`
	Traces      TraceMetricsSummary `json:"traces"`
}

// HTTPMetrics counts HTTP requests by method, path, and status.
type HTTPMetrics struct {
	RequestCount map[string]int64 `json:"request_count"`
}

// DurationMetrics counts operations and their mean duration by operation and state.
type DurationMetrics struct {
	Count            map[string]int64 `json:"count"`
	AvgDurationMicro map[string]int64 `json:"avg_duration_micro"`
}

// DatabaseMetrics counts database operations, their mean duration, and pool pressure.
type DatabaseMetrics struct {
	Count            map[string]int64                `json:"count"`
	AvgDurationMicro map[string]int64                `json:"avg_duration_micro"`
	Pool             map[string]DatabasePoolPressure `json:"pool"`
}

// WorkerMetrics counts worker jobs by kind, queue, and state, and the last queue depths.
type WorkerMetrics struct {
	Count      map[string]int64 `json:"count"`
	QueueDepth map[string]int64 `json:"queue_depth"`
}

// ConcurrencyMetrics counts concurrency events, gauges, and mean durations by component.
type ConcurrencyMetrics struct {
	Count            map[string]int64 `json:"count"`
	Gauge            map[string]int64 `json:"gauge"`
	AvgDurationMicro map[string]int64 `json:"avg_duration_micro"`
}

// TraceMetricsSummary gives the size of the trace store.
type TraceMetricsSummary struct {
	CorrelationCount int `json:"correlation_count"`
	EventCount       int `json:"event_count"`
}

// NewCollector returns an empty collector. Most code uses Default.
func NewCollector() *Collector {
	return &Collector{
		httpRequests:          map[httpRequestKey]int64{},
		dispatchCount:         map[opStateKey]int64{},
		dispatchDurationMicro: map[opStateKey]int64{},
		redisCount:            map[opStateKey]int64{},
		redisDurationMicro:    map[opStateKey]int64{},
		databaseCount:         map[opStateKey]int64{},
		databaseDurationMicro: map[opStateKey]int64{},
		databasePool:          map[string]DatabasePoolPressure{},
		workerCount:           map[tripleKey]int64{},
		workerQueueDepth:      map[string]int64{},
		concurrencyCount:      map[tripleKey]int64{},
		concurrencyGauge:      map[opStateKey]int64{},
		concurrencyDuration:   map[tripleKey]int64{},
		concurrencySamples:    map[tripleKey]int64{},
		traceEvents:           map[string]*traceBuffer{},
		traceOrder:            []string{},
		maxTraceCorrelations:  1024,
		maxTraceEvents:        256,
	}
}

var defaultCollector = NewCollector()

// Default returns the process collector that the foundation middleware and workers record to.
func Default() *Collector {
	return defaultCollector
}

// RecordHTTPRequest counts one request. A nil collector does nothing, as do all Record methods.
func (c *Collector) RecordHTTPRequest(method, path string, status int) {
	if c == nil {
		return
	}
	key := httpRequestKey{method: method, path: path, status: status}
	c.mu.Lock()
	c.httpRequests[key]++
	c.mu.Unlock()
}

// RecordDispatch counts one event dispatch and its duration.
func (c *Collector) RecordDispatch(eventType, state string, duration time.Duration) {
	if c == nil {
		return
	}
	if eventType == "" {
		eventType = "unknown"
	}
	if state == "" {
		state = "unknown"
	}
	key := opStateKey{operation: eventType, state: state}
	c.mu.Lock()
	c.dispatchCount[key]++
	c.dispatchDurationMicro[key] += duration.Microseconds()
	c.mu.Unlock()
}

// RecordRedisOperation counts one Redis operation and its duration.
func (c *Collector) RecordRedisOperation(operation, state string, duration time.Duration) {
	if c == nil {
		return
	}
	if operation == "" {
		operation = "unknown"
	}
	if state == "" {
		state = "unknown"
	}
	key := opStateKey{operation: operation, state: state}
	c.mu.Lock()
	c.redisCount[key]++
	c.redisDurationMicro[key] += duration.Microseconds()
	c.mu.Unlock()
}

// RecordDatabaseOperation counts one database operation and its duration.
func (c *Collector) RecordDatabaseOperation(operation, state string, duration time.Duration) {
	if c == nil {
		return
	}
	if operation == "" {
		operation = "unknown"
	}
	if state == "" {
		state = "unknown"
	}
	key := opStateKey{operation: operation, state: state}
	c.mu.Lock()
	c.databaseCount[key]++
	c.databaseDurationMicro[key] += duration.Microseconds()
	c.mu.Unlock()
}

// RecordDatabasePool stores the current state of the named pool. It replaces the previous state.
func (c *Collector) RecordDatabasePool(name string, active, idle, total, max int32, acquireCount int64, acquireDuration time.Duration) {
	if c == nil {
		return
	}
	if name == "" {
		name = "default"
	}
	c.mu.Lock()
	c.databasePool[name] = DatabasePoolPressure{
		ActiveConns:          active,
		IdleConns:            idle,
		TotalConns:           total,
		MaxConns:             max,
		AcquireCount:         acquireCount,
		AcquireDurationMicro: acquireDuration.Microseconds(),
	}
	c.mu.Unlock()
}

// RecordWorker counts one worker job state change.
func (c *Collector) RecordWorker(kind, queue, state string) {
	if c == nil {
		return
	}
	if kind == "" {
		kind = "unknown"
	}
	if queue == "" {
		queue = "default"
	}
	if state == "" {
		state = "unknown"
	}
	key := tripleKey{first: kind, second: queue, third: state}
	c.mu.Lock()
	c.workerCount[key]++
	c.mu.Unlock()
}

// RecordQueueDepth stores the current depth of queue.
func (c *Collector) RecordQueueDepth(queue string, depth int) {
	if c == nil {
		return
	}
	if queue == "" {
		queue = "default"
	}
	if depth < 0 {
		depth = 0
	}
	c.mu.Lock()
	c.workerQueueDepth[queue] = int64(depth)
	c.mu.Unlock()
}

// RecordConcurrency counts one event of a concurrency primitive, for example a semaphore wait.
func (c *Collector) RecordConcurrency(component, primitive, state string) {
	if c == nil {
		return
	}
	if component == "" {
		component = "unknown"
	}
	if primitive == "" {
		primitive = "unknown"
	}
	if state == "" {
		state = "unknown"
	}
	key := tripleKey{first: component, second: primitive, third: state}
	c.mu.Lock()
	c.concurrencyCount[key]++
	c.mu.Unlock()
}

// RecordConcurrencyGauge stores the current value of a named gauge.
func (c *Collector) RecordConcurrencyGauge(component, name string, value int64) {
	if c == nil {
		return
	}
	if component == "" {
		component = "unknown"
	}
	if name == "" {
		name = "unknown"
	}
	if value < 0 {
		value = 0
	}
	key := opStateKey{operation: component, state: name}
	c.mu.Lock()
	c.concurrencyGauge[key] = value
	c.mu.Unlock()
}

// RecordConcurrencyDuration counts one concurrency operation and its duration.
func (c *Collector) RecordConcurrencyDuration(component, operation, state string, duration time.Duration) {
	if c == nil {
		return
	}
	if component == "" {
		component = "unknown"
	}
	if operation == "" {
		operation = "unknown"
	}
	if state == "" {
		state = "unknown"
	}
	key := tripleKey{first: component, second: operation, third: state}
	c.mu.Lock()
	c.concurrencySamples[key]++
	c.concurrencyDuration[key] += duration.Microseconds()
	c.mu.Unlock()
}

// RecordTrace adds one stage to the trace of correlationID. Each trace is a ring buffer:
// the oldest events go first. When there are too many traces, the oldest trace goes.
func (c *Collector) RecordTrace(correlationID, stage, eventType, state, detail string, fields map[string]string) {
	if c == nil {
		return
	}
	if correlationID == "" {
		return
	}
	if stage == "" {
		stage = "unknown"
	}
	event := TraceEvent{
		CorrelationID: correlationID,
		Stage:         stage,
		EventType:     eventType,
		State:         state,
		Detail:        detail,
		Fields:        cloneStringMap(fields),
		Timestamp:     time.Now().UTC(),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	buf, exists := c.traceEvents[correlationID]
	if !exists {
		size := c.maxTraceEvents
		if size <= 0 {
			return
		}
		buf = &traceBuffer{events: make([]TraceEvent, size)}
		c.traceEvents[correlationID] = buf
		c.traceOrder = append(c.traceOrder, correlationID)
		c.evictTraceCorrelationsLocked()
	}
	if len(buf.events) == 0 {
		return
	}
	if buf.count < len(buf.events) {
		index := (buf.start + buf.count) % len(buf.events)
		buf.events[index] = event
		buf.count++
		return
	}
	buf.events[buf.start] = event
	buf.start = (buf.start + 1) % len(buf.events)
}

// Trace returns the newest limit events of correlationID, oldest first. A limit of zero or less returns all.
func (c *Collector) Trace(correlationID string, limit int) []TraceEvent {
	if c == nil || correlationID == "" {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	buf := c.traceEvents[correlationID]
	if buf == nil || buf.count == 0 || len(buf.events) == 0 {
		return nil
	}
	if limit <= 0 || limit > buf.count {
		limit = buf.count
	}
	out := make([]TraceEvent, limit)
	start := (buf.start + buf.count - limit) % len(buf.events)
	for i := 0; i < limit; i++ {
		out[i] = cloneTraceEvent(buf.events[(start+i)%len(buf.events)])
	}
	return out
}

// Snapshot returns a copy of every counter.
func (c *Collector) Snapshot() Snapshot {
	if c == nil {
		return Snapshot{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()

	http := stringifyKeyMap(c.httpRequests)
	dispatch := stringifyKeyMap(c.dispatchCount)
	dispatchAvgMicro := averageKeyMap(c.dispatchCount, c.dispatchDurationMicro)
	redis := stringifyKeyMap(c.redisCount)
	redisAvgMicro := averageKeyMap(c.redisCount, c.redisDurationMicro)
	database := stringifyKeyMap(c.databaseCount)
	databaseAvgMicro := averageKeyMap(c.databaseCount, c.databaseDurationMicro)
	databasePool := cloneDatabasePoolMap(c.databasePool)
	worker := stringifyKeyMap(c.workerCount)
	queueDepth := cloneMap(c.workerQueueDepth)
	concurrency := stringifyKeyMap(c.concurrencyCount)
	concurrencyGauge := stringifyKeyMap(c.concurrencyGauge)
	concurrencyAvgMicro := averageKeyMap(c.concurrencySamples, c.concurrencyDuration)
	traceCount := len(c.traceEvents)
	traceEvents := 0
	for _, buf := range c.traceEvents {
		if buf != nil {
			traceEvents += buf.count
		}
	}

	return Snapshot{
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		HTTP: HTTPMetrics{
			RequestCount: http,
		},
		Dispatch: DurationMetrics{
			Count:            dispatch,
			AvgDurationMicro: dispatchAvgMicro,
		},
		Redis: DurationMetrics{
			Count:            redis,
			AvgDurationMicro: redisAvgMicro,
		},
		Database: DatabaseMetrics{
			Count:            database,
			AvgDurationMicro: databaseAvgMicro,
			Pool:             databasePool,
		},
		Worker: WorkerMetrics{
			Count:      worker,
			QueueDepth: queueDepth,
		},
		Concurrency: ConcurrencyMetrics{
			Count:            concurrency,
			Gauge:            concurrencyGauge,
			AvgDurationMicro: concurrencyAvgMicro,
		},
		Traces: TraceMetricsSummary{
			CorrelationCount: traceCount,
			EventCount:       traceEvents,
		},
	}
}

// Reset clears every counter and trace, for tests.
func (c *Collector) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.httpRequests = map[httpRequestKey]int64{}
	c.dispatchCount = map[opStateKey]int64{}
	c.dispatchDurationMicro = map[opStateKey]int64{}
	c.redisCount = map[opStateKey]int64{}
	c.redisDurationMicro = map[opStateKey]int64{}
	c.databaseCount = map[opStateKey]int64{}
	c.databaseDurationMicro = map[opStateKey]int64{}
	c.databasePool = map[string]DatabasePoolPressure{}
	c.workerCount = map[tripleKey]int64{}
	c.workerQueueDepth = map[string]int64{}
	c.concurrencyCount = map[tripleKey]int64{}
	c.concurrencyGauge = map[opStateKey]int64{}
	c.concurrencyDuration = map[tripleKey]int64{}
	c.concurrencySamples = map[tripleKey]int64{}
	c.traceEvents = map[string]*traceBuffer{}
	c.traceOrder = []string{}
}

func (c *Collector) evictTraceCorrelationsLocked() {
	if c.maxTraceCorrelations <= 0 {
		return
	}
	for len(c.traceOrder) > c.maxTraceCorrelations {
		evicted := c.traceOrder[0]
		c.traceOrder = c.traceOrder[1:]
		delete(c.traceEvents, evicted)
	}
}

func cloneTraceEvent(in TraceEvent) TraceEvent {
	in.Fields = cloneStringMap(in.Fields)
	return in
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	maps.Copy(out, in)
	return out
}

func cloneMap(in map[string]int64) map[string]int64 {
	if len(in) == 0 {
		return map[string]int64{}
	}
	out := make(map[string]int64, len(in))
	maps.Copy(out, in)
	return out
}

// stringifyKeyMap formats composite metric keys on snapshot so hot paths avoid allocation.
func stringifyKeyMap[K interface {
	comparable
	String() string
}](in map[K]int64) map[string]int64 {
	out := make(map[string]int64, len(in))
	for key, value := range in {
		out[key.String()] = value
	}
	return out
}

func averageKeyMap[K interface {
	comparable
	String() string
}](counts, durations map[K]int64) map[string]int64 {
	out := map[string]int64{}
	for key, count := range counts {
		if count <= 0 {
			continue
		}
		out[key.String()] = durations[key] / count
	}
	return out
}

func cloneDatabasePoolMap(in map[string]DatabasePoolPressure) map[string]DatabasePoolPressure {
	if len(in) == 0 {
		return map[string]DatabasePoolPressure{}
	}
	out := make(map[string]DatabasePoolPressure, len(in))
	maps.Copy(out, in)
	return out
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	buf := [20]byte{}
	i := len(buf)
	for value > 0 {
		i--
		buf[i] = byte('0' + value%10)
		value /= 10
	}
	if negative {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
