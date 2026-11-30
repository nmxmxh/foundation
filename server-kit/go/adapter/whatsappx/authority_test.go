package whatsappx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memAuthorityStore struct {
	mu         sync.Mutex
	suppressed map[string]bool
	consents   map[string]string
	approved   map[string]bool
	windowOpen bool
	events     []AuthorityEvent
}

func newMemAuthorityStore() *memAuthorityStore {
	return &memAuthorityStore{
		suppressed: make(map[string]bool),
		consents:   make(map[string]string),
		approved:   make(map[string]bool),
		windowOpen: true,
	}
}

func (m *memAuthorityStore) Emit(_ context.Context, ev AuthorityEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, ev)
	return nil
}

func (m *memAuthorityStore) IsSuppressed(_ context.Context, tenant, recipient string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.suppressed[tenant+":"+recipient], nil
}

func (m *memAuthorityStore) Suppress(_ context.Context, tenant, recipient, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.suppressed[tenant+":"+recipient] = true
	return nil
}

func (m *memAuthorityStore) HasConsent(_ context.Context, tenant, recipient, _ string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.consents[tenant+":"+recipient]
	return id, ok, nil
}

func (m *memAuthorityStore) Withdraw(_ context.Context, tenant, recipient, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.consents, tenant+":"+recipient)
	return nil
}

func (m *memAuthorityStore) ResolveBasis(_ context.Context, _, campaignID, receiptID string) (string, bool, error) {
	if receiptID != "" {
		return receiptID, true, nil
	}
	if campaignID != "" {
		return campaignID, true, nil
	}
	return "", false, nil
}

func (m *memAuthorityStore) IsApproved(_ context.Context, tenant, name, version string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.approved[tenant+":"+name+":"+version], nil
}

func (m *memAuthorityStore) IsOpen(_ context.Context, _, _ string, _ time.Time) (bool, error) {
	return m.windowOpen, nil
}

func TestSendGatewayEnforcesAuthorityAndClassifiesErrors(t *testing.T) {
	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		PhoneNumberID:   "12345",
		AccessToken:     "secret-token-value",
		AppSecret:       "test-app-secret-0123456789abcdef",
		GraphAPIVersion: "v21.0",
		BaseURL:         srv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	store := newMemAuthorityStore()
	store.consents["t1:+2348030000001"] = "rcpt-1"
	store.approved["t1:promo:v1"] = true

	gw := &SendGateway{
		DefaultCallingCode: "234",

		Consent:   store,
		Suppress:  store,
		Router:    store,
		Templates: store,
		Windows:   store,
		Events:    store,
		Client:    client,
	}

	ctx := context.Background()
	status = 200
	body = `{"messages":[{"id":"wamid.1"}]}`
	verdict, err := gw.Send(ctx, SendRequest{
		TenantID: "t1", CorrelationID: "c1", TemplateName: "promo", TemplateVersion: "v1",
		Message: Message{To: "08030000001", Type: "template", Template: &TemplateBody{Name: "promo", Language: TemplateLanguage{Code: "en_US"}}},
	})
	if err != nil || !verdict.Approved || verdict.Result.MessageID != "wamid.1" {
		t.Fatalf("approved send failed: verdict=%+v err=%v", verdict, err)
	}

	// Permanent 131026 suppresses the recipient for subsequent sends.
	status = 400
	body = `{"error":{"code":131026}}`
	verdict, err = gw.Send(ctx, SendRequest{
		TenantID: "t1", CorrelationID: "c2", TemplateName: "promo", TemplateVersion: "v1",
		Message: Message{To: "+2348030000001", Type: "template", Template: &TemplateBody{Name: "promo", Language: TemplateLanguage{Code: "en_US"}}},
	})
	if err == nil || verdict.Action != MetaActionSuppressPermanent {
		t.Fatalf("expected MetaActionSuppressPermanent, got %+v err=%v", verdict, err)
	}
	blocked, err := gw.Send(ctx, SendRequest{
		TenantID: "t1", CorrelationID: "c3", TemplateName: "promo", TemplateVersion: "v1",
		Message: Message{To: "+2348030000001", Type: "template", Template: &TemplateBody{Name: "promo", Language: TemplateLanguage{Code: "en_US"}}},
	})
	if err != nil || blocked.Blocked != "suppressed" {
		t.Fatalf("expected suppressed block, got %+v err=%v", blocked, err)
	}
}

func TestAuthorityInboxOptOutAndUnknownReconciler(t *testing.T) {
	store := newMemAuthorityStore()
	store.consents["t1:+2348030000002"] = "rcpt-2"
	rec := &UnknownReconciler{Events: store}
	inbox := &AuthorityInbox{
		Suppress:   store,
		Consent:    store,
		Events:     store,
		Reconciler: rec,
	}

	ctx := context.Background()
	err := inbox.Accept(ctx, WebhookDelivery{
		Records: []WebhookRecord{
			{
				TenantID: "t1", Key: "msg-1", Kind: "message",
				Message: &InboundMessage{From: "2348030000002", ID: "m1", Type: "text", Text: &InboundText{Body: "STOP"}},
			},
			// Duplicate key must be idempotent.
			{
				TenantID: "t1", Key: "msg-1", Kind: "message",
				Message: &InboundMessage{From: "2348030000002", ID: "m1", Type: "text", Text: &InboundText{Body: "STOP"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("Accept() error = %v", err)
	}
	if sup, _ := store.IsSuppressed(ctx, "t1", "+2348030000002"); !sup {
		t.Fatal("expected STOP opt-out to suppress recipient")
	}

	now := time.Now()
	rec.Track("wamid.unknown.1", now.Add(time.Minute))
	rec.Track("wamid.unknown.2", now.Add(-time.Second))
	_ = inbox.Accept(ctx, WebhookDelivery{
		Records: []WebhookRecord{
			{TenantID: "t1", Key: "st-1", Kind: "status", Status: &MessageStatus{ID: "wamid.unknown.1", Status: "delivered", RecipientID: "2348030000002"}},
		},
	})
	if expired := rec.SweepExpired(ctx, now); expired != 1 {
		t.Fatalf("SweepExpired() = %d, want 1", expired)
	}
}

func TestAuthorityCoverageBranches(t *testing.T) {
	if got := ClassifyMetaError(131047); got != MetaActionRequireTemplate {
		t.Fatalf("131047 -> %v", got)
	}
	if got := ClassifyMetaError(130429); got != MetaActionThrottle {
		t.Fatalf("130429 -> %v", got)
	}
	if got := ClassifyMetaError(190); got != MetaActionHaltCampaign {
		t.Fatalf("190 -> %v", got)
	}
	if got := ClassifyMetaError(999999); got != MetaActionUnknown {
		t.Fatalf("999999 -> %v", got)
	}

	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		PhoneNumberID:   "12345",
		AccessToken:     "secret-token-value",
		AppSecret:       "test-app-secret-0123456789abcdef",
		GraphAPIVersion: "v21.0",
		BaseURL:         srv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	store := newMemAuthorityStore()
	ctx := context.Background()
	gw := &SendGateway{
		Consent: store, Suppress: store, Router: store, Templates: store, Windows: store, Events: store, Client: client,
		Now: time.Now, DefaultCallingCode: "234",
	}

	// Missing lawful basis.
	v, _ := gw.Send(ctx, SendRequest{TenantID: "t1", Message: NewTextMessage("08030000009", "hi")})
	if v.Blocked != "no_basis" {
		t.Fatalf("expected no_basis, got %+v", v)
	}

	// Unapproved template.
	store.consents["t1:+2348030000009"] = "rcpt-9"
	v, _ = gw.Send(ctx, SendRequest{
		TenantID: "t1", TemplateName: "t", TemplateVersion: "v1",
		Message: Message{To: "+2348030000009", Type: "template", Template: &TemplateBody{Name: "t", Language: TemplateLanguage{Code: "en_US"}}},
	})
	if v.Blocked != "template_unapproved" {
		t.Fatalf("expected template_unapproved, got %+v", v)
	}

	// Closed 24h window for free-form text.
	store.windowOpen = false
	v, _ = gw.Send(ctx, SendRequest{TenantID: "t1", Message: NewTextMessage("+2348030000009", "hi")})
	if v.Blocked != "window_closed" {
		t.Fatalf("expected window_closed, got %+v", v)
	}

	// OutcomeUnknown on 500 ambiguous response.
	store.windowOpen = true
	status = 500
	body = `{"error":{"code":1}}`
	v, _ = gw.Send(ctx, SendRequest{TenantID: "t1", Message: NewTextMessage("+2348030000009", "hi")})
	if !v.Unknown {
		t.Fatalf("expected Unknown=true on 500, got %+v", v)
	}

	// Action token opt-out + replay rejection.
	secret := []byte("0123456789abcdef0123456789abcdef")
	tok, err := SignActionToken(secret, ActionScope{TenantID: "t1", Recipient: "+2348030000005", ConversationID: "conv-5", Version: "v1"}, "opt_out", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("SignActionToken() error = %v", err)
	}
	conversation := func(context.Context, string, string, *InboundMessage) (string, error) { return "conv-5", nil }
	inbox := &AuthorityInbox{Suppress: store, Consent: store, ActionSecret: secret, Events: store, ActionConversation: conversation}
	_ = inbox.Accept(ctx, WebhookDelivery{Records: []WebhookRecord{
		{TenantID: "t1", Key: "act-1", Kind: "message", Message: &InboundMessage{From: "+2348030000005", ID: "m5", Type: "interactive", Interactive: &InboundInteractive{ButtonReply: &InboundReplyRef{ID: tok}}}},
		{TenantID: "t1", Key: "act-2", Kind: "message", Message: &InboundMessage{From: "+2348030000006", ID: "m6", Type: "text", Text: &InboundText{Body: "hello"}}},
	}})
	if sup, _ := store.IsSuppressed(ctx, "t1", "+2348030000005"); !sup {
		t.Fatal("expected action token opt_out to suppress recipient")
	}

	var nilGW *SendGateway
	if _, err := nilGW.Send(ctx, SendRequest{}); err == nil {
		t.Fatal("expected nil gateway error")
	}
	if (&UnknownReconciler{}).Resolve(ctx, "missing", "sent") {
		t.Fatal("expected missing ID resolve to return false")
	}
}

var errAuthorityStore = errors.New("store unavailable")

// flakyStore fails its first suppression write.
type flakyStore struct {
	*memAuthorityStore
	failures atomic.Int64
}

func (f *flakyStore) Suppress(ctx context.Context, tenant, recipient, reason string) error {
	if f.failures.Add(-1) >= 0 {
		return errAuthorityStore
	}
	return f.memAuthorityStore.Suppress(ctx, tenant, recipient, reason)
}

type failingSink struct{ failOn string }

func (s failingSink) Emit(_ context.Context, ev AuthorityEvent) error {
	if ev.Type == s.failOn {
		return errAuthorityStore
	}
	return nil
}

func authorityClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client, err := NewClient(Config{
		PhoneNumberID: "12345", AccessToken: "secret-token-value", AppSecret: "test-app-secret-0123456789abcdef",
		GraphAPIVersion: "v21.0", BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func textRecord(key, body string) WebhookDelivery {
	return WebhookDelivery{Records: []WebhookRecord{{
		TenantID: "t1", Key: key, Kind: "message",
		Message: &InboundMessage{From: "2348030000001", ID: key, Type: "text", Text: &InboundText{Body: body}},
	}}}
}

// TestAuthorityInboxRetryKeepsOptOut is the regression guard for a lost opt-out: the old
// inbox marked a record as seen before the write, so the provider retry was dropped.
func TestAuthorityInboxRetryKeepsOptOut(t *testing.T) {
	store := &flakyStore{memAuthorityStore: newMemAuthorityStore()}
	store.failures.Store(1)
	inbox := &AuthorityInbox{Suppress: store, Consent: store, Events: store}
	ctx := context.Background()
	if err := inbox.Accept(ctx, textRecord("m1", "STOP")); !errors.Is(err, errAuthorityStore) {
		t.Fatalf("first Accept() = %v, want the store error", err)
	}
	if err := inbox.Accept(ctx, textRecord("m1", "STOP")); err != nil {
		t.Fatalf("retry = %v", err)
	}
	if ok, _ := store.IsSuppressed(ctx, "t1", "+2348030000001"); !ok {
		t.Fatal("the retry lost the opt-out")
	}
	if err := (&AuthorityInbox{}).Accept(ctx, textRecord("m2", "STOP")); err == nil {
		t.Fatal("an opt-out with no suppression store must fail, not succeed silently")
	}
	if err := (&AuthorityInbox{Suppress: store, Events: failingSink{"consent:withdrawn"}}).Accept(ctx, textRecord("m3", "STOP")); err == nil {
		t.Fatal("a lost audit record must surface")
	}
}

func TestAuthorityInboxOptOutSpellings(t *testing.T) {
	for body, want := range map[string]bool{
		"STOP": true, " stop. ": true, "Stop all!": true, "opt-out": true, "Unsubscribe": true, "cancel": true,
		"please stop by at 5": false, "": false, strings.Repeat("STOP ", 40): false,
	} {
		if got := isTextOptOut(&InboundMessage{Text: &InboundText{Body: body}}); got != want {
			t.Errorf("isTextOptOut(%q) = %v, want %v", body, got, want)
		}
	}
	for text, want := range map[string]bool{"Stop promotions": true, "Cancel": false, "Track order": false} {
		if got := isTextOptOut(&InboundMessage{Button: &InboundButton{Text: text}}); got != want {
			t.Errorf("button %q = %v, want %v", text, got, want)
		}
	}
}

func TestAuthorityInboxSuppressesOnFailedStatus(t *testing.T) {
	store := newMemAuthorityStore()
	inbox := &AuthorityInbox{Suppress: store}
	ctx := context.Background()
	if err := inbox.Accept(ctx, WebhookDelivery{Records: []WebhookRecord{{
		TenantID: "t1", Key: "s1", Kind: "status",
		Status: &MessageStatus{ID: "w1", Status: "failed", RecipientID: "2348030000001", Errors: []ProviderFailure{{Code: 130429}, {Code: 131050}}},
	}}}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := store.IsSuppressed(ctx, "t1", "+2348030000001"); !ok {
		t.Fatal("131050 in a status webhook must suppress the recipient")
	}
	store2 := &flakyStore{memAuthorityStore: newMemAuthorityStore()}
	store2.failures.Store(1)
	if err := (&AuthorityInbox{Suppress: store2}).processStatus(ctx, WebhookRecord{Status: &MessageStatus{RecipientID: "2348030000001", Errors: []ProviderFailure{{Code: 131026}}}}); err == nil {
		t.Fatal("a failed suppression write must surface")
	}
}

// TestAuthorityInboxLeavesOtherActionsAlone also covers a conversation lookup that fails.
func TestAuthorityInboxLeavesOtherActionsAlone(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	token, err := SignActionToken(secret, ActionScope{TenantID: "t1", Recipient: "+2348030000001", ConversationID: "c1", Version: "v1"}, "confirm_order", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	msg := &InboundMessage{ID: "m1", Interactive: &InboundInteractive{ButtonReply: &InboundReplyRef{ID: token}}}
	inbox := &AuthorityInbox{ActionSecret: secret, ActionConversation: func(context.Context, string, string, *InboundMessage) (string, error) { return "c1", nil }}
	if out, err := inbox.isActionOptOut(context.Background(), "t1", "+2348030000001", msg); out || err != nil {
		t.Fatalf("confirm_order = (%v, %v)", out, err)
	}
	inbox.ActionConversation = func(context.Context, string, string, *InboundMessage) (string, error) { return "", errAuthorityStore }
	if err := inbox.processMessage(context.Background(), WebhookRecord{Message: &InboundMessage{From: "2348030000001", Interactive: msg.Interactive}}); !errors.Is(err, errAuthorityStore) {
		t.Fatalf("lookup failure = %v", err)
	}
	if err := inbox.processMessage(context.Background(), WebhookRecord{Message: &InboundMessage{From: "not-a-number"}}); err == nil {
		t.Fatal("an unusable sender must fail")
	}
}

func TestAuthorityInboxSeenFilterIsBounded(t *testing.T) {
	inbox := &AuthorityInbox{}
	for n := range authoritySeenLimit + 10 {
		inbox.markSeen(strconv.Itoa(n))
	}
	inbox.markSeen(strconv.Itoa(authoritySeenLimit))
	if len(inbox.seenKeys) != authoritySeenLimit || inbox.seen("0") || !inbox.seen(strconv.Itoa(authoritySeenLimit+9)) {
		t.Fatalf("filter holds %d keys", len(inbox.seenKeys))
	}
}

func TestNormalizeRecipientHasOneSpelling(t *testing.T) {
	for _, raw := range []string{"+234 803 000 0001", "+234-803-000-0001", "2348030000001", "002348030000001", "0803 000 0001", "(0803) 000.0001"} {
		if got := NormalizeRecipient(raw, "234"); got != "+2348030000001" {
			t.Errorf("NormalizeRecipient(%q) = %q", raw, got)
		}
	}
	// A UK mobile number has the same shape as a Nigerian one, so no country is assumed.
	for _, raw := range []string{"07700900123", "", "+0123456789", "++2348030000001", "+234abc0000001", "12"} {
		if got := NormalizeRecipient(raw, ""); got != "" {
			t.Errorf("NormalizeRecipient(%q) = %q, want rejection", raw, got)
		}
	}
}

func TestSendGatewayFailsClosed(t *testing.T) {
	var calls atomic.Int64
	client := authorityClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"messages":[{"id":"wamid.1"}]}`))
	})
	store := newMemAuthorityStore()
	store.consents["t1:+2348030000001"] = "rcpt"
	store.approved["t1:promo:v1"] = true
	text := SendRequest{TenantID: "t1", Message: NewTextMessage("+2348030000001", "hi")}
	template := SendRequest{TenantID: "t1", TemplateName: "promo", TemplateVersion: "v1", Message: Message{
		To: "+2348030000001", Type: MessageTypeTemplate, Template: &TemplateBody{Name: "unapproved", Language: TemplateLanguage{Code: "en_US"}},
	}}
	full := func() *SendGateway {
		return &SendGateway{Consent: store, Suppress: store, Router: store, Templates: store, Windows: store, Client: client}
	}
	for name, mutate := range map[string]func(*SendGateway){
		"suppression": func(g *SendGateway) { g.Suppress = nil },
		"basis":       func(g *SendGateway) { g.Consent, g.Router = nil, nil },
		"window":      func(g *SendGateway) { g.Windows = nil },
		"audit":       func(g *SendGateway) { g.Events = failingSink{"send:approved"} },
		"request":     func(g *SendGateway) { g.Events = failingSink{"send:requested"} },
	} {
		g := full()
		mutate(g)
		if v, err := g.Send(context.Background(), text); err == nil {
			t.Errorf("%s gate missing: verdict = %+v, want an error", name, v)
		}
	}
	g := full()
	g.Templates = nil
	if _, err := g.Send(context.Background(), template); err == nil {
		t.Error("template gate missing: want an error")
	}
	blocks := []struct {
		want string
		gw   func(*SendGateway)
		req  SendRequest
	}{
		{BlockedTemplateMismatch, func(*SendGateway) {}, template},
		{BlockedInvalidRecipient, func(*SendGateway) {}, SendRequest{TenantID: "t1", Message: NewTextMessage("07700900123", "hi")}},
		{BlockedInvalidMessage, func(*SendGateway) {}, SendRequest{TenantID: "t1", Message: NewTextMessage("+2348030000001", "")}},
		{BlockedNoConsent, func(g *SendGateway) { g.Router = nil }, SendRequest{TenantID: "t1", Message: NewTextMessage("+2348030000002", "hi")}},
	}
	for _, tc := range blocks {
		g := full()
		tc.gw(g)
		if v, err := g.Send(context.Background(), tc.req); err != nil || v.Blocked != tc.want || v.Approved {
			t.Errorf("verdict = %+v, %v, want blocked %s", v, err, tc.want)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("%d messages left through a closed gate", calls.Load())
	}
	// A consent alone is enough with no router, and a lost post-send audit is not a send error.
	g = full()
	g.Router, g.Events = nil, failingSink{"send:dispatched"}
	if v, err := g.Send(context.Background(), text); err != nil || v.Result == nil || v.FollowUpErr == nil {
		t.Fatalf("verdict = %+v, %v", v, err)
	}
}

func TestSendGatewayReportsLostSuppression(t *testing.T) {
	client := authorityClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":131050}}`))
	})
	store := &flakyStore{memAuthorityStore: newMemAuthorityStore()}
	store.consents["t1:+2348030000001"] = "rcpt"
	store.failures.Store(1)
	g := &SendGateway{Consent: store, Suppress: store, Windows: store, Client: client}
	v, err := g.Send(context.Background(), SendRequest{TenantID: "t1", Message: NewTextMessage("+2348030000001", "hi")})
	if err == nil || !errors.Is(v.FollowUpErr, errAuthorityStore) {
		t.Fatalf("verdict = %+v, %v, want the lost suppression", v, err)
	}
	if v := g.classifyFailure(context.Background(), SendRequest{}, errAuthorityStore); v.Unknown {
		t.Fatal("an error before dispatch is not an unknown outcome")
	}
}

func TestUnknownReconcilerIsBoundedAndRetriesAudit(t *testing.T) {
	r := &UnknownReconciler{Events: failingSink{"send:unreconciled"}}
	now := time.Now()
	if !r.Track("a", now) || r.SweepExpired(context.Background(), now) != 1 || r.SweepExpired(context.Background(), now) != 1 {
		t.Fatal("a failed audit must keep the entry for the next sweep")
	}
	for n := range unknownReconcilerLimit {
		r.Track(strconv.Itoa(n), now)
	}
	if r.Track("overflow", now) {
		t.Fatal("the tracker must refuse entries past its limit")
	}
}
