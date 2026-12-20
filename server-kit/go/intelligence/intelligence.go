package intelligence

import (
	"context"
	"maps"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
)

const (
	// DefaultKeywordLimit is the number of keywords one signal keeps.
	DefaultKeywordLimit = 24
	// DefaultVectorDims is the length of the hashed signal vector.
	DefaultVectorDims = 64
	// DefaultQueueSize is the queue length of an AsyncObserver.
	DefaultQueueSize = 1024
	// MaxVectorDims is the largest vector length. A larger request is clamped.
	MaxVectorDims = 256
)

// maxKeywordTokens bounds the distinct tokens that one payload walk reads.
const maxKeywordTokens = 512

var tokenPattern = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9_:-]{1,63}`)

type contextKey string

const signalKey contextKey = "ovasabi_intelligence_signal"

// Reference names one entity that an event mentions, for example a user or an order.
type Reference struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// Edge is a named relation between two references.
type Edge struct {
	From      Reference `json:"from"`
	Relation  string    `json:"relation"`
	To        Reference `json:"to"`
	Relevance float32   `json:"relevance"`
}

// Signal is what Extract derives from one event: keywords, tags, a small vector, and references.
// It is a hint for search and ranking.
// WARNING: Never use a Signal for auth, limits, routing, or deduplication.
type Signal struct {
	EventType      string            `json:"event_type"`
	Domain         string            `json:"domain"`
	Action         string            `json:"action"`
	Version        string            `json:"version"`
	KnowledgeGraph string            `json:"knowledge_graph"`
	SourceRef      string            `json:"source_ref"`
	Tags           []string          `json:"tags"`
	Categories     []string          `json:"categories"`
	Keywords       []string          `json:"keywords"`
	Relevance      []float32         `json:"relevance"`
	Actors         []Reference       `json:"actors"`
	Entities       []Reference       `json:"entities"`
	Edges          []Edge            `json:"edges"`
	Attributes     map[string]string `json:"attributes"`
}

// Input is one event to extract a signal from.
type Input struct {
	EventType    string
	Payload      extension.Object
	PayloadBytes []byte
	Metadata     extension.Object
}

// Observer receives each extracted signal.
type Observer interface {
	ObserveIntelligence(ctx context.Context, signal Signal)
}

// ObserverFunc lets a function be an Observer.
type ObserverFunc func(context.Context, Signal)

// ObserveIntelligence calls f. A nil f does nothing.
func (f ObserverFunc) ObserveIntelligence(ctx context.Context, signal Signal) {
	if f != nil {
		f(ctx, signal)
	}
}

// AsyncObserver passes signals to an Observer on one background goroutine through a bounded queue.
type AsyncObserver struct {
	observer Observer
	queue    chan Signal
	dropped  atomic.Uint64
	closed   atomic.Bool
	once     sync.Once
}

// NewAsyncObserver starts the goroutine. A queueSize of zero or less takes DefaultQueueSize.
func NewAsyncObserver(observer Observer, queueSize int) *AsyncObserver {
	if queueSize <= 0 {
		queueSize = DefaultQueueSize
	}
	async := &AsyncObserver{
		observer: observer,
		queue:    make(chan Signal, queueSize),
	}
	go async.run()
	return async
}

// ObserveIntelligence queues signal without a wait. When the queue is full, it drops the signal
// and counts it. After Close it does nothing.
func (o *AsyncObserver) ObserveIntelligence(_ context.Context, signal Signal) {
	if o == nil || o.observer == nil || o.closed.Load() {
		return
	}
	select {
	case o.queue <- signal:
	default:
		// queue full: async intelligence observation is lossy by design.
		o.dropped.Add(1)
	}
}

// Dropped returns the number of signals dropped because the queue was full.
func (o *AsyncObserver) Dropped() uint64 {
	if o == nil {
		return 0
	}
	return o.dropped.Load()
}

// Close stops the queue. The goroutine handles the queued signals, then exits.
func (o *AsyncObserver) Close() {
	if o == nil {
		return
	}
	o.once.Do(func() {
		o.closed.Store(true)
		close(o.queue)
	})
}

// Injector extracts a signal from each event and adds it to the event metadata.
type Injector struct {
	Observer     Observer
	KeywordLimit int
	VectorDims   int
}

// NewInjector returns an injector with the default limits that calls observer synchronously.
func NewInjector(observer Observer) *Injector {
	return &Injector{Observer: observer, KeywordLimit: DefaultKeywordLimit, VectorDims: DefaultVectorDims}
}

// NewAsyncInjector returns an injector that calls observer through an AsyncObserver.
func NewAsyncInjector(observer Observer, queueSize int) *Injector {
	return NewInjector(NewAsyncObserver(observer, queueSize))
}

// Inject extracts the signal, merges its metadata patch into the event metadata, and puts both in ctx.
// It returns the new context, the merged metadata, and the signal.
func (i *Injector) Inject(ctx context.Context, input Input) (context.Context, extension.Object, Signal) {
	signal := Extract(input, i.keywordLimit(), i.vectorDims())
	patch := signal.MetadataPatch()
	merged := metadata.MergeObjects(input.Metadata, patch)
	ctx = metadata.NewContextObject(ctx, merged)
	ctx = IntoContext(ctx, signal)
	if i != nil && i.Observer != nil {
		i.Observer.ObserveIntelligence(ctx, signal)
	}
	return ctx, merged, signal
}

func (o *AsyncObserver) run() {
	for signal := range o.queue {
		o.observer.ObserveIntelligence(context.Background(), signal)
	}
}

// Extract derives a signal from input with at most keywordLimit keywords and a vectorDims vector.
// It reads at most about 512 distinct tokens. The same input always gives the same signal.
func Extract(input Input, keywordLimit, vectorDims int) Signal {
	domain, action, version := splitEventType(input.EventType)
	md := metadata.FromObject(input.Metadata)
	keywords := collectKeywords(input.EventType, input.Payload, md, keywordLimit)
	actors := collectActors(md)
	entities := collectEntities(input.Payload)

	graph := strings.TrimSpace(md.KnowledgeGraph)
	if graph == "" && domain != "" {
		graph = domain + ".intelligence"
	}
	sourceRef := strings.TrimSpace(md.SourceRef)
	if sourceRef == "" && input.EventType != "" {
		sourceRef = "event:" + input.EventType
	}

	signal := Signal{
		EventType:      input.EventType,
		Domain:         domain,
		Action:         action,
		Version:        version,
		KnowledgeGraph: graph,
		SourceRef:      sourceRef,
		Tags:           signalTags(domain, action, actors, entities, md.Tags),
		Categories:     signalCategories(domain, md.Categories),
		Keywords:       keywords,
		Relevance:      sparseRelevanceVector(keywords, vectorDims),
		Actors:         actors,
		Entities:       entities,
		Attributes:     signalAttributes(domain, action, version, keywords, md.Attributes),
	}
	signal.Edges = collectEdges(actors, entities)
	return signal
}

// FromContext returns the signal that Inject put in ctx.
func FromContext(ctx context.Context) (Signal, bool) {
	if ctx == nil {
		return Signal{}, false
	}
	signal, ok := ctx.Value(signalKey).(Signal)
	return signal, ok
}

// IntoContext returns ctx with signal. A nil ctx starts from context.Background.
func IntoContext(ctx context.Context, signal Signal) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, signalKey, signal)
}

// MetadataPatch returns the signal fields to merge into event metadata.
func (s Signal) MetadataPatch() extension.Object {
	patch := extension.Object{
		"tags":            extensionListFromStrings(s.Tags),
		"categories":      extensionListFromStrings(s.Categories),
		"knowledge_graph": extension.String(s.KnowledgeGraph),
		"source_ref":      extension.String(s.SourceRef),
	}
	attrs := map[string]string{}
	maps.Copy(attrs, s.Attributes)
	if len(s.Keywords) > 0 {
		attrs["intelligence_keywords"] = strings.Join(s.Keywords, ",")
	}
	if len(s.Relevance) > 0 {
		attrs["intelligence_vector"] = "sparse-hash-v1"
	}
	if len(attrs) > 0 {
		patch["attributes"] = extension.ObjectValue(attributesObject(attrs))
	}
	return patch
}

func (i *Injector) keywordLimit() int {
	if i == nil || i.KeywordLimit <= 0 {
		return DefaultKeywordLimit
	}
	if i.KeywordLimit > 128 {
		return 128
	}
	return i.KeywordLimit
}

func (i *Injector) vectorDims() int {
	if i == nil || i.VectorDims <= 0 {
		return DefaultVectorDims
	}
	if i.VectorDims > MaxVectorDims {
		return MaxVectorDims
	}
	return i.VectorDims
}

func splitEventType(eventType string) (string, string, string) {
	parts := strings.Split(eventType, ":")
	if len(parts) < 3 {
		return "", "", ""
	}
	domain := normalizeToken(parts[0])
	action := normalizeToken(parts[1])
	version := normalizeToken(parts[2])
	return domain, action, version
}

func collectKeywords(eventType string, payload extension.Object, md metadata.EnvelopeMetadata, limit int) []string {
	counts := map[string]int{}
	addKeywordTokens(counts, eventType)
	for _, tag := range md.Tags {
		addKeywordTokens(counts, tag)
	}
	for _, category := range md.Categories {
		addKeywordTokens(counts, category)
	}
	for key, value := range md.Attributes {
		addKeywordTokens(counts, key)
		addKeywordTokens(counts, value)
	}
	collectPayloadKeywords(counts, payload, 0)
	return topKeywords(counts, limit)
}

// collectPayloadKeywords adds the tokens of payload to counts, at most three levels deep.
// It visits keys in sorted order. The 512-token cap then cuts the same objects on each call,
// so the same payload always gives the same keywords.
func collectPayloadKeywords(counts map[string]int, payload extension.Object, depth int) {
	if depth > 2 || len(counts) > maxKeywordTokens {
		return
	}
	var stack [16]string
	keys := stack[:0]
	for key := range payload {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if len(counts) > maxKeywordTokens {
			return
		}
		value := payload[key]
		addKeywordTokens(counts, key)
		if typed, ok := value.StringValue(); ok {
			addKeywordTokens(counts, typed)
			continue
		}
		if typed, ok := value.ObjectValue(); ok {
			collectPayloadKeywords(counts, typed, depth+1)
			continue
		}
		if typed, ok := value.ListValue(); ok {
			for idx, item := range typed {
				if idx >= 8 {
					break
				}
				if nested, ok := item.ObjectValue(); ok {
					collectPayloadKeywords(counts, nested, depth+1)
				}
				if str, ok := item.StringValue(); ok {
					addKeywordTokens(counts, str)
				}
			}
		}
	}
}

func addKeywordTokens(counts map[string]int, value string) {
	for _, token := range tokenPattern.FindAllString(value, -1) {
		token = normalizeToken(token)
		if len(token) < 2 || containsNoisyToken(token) {
			continue
		}
		counts[token]++
	}
}

func topKeywords(counts map[string]int, limit int) []string {
	type candidate struct {
		token string
		count int
	}
	candidates := make([]candidate, 0, len(counts))
	for token, count := range counts {
		candidates = append(candidates, candidate{token: token, count: count})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].count == candidates[j].count {
			return candidates[i].token < candidates[j].token
		}
		return candidates[i].count > candidates[j].count
	})
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	out := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		out = append(out, candidate.token)
	}
	return out
}

func collectActors(md metadata.EnvelopeMetadata) []Reference {
	refs := make([]Reference, 0, 2)
	if md.GlobalContext == nil {
		return refs
	}
	if ref := normalizeToken(md.GlobalContext.UserID); ref != "" {
		refs = append(refs, Reference{Kind: "user", Ref: ref})
	}
	if ref := normalizeToken(md.GlobalContext.OrganizationID); ref != "" {
		refs = append(refs, Reference{Kind: "organization", Ref: ref})
	}
	return refs
}

func collectEntities(payload extension.Object) []Reference {
	var seenStack [8]string
	seen := seenStack[:0]
	refs := make([]Reference, 0, 4)
	for key, value := range payload {
		key = normalizeToken(key)
		if !strings.HasSuffix(key, "_id") && !strings.HasSuffix(key, "_ref") && !strings.HasSuffix(key, "public_id") {
			continue
		}
		ref, ok := value.StringValue()
		if !ok {
			continue
		}
		ref = normalizeToken(ref)
		if ref == "" {
			continue
		}
		kind := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(key, "_public_id"), "_id"), "_ref")
		id := kind + ":" + ref
		if slices.Contains(seen, id) {
			continue
		}
		seen = append(seen, id)
		refs = append(refs, Reference{Kind: kind, Ref: ref})
		if len(refs) >= 8 {
			break
		}
	}
	return refs
}

func extensionListFromStrings(values []string) extension.Value {
	list := make([]extension.Value, 0, len(values))
	for _, value := range values {
		list = append(list, extension.String(value))
	}
	return extension.List(list)
}

func attributesObject(values map[string]string) extension.Object {
	object := make(extension.Object, len(values))
	for key, value := range values {
		object[key] = extension.String(value)
	}
	return object
}

func collectEdges(actors, entities []Reference) []Edge {
	edges := make([]Edge, 0, len(actors)*len(entities))
	for _, actor := range actors {
		for _, entity := range entities {
			edges = append(edges, Edge{From: actor, Relation: "touched", To: entity, Relevance: 1})
		}
	}
	return edges
}

func signalTags(domain, action string, actors, entities []Reference, existing []string) []string {
	tags := append([]string(nil), existing...)
	if tag, ok := metadata.BuildTag("domain", domain); ok {
		tags = append(tags, tag)
	}
	if tag, ok := metadata.BuildTag("event", action); ok {
		tags = append(tags, tag)
	}
	for _, actor := range actors {
		if tag, ok := metadata.BuildTag("actor", actor.Kind); ok {
			tags = append(tags, tag)
		}
	}
	for _, entity := range entities {
		if tag, ok := metadata.BuildTag("entity", entity.Kind); ok {
			tags = append(tags, tag)
		}
	}
	return metadata.NormalizeTags(tags)
}

func signalCategories(domain string, existing []string) []string {
	categories := append([]string(nil), existing...)
	if domain != "" {
		categories = append(categories, domain)
	}
	return metadata.NormalizeCategories(categories)
}

func signalAttributes(domain, action, version string, keywords []string, existing map[string]string) map[string]string {
	attrs := map[string]string{}
	for key, value := range existing {
		key = normalizeToken(key)
		value = strings.TrimSpace(value)
		if key != "" && value != "" {
			attrs[key] = value
		}
	}
	if domain != "" {
		attrs["intelligence_domain"] = domain
	}
	if action != "" {
		attrs["intelligence_action"] = action
	}
	if version != "" {
		attrs["intelligence_version"] = version
	}
	if len(keywords) > 0 {
		attrs["intelligence_keyword_count"] = intString(len(keywords))
	}
	return attrs
}

func sparseRelevanceVector(keywords []string, dims int) []float32 {
	if dims <= 0 {
		dims = DefaultVectorDims
	}
	vector := make([]float32, dims)
	var norm float64
	for rank, keyword := range keywords {
		weight := float32(1.0 / math.Sqrt(float64(rank+1)))
		idx := hashIndex(keyword, dims)
		vector[idx] += weight
		norm += float64(vector[idx] * vector[idx])
	}
	if norm == 0 {
		return vector
	}
	scale := float32(1 / math.Sqrt(norm))
	for idx := range vector {
		vector[idx] *= scale
	}
	return vector
}

func hashIndex(value string, dims int) int {
	if dims <= 0 {
		return 0
	}
	hash := 2166136261
	for i := 0; i < len(value); i++ {
		hash ^= int(value[i])
		hash *= 16777619
		hash %= dims
	}
	if hash < 0 {
		return -hash % dims
	}
	return hash % dims
}

func normalizeToken(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.ReplaceAll(value, " ", "_")
	value = strings.Trim(value, "._:-")
	return value
}

func containsNoisyToken(value string) bool {
	switch value {
	case "metadata", "request", "response", "requested", "success", "failed", "true", "false", "null", "undefined":
		return true
	default:
		return false
	}
}

func intString(value int) string {
	if value == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for value > 0 {
		i--
		buf[i] = byte('0' + value%10)
		value /= 10
	}
	return string(buf[i:])
}
