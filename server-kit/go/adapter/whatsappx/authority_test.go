package whatsappx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type memAuthorityStore struct {
	mu          sync.Mutex
	suppressed  map[string]bool
	consents    map[string]string
	approved    map[string]bool
	windowOpen  bool
	consumedTok map[string]bool
	events      []AuthorityEvent
}

func newMemAuthorityStore() *memAuthorityStore {
	return &memAuthorityStore{
		suppressed:  make(map[string]bool),
		consents:    make(map[string]string),
		approved:    make(map[string]bool),
		windowOpen:  true,
		consumedTok: make(map[string]bool),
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

func (m *memAuthorityStore) Consume(_ context.Context, tenant, tok string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := tenant + ":" + tok
	if m.consumedTok[k] {
		return false, nil
	}
	m.consumedTok[k] = true
	return true, nil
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
		Actions:    store,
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
	if NormalizeRecipient("") != "" || NormalizeRecipient("+234803") != "+234803" {
		t.Fatal("NormalizeRecipient edge case failed")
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
		Now: time.Now,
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
	tok, err := SignActionToken(secret, ActionScope{TenantID: "t1", Recipient: "+2348030000005", ConversationID: "m5", Version: "v1"}, "opt_out", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("SignActionToken() error = %v", err)
	}
	inbox := &AuthorityInbox{Suppress: store, Consent: store, Actions: store, ActionSecret: secret, Events: store}
	_ = inbox.Accept(ctx, WebhookDelivery{Records: []WebhookRecord{
		{TenantID: "t1", Key: "act-1", Kind: "message", Message: &InboundMessage{From: "+2348030000005", ID: "m5", Type: "interactive", Interactive: &InboundInteractive{ButtonReply: &InboundReplyRef{ID: tok}}}},
		{TenantID: "t1", Key: "act-2", Kind: "message", Message: &InboundMessage{From: "+2348030000006", ID: "m6", Type: "text", Text: &InboundText{Body: "hello"}}},
	}})
	if sup, _ := store.IsSuppressed(ctx, "t1", "+2348030000005"); !sup {
		t.Fatal("expected action token opt_out to suppress recipient")
	}

	// Nil gateway and replay of consumed action token.
	var nilGW *SendGateway
	if _, err := nilGW.Send(ctx, SendRequest{}); err == nil {
		t.Fatal("expected nil gateway error")
	}
	if got := (&AuthorityInbox{ActionSecret: secret, Actions: store}).isActionOptOut(ctx, "t1", "+2348030000005", &InboundMessage{ID: "m5", Interactive: &InboundInteractive{ButtonReply: &InboundReplyRef{ID: tok}}}); got {
		t.Fatal("expected replayed action token to be rejected")
	}
	if (&UnknownReconciler{}).Resolve(ctx, "missing", "sent") {
		t.Fatal("expected missing ID resolve to return false")
	}
}
