package pushx

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// NotificationVersion is the payload schema the Foundation service worker
// (templates/frontend/public/sw-push.js) reads.
const NotificationVersion = 1

// Notification is a visible notification for Foundation's service worker.
//
// The worker shows it only to the account it names: a browser shared between
// people, or signed out since the message was queued, drops it. Theme names a
// presentation the app registers in sw-push-themes.js (sound, vibration,
// whether it stays until acted on, how an image is framed). Text stays short
// because the whole encrypted payload must fit in 3000 bytes.
type Notification struct {
	ID        string
	Recipient string
	Theme     string
	Title     string
	Body      string
	// URL is the same-origin path opened on click.
	URL string
	// Tag groups notifications: a newer one with the same tag replaces the
	// older on screen. Defaults to ID.
	Tag string
	// Image is an https URL, or a path the worker resolves against the API
	// origin the app bound (for images the API renders, such as map cards).
	Image   string
	Actions []Action
	// Data carries small theme fields, such as a fare or a countdown target.
	Data map[string]string
	// ExpiresAt closes the notification and keeps a late one from showing.
	ExpiresAt time.Time
}

// Action is a notification button. Its URL is a same-origin path.
type Action struct {
	Action, Title, URL string
}

type notificationWire struct {
	V         int               `json:"v"`
	ID        string            `json:"id"`
	Recipient string            `json:"recipient"`
	Theme     string            `json:"theme,omitempty"`
	Title     string            `json:"title"`
	Body      string            `json:"body,omitempty"`
	URL       string            `json:"url,omitempty"`
	Tag       string            `json:"tag,omitempty"`
	Image     string            `json:"image,omitempty"`
	Actions   []actionWire      `json:"actions,omitempty"`
	Data      map[string]string `json:"data,omitempty"`
	ExpiresAt string            `json:"expires_at,omitempty"`
}

type actionWire struct {
	Action string `json:"action"`
	Title  string `json:"title"`
	URL    string `json:"url,omitempty"`
}

// Limits keep a notification readable on a lock screen and inside the
// 3000-byte payload budget.
const (
	maxTitleRunes   = 80
	maxBodyRunes    = 240
	maxActions      = 2
	maxDataFields   = 8
	maxShortField   = 64
	maxURLBytes     = 512
	maxPayloadBytes = 3000
)

// ErrNotification reports a notification the service worker would refuse.
var ErrNotification = errors.New("pushx: invalid notification")

// Payload validates n and encodes it for a Delivery. Over-long title and body
// text is cut at a word with an ellipsis rather than refused.
func (n Notification) Payload() ([]byte, error) {
	if !shortToken(n.ID) || !shortToken(n.Recipient) || (n.Theme != "" && !themeName(n.Theme)) ||
		(n.Tag != "" && !shortToken(n.Tag)) || strings.TrimSpace(n.Title) == "" ||
		(n.URL != "" && !samePath(n.URL)) || (n.Image != "" && !imageRef(n.Image)) ||
		len(n.Actions) > maxActions || len(n.Data) > maxDataFields {
		return nil, ErrNotification
	}
	wire := notificationWire{
		V: NotificationVersion, ID: n.ID, Recipient: n.Recipient, Theme: n.Theme,
		Title: clip(n.Title, maxTitleRunes), Body: clip(n.Body, maxBodyRunes),
		URL: n.URL, Tag: n.Tag, Image: n.Image, Data: n.Data,
	}
	for _, a := range n.Actions {
		if !themeName(a.Action) || strings.TrimSpace(a.Title) == "" || (a.URL != "" && !samePath(a.URL)) {
			return nil, ErrNotification
		}
		wire.Actions = append(wire.Actions, actionWire{a.Action, clip(a.Title, 24), a.URL})
	}
	for k, v := range n.Data {
		if !themeName(k) || utf8.RuneCountInString(v) > maxShortField {
			return nil, ErrNotification
		}
	}
	if !n.ExpiresAt.IsZero() {
		wire.ExpiresAt = n.ExpiresAt.UTC().Format(time.RFC3339)
	}
	payload, err := json.Marshal(wire)
	if err != nil || len(payload) > maxPayloadBytes {
		return nil, ErrNotification
	}
	return payload, nil
}

func clip(s string, limit int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)[:limit-1]
	cut := string(runes)
	if i := strings.LastIndexByte(cut, ' '); i > limit/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,.;:") + "…"
}

// shortToken is an identifier: printable, no spaces, at most 64 bytes.
func shortToken(s string) bool {
	if s == "" || len(s) > maxShortField {
		return false
	}
	for _, c := range s {
		if c <= ' ' || c == 0x7f {
			return false
		}
	}
	return true
}

// themeName is lower-case letters, digits, hyphen and underscore.
func themeName(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for _, c := range s {
		if !isLowerTokenRune(c) {
			return false
		}
	}
	return true
}

// samePath is a path on the app's own origin: never a scheme or another host.
func samePath(s string) bool {
	if len(s) > maxURLBytes || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.ContainsAny(s, "\\\r\n") {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "" && u.Host == ""
}

func imageRef(s string) bool {
	if samePath(s) {
		return true
	}
	u, err := url.Parse(s)
	return err == nil && len(s) <= maxURLBytes && u.Scheme == "https" && u.Host != "" && u.User == nil
}

// isLowerTokenRune reports a lowercase ASCII letter, digit, '-' or '_'.
func isLowerTokenRune(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}
