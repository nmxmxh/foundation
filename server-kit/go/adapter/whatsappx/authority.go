package whatsappx

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// AuthorityEvent records a consent, dispatch, or reconciliation verdict.
type AuthorityEvent struct {
	Type          string
	TenantID      string
	Recipient     string
	CorrelationID string
	Reason        string
	MessageID     string
	Code          int
}

// EventSink records authority audit events.
type EventSink interface {
	Emit(ctx context.Context, event AuthorityEvent) error
}

// SuppressionStore provides linearizable channel suppression checks and writes.
type SuppressionStore interface {
	IsSuppressed(ctx context.Context, tenantID, recipient string) (bool, error)
	Suppress(ctx context.Context, tenantID, recipient, reason string) error
}

// ConsentStore checks active consent grants for a recipient.
type ConsentStore interface {
	HasConsent(ctx context.Context, tenantID, recipient, purpose string) (receiptID string, ok bool, err error)
	Withdraw(ctx context.Context, tenantID, recipient, reason string) error
}

// LawfulBasisRouter resolves a consent receipt or legitimate-interest campaign ID.
type LawfulBasisRouter interface {
	ResolveBasis(ctx context.Context, tenantID, campaignID, receiptID string) (basisID string, ok bool, err error)
}

// TemplateApprovals checks whether a template name and version are approved for a tenant.
type TemplateApprovals interface {
	IsApproved(ctx context.Context, tenantID, templateName, version string) (bool, error)
}

// ConversationWindow tracks whether a 24h customer-care window is open.
type ConversationWindow interface {
	IsOpen(ctx context.Context, tenantID, recipient string, now time.Time) (bool, error)
}

// ActionConsumptionStore atomically consumes signed action tokens to prevent replay.
type ActionConsumptionStore interface {
	Consume(ctx context.Context, tenantID, tokenID string) (consumedNow bool, err error)
}

// MetaErrorAction describes how a provider error code routes downstream behavior.
type MetaErrorAction string

const (
	MetaActionSuppressPermanent MetaErrorAction = "suppress_permanent"
	MetaActionRequireTemplate   MetaErrorAction = "require_template"
	MetaActionThrottle          MetaErrorAction = "throttle"
	MetaActionHaltCampaign      MetaErrorAction = "halt_campaign"
	MetaActionUnknown           MetaErrorAction = "unknown"
)

// ClassifyMetaError maps Meta Graph error codes to deterministic routing decisions.
func ClassifyMetaError(code int) MetaErrorAction {
	switch code {
	case 131026:
		return MetaActionSuppressPermanent
	case 131047:
		return MetaActionRequireTemplate
	case 130429, 131056:
		return MetaActionThrottle
	case 190, 368, 131031:
		return MetaActionHaltCampaign
	default:
		return MetaActionUnknown
	}
}

// SendRequest describes an outbound message gated by the authority layer.
type SendRequest struct {
	TenantID        string
	CorrelationID   string
	CampaignID      string
	Purpose         string
	TemplateName    string
	TemplateVersion string
	Message         Message
}

// SendVerdict reports the outcome of SendGateway.Send.
type SendVerdict struct {
	Approved bool
	Blocked  string
	Result   *SendResult
	Action   MetaErrorAction
	Unknown  bool
}

// SendGateway wraps *Client directly with consent, suppression, template, and audit gates.
type SendGateway struct {
	Consent   ConsentStore
	Suppress  SuppressionStore
	Router    LawfulBasisRouter
	Templates TemplateApprovals
	Windows   ConversationWindow
	Events    EventSink
	Client    *Client
	Now       func() time.Time
}

// Send enforces authority checks before dispatch and classifies provider outcomes afterward.
func (g *SendGateway) Send(ctx context.Context, req SendRequest) (*SendVerdict, error) {
	if g == nil || g.Client == nil {
		return nil, errors.New("whatsappx: send gateway client is required")
	}
	now := time.Now
	if g.Now != nil {
		now = g.Now
	}
	recipient := NormalizeRecipient(req.Message.To)
	req.Message.To = recipient

	_ = g.emit(ctx, AuthorityEvent{
		Type: "send:requested", TenantID: req.TenantID, Recipient: recipient, CorrelationID: req.CorrelationID,
	})

	if g.Suppress != nil {
		suppressed, err := g.Suppress.IsSuppressed(ctx, req.TenantID, recipient)
		if err != nil {
			return nil, err
		}
		if suppressed {
			_ = g.emit(ctx, AuthorityEvent{
				Type: "send:blocked", TenantID: req.TenantID, Recipient: recipient, CorrelationID: req.CorrelationID, Reason: "suppressed",
			})
			return &SendVerdict{Blocked: "suppressed"}, nil
		}
	}

	var receiptID string
	if g.Consent != nil {
		id, ok, err := g.Consent.HasConsent(ctx, req.TenantID, recipient, req.Purpose)
		if err != nil {
			return nil, err
		}
		if ok {
			receiptID = id
		}
	}
	if g.Router != nil {
		basisID, ok, err := g.Router.ResolveBasis(ctx, req.TenantID, req.CampaignID, receiptID)
		if err != nil || !ok || basisID == "" {
			_ = g.emit(ctx, AuthorityEvent{
				Type: "send:blocked", TenantID: req.TenantID, Recipient: recipient, CorrelationID: req.CorrelationID, Reason: "no_basis",
			})
			return &SendVerdict{Blocked: "no_basis"}, err
		}
	}

	if req.Message.Type == "template" {
		if g.Templates != nil {
			approved, err := g.Templates.IsApproved(ctx, req.TenantID, req.TemplateName, req.TemplateVersion)
			if err != nil {
				return nil, err
			}
			if !approved {
				_ = g.emit(ctx, AuthorityEvent{
					Type: "send:blocked", TenantID: req.TenantID, Recipient: recipient, CorrelationID: req.CorrelationID, Reason: "template_unapproved",
				})
				return &SendVerdict{Blocked: "template_unapproved"}, nil
			}
		}
	} else if g.Windows != nil {
		open, err := g.Windows.IsOpen(ctx, req.TenantID, recipient, now())
		if err != nil {
			return nil, err
		}
		if !open {
			_ = g.emit(ctx, AuthorityEvent{
				Type: "send:blocked", TenantID: req.TenantID, Recipient: recipient, CorrelationID: req.CorrelationID, Reason: "window_closed",
			})
			return &SendVerdict{Blocked: "window_closed"}, nil
		}
	}

	_ = g.emit(ctx, AuthorityEvent{
		Type: "send:approved", TenantID: req.TenantID, Recipient: recipient, CorrelationID: req.CorrelationID,
	})

	res, err := g.Client.Send(ctx, req.Message)
	if err == nil {
		msgID := ""
		if res != nil {
			msgID = res.MessageID
		}
		_ = g.emit(ctx, AuthorityEvent{
			Type: "send:dispatched", TenantID: req.TenantID, Recipient: recipient, CorrelationID: req.CorrelationID, MessageID: msgID,
		})
		return &SendVerdict{Approved: true, Result: res}, nil
	}

	var pe *ProviderError
	if errors.As(err, &pe) {
		action := ClassifyMetaError(pe.Failure.Code)
		if pe.Class == OutcomeUnknown {
			_ = g.emit(ctx, AuthorityEvent{
				Type: "send:dispatched_unknown", TenantID: req.TenantID, Recipient: recipient, CorrelationID: req.CorrelationID, Code: pe.Failure.Code,
			})
			return &SendVerdict{Approved: true, Unknown: true, Action: action}, err
		}
		if action == MetaActionSuppressPermanent && g.Suppress != nil {
			_ = g.Suppress.Suppress(ctx, req.TenantID, recipient, "meta_131026")
		}
		_ = g.emit(ctx, AuthorityEvent{
			Type: "send:failed", TenantID: req.TenantID, Recipient: recipient, CorrelationID: req.CorrelationID, Code: pe.Failure.Code, Reason: string(action),
		})
		return &SendVerdict{Approved: true, Action: action}, err
	}

	return &SendVerdict{Approved: true, Unknown: true, Action: MetaActionUnknown}, err
}

func (g *SendGateway) emit(ctx context.Context, ev AuthorityEvent) error {
	if g.Events == nil {
		return nil
	}
	return g.Events.Emit(ctx, ev)
}

// NormalizeRecipient converts common local formats to E.164 when missing a leading '+'.
func NormalizeRecipient(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "+") {
		return trimmed
	}
	if strings.HasPrefix(trimmed, "0") && len(trimmed) == 11 {
		return "+234" + trimmed[1:]
	}
	return "+" + trimmed
}

// AuthorityInbox implements WebhookInbox with dedup, opt-out suppression, and atomic token consumption.
type AuthorityInbox struct {
	mu           sync.Mutex
	seenKeys     map[string]struct{}
	Suppress     SuppressionStore
	Consent      ConsentStore
	Actions      ActionConsumptionStore
	ActionSecret []byte
	Events       EventSink
	Reconciler   *UnknownReconciler
}

// Accept processes a verified WebhookDelivery atomically per record key.
func (i *AuthorityInbox) Accept(ctx context.Context, d WebhookDelivery) error {
	i.mu.Lock()
	if i.seenKeys == nil {
		i.seenKeys = make(map[string]struct{})
	}
	i.mu.Unlock()

	for _, rec := range d.Records {
		dedupKey := rec.TenantID + ":" + rec.Key
		i.mu.Lock()
		if _, dup := i.seenKeys[dedupKey]; dup {
			i.mu.Unlock()
			continue
		}
		i.seenKeys[dedupKey] = struct{}{}
		i.mu.Unlock()

		if rec.Kind == "message" && rec.Message != nil {
			sender := NormalizeRecipient(rec.Message.From)
			if isTextOptOut(rec.Message) || i.isActionOptOut(ctx, rec.TenantID, sender, rec.Message) {
				if i.Suppress != nil {
					if err := i.Suppress.Suppress(ctx, rec.TenantID, sender, "opt_out"); err != nil {
						return err
					}
				}
				if i.Consent != nil {
					if err := i.Consent.Withdraw(ctx, rec.TenantID, sender, "opt_out"); err != nil {
						return err
					}
				}
				if i.Events != nil {
					_ = i.Events.Emit(ctx, AuthorityEvent{Type: "consent:withdrawn", TenantID: rec.TenantID, Recipient: sender, Reason: "opt_out"})
				}
				continue
			}
			if i.Events != nil {
				_ = i.Events.Emit(ctx, AuthorityEvent{Type: "message:received", TenantID: rec.TenantID, Recipient: sender, MessageID: rec.Message.ID})
			}
		}

		if rec.Kind == "status" && rec.Status != nil {
			if i.Reconciler != nil {
				i.Reconciler.Resolve(ctx, rec.Status.ID, rec.Status.Status)
			}
			if i.Events != nil {
				_ = i.Events.Emit(ctx, AuthorityEvent{
					Type: "delivery:" + rec.Status.Status, TenantID: rec.TenantID, Recipient: NormalizeRecipient(rec.Status.RecipientID), MessageID: rec.Status.ID,
				})
			}
		}
	}
	return nil
}

func isTextOptOut(msg *InboundMessage) bool {
	if msg == nil || msg.Text == nil {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(msg.Text.Body)) {
	case "STOP", "UNSUBSCRIBE", "CANCEL":
		return true
	default:
		return false
	}
}

func (i *AuthorityInbox) isActionOptOut(ctx context.Context, tenantID, sender string, msg *InboundMessage) bool {
	if msg == nil || msg.Interactive == nil || msg.Interactive.ButtonReply == nil || len(i.ActionSecret) == 0 {
		return false
	}
	token := msg.Interactive.ButtonReply.ID
	action, err := VerifyActionToken(i.ActionSecret, ActionScope{
		TenantID:       tenantID,
		Recipient:      sender,
		ConversationID: msg.ID,
		Version:        "v1",
	}, token, time.Now())
	if err != nil {
		return false
	}
	if i.Actions != nil {
		consumedNow, cerr := i.Actions.Consume(ctx, tenantID, token)
		if cerr != nil || !consumedNow {
			return false
		}
	}
	return action == "opt_out"
}

// UnknownReconciler tracks ambiguous sends until a status webhook arrives or the timeout expires.
type UnknownReconciler struct {
	mu      sync.Mutex
	pending map[string]time.Time
	Events  EventSink
}

// Track registers an OutcomeUnknown message ID for bounded reconciliation.
func (r *UnknownReconciler) Track(messageID string, deadline time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending == nil {
		r.pending = make(map[string]time.Time)
	}
	r.pending[messageID] = deadline
}

// Resolve marks a pending unknown message as reconciled when a status webhook arrives.
func (r *UnknownReconciler) Resolve(_ context.Context, messageID, _ string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.pending[messageID]; !ok {
		return false
	}
	delete(r.pending, messageID)
	return true
}

// SweepExpired emits send:unreconciled for expired entries without retrying the mutation.
func (r *UnknownReconciler) SweepExpired(ctx context.Context, now time.Time) int {
	r.mu.Lock()
	var expired []string
	for id, dl := range r.pending {
		if !now.Before(dl) {
			expired = append(expired, id)
			delete(r.pending, id)
		}
	}
	r.mu.Unlock()

	for _, id := range expired {
		if r.Events != nil {
			_ = r.Events.Emit(ctx, AuthorityEvent{Type: "send:unreconciled", MessageID: id, Reason: "reconcile_timeout"})
		}
	}
	return len(expired)
}
