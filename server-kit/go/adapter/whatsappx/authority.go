package whatsappx

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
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
	case 131026, 131050: // Undeliverable, and recipient stopped marketing messages.
		return MetaActionSuppressPermanent
	case 131047:
		return MetaActionRequireTemplate
	case 80007, 130429, 131048, 131056:
		return MetaActionThrottle
	case 190, 368, 131031, 132015, 132016: // The last two: template paused or disabled.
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
// Approved means that every gate passed. It does not mean that the provider accepted the message.
type SendVerdict struct {
	Approved bool
	Blocked  string
	Result   *SendResult
	Action   MetaErrorAction
	// Unknown means that the provider can have accepted the message. Do not retry.
	Unknown bool
	// FollowUpErr holds a failed audit or suppression write after dispatch.
	// It is not the send error, because a retry of the send would duplicate the message.
	FollowUpErr error
}

// Gate results that SendVerdict.Blocked can hold.
const (
	BlockedInvalidRecipient   = "invalid_recipient"
	BlockedInvalidMessage     = "invalid_message"
	BlockedSuppressed         = "suppressed"
	BlockedNoConsent          = "no_consent"
	BlockedNoBasis            = "no_basis"
	BlockedTemplateMismatch   = "template_mismatch"
	BlockedTemplateUnapproved = "template_unapproved"
	BlockedWindowClosed       = "window_closed"
)

// SendGateway wraps *Client directly with consent, suppression, template, and audit gates.
// It fails closed: a missing gate store is an error, not an open gate.
type SendGateway struct {
	Consent   ConsentStore
	Suppress  SuppressionStore
	Router    LawfulBasisRouter
	Templates TemplateApprovals
	Windows   ConversationWindow
	Events    EventSink
	Client    *Client
	Now       func() time.Time
	// DefaultCallingCode replaces the trunk "0" of a local number, for example "234".
	// Empty rejects local numbers: the same digits are valid in many countries.
	DefaultCallingCode string
}

// Send enforces authority checks before dispatch and classifies provider outcomes afterward.
func (g *SendGateway) Send(ctx context.Context, req SendRequest) (*SendVerdict, error) {
	if err := g.ready(req.Message.Type); err != nil {
		return nil, err
	}
	req.Message.To = NormalizeRecipient(req.Message.To, g.DefaultCallingCode)
	if err := g.emit(ctx, req, AuthorityEvent{Type: "send:requested"}); err != nil {
		return nil, err
	}
	blocked, err := g.gate(ctx, req)
	if err != nil {
		return nil, err
	}
	if blocked != "" {
		err := g.emit(ctx, req, AuthorityEvent{Type: "send:blocked", Reason: blocked})
		return &SendVerdict{Blocked: blocked}, err
	}
	// No audit record means no send.
	if err := g.emit(ctx, req, AuthorityEvent{Type: "send:approved"}); err != nil {
		return nil, err
	}
	res, err := g.Client.Send(ctx, req.Message)
	if err != nil {
		return g.classifyFailure(ctx, req, err), err
	}
	verdict := &SendVerdict{Approved: true, Result: res}
	verdict.FollowUpErr = g.emit(ctx, req, AuthorityEvent{Type: "send:dispatched", MessageID: res.MessageID})
	return verdict, nil
}

// ready rejects a gateway with a missing gate for this message type.
func (g *SendGateway) ready(messageType MessageType) error {
	switch {
	case g == nil || g.Client == nil:
		return errors.New("whatsappx: send gateway client is required")
	case g.Suppress == nil:
		return errors.New("whatsappx: send gateway needs a suppression store")
	case g.Consent == nil && g.Router == nil:
		return errors.New("whatsappx: send gateway needs a consent store or a lawful basis router")
	case messageType == MessageTypeTemplate && g.Templates == nil:
		return errors.New("whatsappx: send gateway needs template approvals")
	case messageType != MessageTypeTemplate && g.Windows == nil:
		return errors.New("whatsappx: send gateway needs a conversation window store")
	}
	return nil
}

// gate returns the reason that blocks the send, or an empty string.
func (g *SendGateway) gate(ctx context.Context, req SendRequest) (string, error) {
	recipient := req.Message.To
	if recipient == "" {
		return BlockedInvalidRecipient, nil
	}
	if req.Message.Validate() != nil {
		return BlockedInvalidMessage, nil
	}
	suppressed, err := g.Suppress.IsSuppressed(ctx, req.TenantID, recipient)
	if err != nil {
		return "", err
	}
	if suppressed {
		return BlockedSuppressed, nil
	}
	if blocked, err := g.gateBasis(ctx, req, recipient); blocked != "" || err != nil {
		return blocked, err
	}
	if req.Message.Type == MessageTypeTemplate {
		return g.gateTemplate(ctx, req)
	}
	now := time.Now
	if g.Now != nil {
		now = g.Now
	}
	open, err := g.Windows.IsOpen(ctx, req.TenantID, recipient, now())
	if err != nil || open {
		return "", err
	}
	return BlockedWindowClosed, nil
}

func (g *SendGateway) gateBasis(ctx context.Context, req SendRequest, recipient string) (string, error) {
	var receiptID string
	if g.Consent != nil {
		id, ok, err := g.Consent.HasConsent(ctx, req.TenantID, recipient, req.Purpose)
		if err != nil {
			return "", err
		}
		if !ok && g.Router == nil {
			return BlockedNoConsent, nil
		}
		if ok {
			receiptID = id
		}
	}
	if g.Router == nil {
		return "", nil
	}
	basisID, ok, err := g.Router.ResolveBasis(ctx, req.TenantID, req.CampaignID, receiptID)
	if err != nil {
		return "", err
	}
	if !ok || basisID == "" {
		return BlockedNoBasis, nil
	}
	return "", nil
}

// gateTemplate checks approval for the template that the message sends, not for a declared name.
func (g *SendGateway) gateTemplate(ctx context.Context, req SendRequest) (string, error) {
	name := req.Message.Template.Name
	if req.TemplateName != "" && req.TemplateName != name {
		return BlockedTemplateMismatch, nil
	}
	approved, err := g.Templates.IsApproved(ctx, req.TenantID, name, req.TemplateVersion)
	if err != nil || approved {
		return "", err
	}
	return BlockedTemplateUnapproved, nil
}

// classifyFailure records a provider failure. Client.Send returns a ProviderError for
// each request that reached the network. Any other error means that nothing was sent.
func (g *SendGateway) classifyFailure(ctx context.Context, req SendRequest, sendErr error) *SendVerdict {
	verdict := &SendVerdict{Approved: true, Action: MetaActionUnknown}
	var pe *ProviderError
	if !errors.As(sendErr, &pe) {
		verdict.FollowUpErr = g.emit(ctx, req, AuthorityEvent{Type: "send:failed", Reason: "not_dispatched"})
		return verdict
	}
	code := pe.Failure.Code
	verdict.Action = ClassifyMetaError(code)
	if pe.Class == OutcomeUnknown {
		verdict.Unknown = true
		verdict.FollowUpErr = g.emit(ctx, req, AuthorityEvent{Type: "send:dispatched_unknown", Code: code})
		return verdict
	}
	if verdict.Action == MetaActionSuppressPermanent {
		verdict.FollowUpErr = g.Suppress.Suppress(ctx, req.TenantID, req.Message.To, metaReason(code))
	}
	verdict.FollowUpErr = errors.Join(verdict.FollowUpErr,
		g.emit(ctx, req, AuthorityEvent{Type: "send:failed", Code: code, Reason: string(verdict.Action)}))
	return verdict
}

func metaReason(code int) string { return "meta_" + strconv.Itoa(code) }

func (g *SendGateway) emit(ctx context.Context, req SendRequest, ev AuthorityEvent) error {
	if g.Events == nil {
		return nil
	}
	ev.TenantID, ev.Recipient, ev.CorrelationID = req.TenantID, req.Message.To, req.CorrelationID
	return g.Events.Emit(ctx, ev)
}

// NormalizeRecipient returns one E.164 spelling for a number, or an empty string.
// Suppression keys depend on it: two spellings of one number would bypass an opt-out.
// callingCode replaces a local trunk "0". An empty callingCode rejects local numbers.
func NormalizeRecipient(raw, callingCode string) string {
	digits := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '-', '(', ')', '.', '\t', '\u00a0':
			return -1
		}
		return r
	}, strings.TrimSpace(raw))
	switch {
	case strings.HasPrefix(digits, "+"):
		digits = digits[1:]
	case strings.HasPrefix(digits, "00"):
		digits = digits[2:]
	case strings.HasPrefix(digits, "0"):
		if callingCode == "" {
			return ""
		}
		digits = callingCode + digits[1:]
	}
	// E.164 numbers have 7 to 15 digits and never start with 0.
	if strings.HasPrefix(digits, "0") || strings.HasPrefix(digits, "+") || !recipientPattern.MatchString(digits) {
		return ""
	}
	return "+" + digits
}

// authoritySeenLimit bounds the duplicate filter of one inbox.
const authoritySeenLimit = 1 << 16

// AuthorityInbox implements WebhookInbox with opt-out suppression and status reconciliation.
// Each effect is idempotent, so a record can run again after a failure.
//
// WARNING: the duplicate filter is process memory, not durable acceptance. Call it inside
// the transaction of a durable inbox, as the WebhookInbox contract requires.
type AuthorityInbox struct {
	mu       sync.Mutex
	seenKeys map[string]struct{}
	seenRing []string
	seenNext int

	Suppress     SuppressionStore
	Consent      ConsentStore
	ActionSecret []byte
	// ActionConversation returns the conversation ID that an action token was signed with.
	// Nil turns the action token lane off. The inbound message ID is not that ID: it
	// does not exist yet when the token is signed.
	ActionConversation func(ctx context.Context, tenantID, sender string, msg *InboundMessage) (string, error)
	Events             EventSink
	Reconciler         *UnknownReconciler
	DefaultCallingCode string
}

// Accept processes each record of a verified WebhookDelivery. A record counts as seen
// only after it succeeds, so a provider retry after an error cannot lose an opt-out.
func (i *AuthorityInbox) Accept(ctx context.Context, d WebhookDelivery) error {
	for _, rec := range d.Records {
		key := rec.TenantID + ":" + rec.Key
		if i.seen(key) {
			continue
		}
		if err := i.process(ctx, rec); err != nil {
			return err
		}
		i.markSeen(key)
	}
	return nil
}

func (i *AuthorityInbox) seen(key string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	_, ok := i.seenKeys[key]
	return ok
}

func (i *AuthorityInbox) markSeen(key string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.seenKeys == nil {
		i.seenKeys = make(map[string]struct{})
	}
	if _, ok := i.seenKeys[key]; ok {
		return
	}
	if len(i.seenRing) < authoritySeenLimit {
		i.seenRing = append(i.seenRing, key)
	} else {
		delete(i.seenKeys, i.seenRing[i.seenNext])
		i.seenRing[i.seenNext] = key
		i.seenNext = (i.seenNext + 1) % authoritySeenLimit
	}
	i.seenKeys[key] = struct{}{}
}

func (i *AuthorityInbox) process(ctx context.Context, rec WebhookRecord) error {
	switch {
	case rec.Kind == "message" && rec.Message != nil:
		return i.processMessage(ctx, rec)
	case rec.Kind == "status" && rec.Status != nil:
		return i.processStatus(ctx, rec)
	}
	return nil
}

func (i *AuthorityInbox) processMessage(ctx context.Context, rec WebhookRecord) error {
	sender := NormalizeRecipient(rec.Message.From, i.DefaultCallingCode)
	if sender == "" {
		return errors.New("whatsappx: invalid sender identity")
	}
	optOut := isTextOptOut(rec.Message)
	if !optOut {
		var err error
		if optOut, err = i.isActionOptOut(ctx, rec.TenantID, sender, rec.Message); err != nil {
			return err
		}
	}
	if !optOut {
		return i.emit(ctx, AuthorityEvent{Type: "message:received", TenantID: rec.TenantID, Recipient: sender, MessageID: rec.Message.ID})
	}
	if i.Suppress == nil {
		return errors.New("whatsappx: an opt-out needs a suppression store")
	}
	if err := i.Suppress.Suppress(ctx, rec.TenantID, sender, "opt_out"); err != nil {
		return err
	}
	if i.Consent != nil {
		if err := i.Consent.Withdraw(ctx, rec.TenantID, sender, "opt_out"); err != nil {
			return err
		}
	}
	return i.emit(ctx, AuthorityEvent{Type: "consent:withdrawn", TenantID: rec.TenantID, Recipient: sender, Reason: "opt_out"})
}

// processStatus also applies suppression codes. The provider reports most of them here,
// after it accepted the send.
func (i *AuthorityInbox) processStatus(ctx context.Context, rec WebhookRecord) error {
	status := rec.Status
	recipient := NormalizeRecipient(status.RecipientID, i.DefaultCallingCode)
	if i.Reconciler != nil {
		i.Reconciler.Resolve(ctx, status.ID, status.Status)
	}
	for _, failure := range status.Errors {
		if recipient == "" || i.Suppress == nil || ClassifyMetaError(failure.Code) != MetaActionSuppressPermanent {
			continue
		}
		if err := i.Suppress.Suppress(ctx, rec.TenantID, recipient, metaReason(failure.Code)); err != nil {
			return err
		}
	}
	return i.emit(ctx, AuthorityEvent{Type: "delivery:" + status.Status, TenantID: rec.TenantID, Recipient: recipient, MessageID: status.ID})
}

func (i *AuthorityInbox) emit(ctx context.Context, ev AuthorityEvent) error {
	if i.Events == nil {
		return nil
	}
	return i.Events.Emit(ctx, ev)
}

func isTextOptOut(msg *InboundMessage) bool {
	if msg.Button != nil { // A template quick reply.
		switch optOutText(msg.Button.Text) {
		case "STOP", "STOP ALL", "STOP PROMOTIONS", "UNSUBSCRIBE", "OPT OUT":
			return true
		}
	}
	if msg.Text == nil {
		return false
	}
	switch optOutText(msg.Text.Body) {
	case "STOP", "STOP ALL", "STOPALL", "UNSUBSCRIBE", "CANCEL", "OPT OUT", "OPTOUT":
		return true
	default:
		return false
	}
}

// optOutText ignores case, punctuation, and repeated spaces, so "Stop." and "opt-out" match.
func optOutText(body string) string {
	if len(body) > 64 {
		return ""
	}
	return strings.Join(strings.FieldsFunc(strings.ToUpper(body), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")
}

// isActionOptOut verifies an opt-out token. It does not consume the token: an opt-out is
// idempotent, and other actions belong to the application that consumes them.
func (i *AuthorityInbox) isActionOptOut(ctx context.Context, tenantID, sender string, msg *InboundMessage) (bool, error) {
	if msg.Interactive == nil || msg.Interactive.ButtonReply == nil || len(i.ActionSecret) == 0 || i.ActionConversation == nil {
		return false, nil
	}
	conversationID, err := i.ActionConversation(ctx, tenantID, sender, msg)
	if err != nil {
		return false, err
	}
	action, err := VerifyActionToken(i.ActionSecret, ActionScope{
		TenantID: tenantID, Recipient: sender, ConversationID: conversationID, Version: "v1",
	}, msg.Interactive.ButtonReply.ID, time.Now())
	if err != nil {
		return false, nil // Not a valid token for this conversation: an ordinary reply.
	}
	return action == "opt_out", nil
}

// unknownReconcilerLimit bounds the sends that wait for a status webhook.
const unknownReconcilerLimit = 100_000

// UnknownReconciler tracks ambiguous sends until a status webhook arrives or the timeout expires.
type UnknownReconciler struct {
	mu      sync.Mutex
	pending map[string]time.Time
	Events  EventSink
}

// Track registers an OutcomeUnknown message ID for bounded reconciliation.
// It returns false when the tracker is full. The caller must then reconcile another way.
func (r *UnknownReconciler) Track(messageID string, deadline time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending == nil {
		r.pending = make(map[string]time.Time)
	}
	if _, ok := r.pending[messageID]; !ok && len(r.pending) >= unknownReconcilerLimit {
		return false
	}
	r.pending[messageID] = deadline
	return true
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
			if err := r.Events.Emit(ctx, AuthorityEvent{Type: "send:unreconciled", MessageID: id, Reason: "reconcile_timeout"}); err != nil {
				r.Track(id, now) // Keep the entry, so the next sweep reports it again.
			}
		}
	}
	return len(expired)
}
