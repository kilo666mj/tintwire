package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/kilo666mj/tintwire/internal/store"
)

const (
	homeAssistantReadAction = "TINTWIRE_MARK_READ"
	homeAssistantAttempts   = 2
	readTokenLifetime       = 72 * time.Hour
	maxReadTokenBody        = 4 << 10

	// applePushHost serves every subscription created on an iPhone, iPad or in
	// Safari, which are the devices the Home Assistant alert replaces.
	applePushHost = "web.push.apple.com"
)

var (
	errInvalidReadToken = errors.New("invalid or expired token")

	homeAssistantServicePattern = regexp.MustCompile(`^mobile_app_[a-z0-9_]{1,200}$`)

	labelledLinkPattern = regexp.MustCompile(`<https?://[^|>\s]+\|([^>]*)>`)
	bareLinkPattern     = regexp.MustCompile(`<(https?://[^|>\s]+)>`)
	markdownLinkPattern = regexp.MustCompile(`!?\[([^\]]*)\]\(https?://[^)\s]+\)`)
	markupReplacer      = strings.NewReplacer("**", "", "`", "")
)

// homeAssistantConfig sends one reader's alerts for one saved view through the
// Home Assistant companion app, whose iOS notifications support action buttons.
type homeAssistantConfig struct {
	URL      string `json:"url"`
	Token    string `json:"token"`
	Service  string `json:"service"`
	Username string `json:"username"`
	View     string `json:"view"`
}

type homeAssistantNotifier struct {
	homeAssistantConfig
	endpoint string
	store    *store.Store
	client   *http.Client
	origin   *url.URL
	readKey  []byte
	// proxied reports images that only Tintwire's own nodes can fetch.
	proxied func(string) bool
}

type homeAssistantMessage struct {
	Title   string            `json:"title"`
	Message string            `json:"message"`
	Data    homeAssistantData `json:"data"`
}

type homeAssistantData struct {
	Tag        string                `json:"tag"`
	URL        string                `json:"url"`
	IconURL    string                `json:"icon_url,omitempty"`
	Image      string                `json:"image,omitempty"`
	Actions    []homeAssistantAction `json:"actions"`
	ActionData map[string]string     `json:"action_data"`
}

type homeAssistantAction struct {
	Action string `json:"action"`
	Title  string `json:"title"`
}

func newHomeAssistantNotifier(raw string, data *store.Store, origin *url.URL, proxied func(string) bool) (*homeAssistantNotifier, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	// Decoder errors are not returned because they can quote the access token.
	var config homeAssistantConfig
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return nil, errors.New("home assistant configuration must be a JSON object with url, token, service, username, and view")
	}
	base, err := url.Parse(config.URL)
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") || base.User != nil || base.RawQuery != "" || base.Fragment != "" || (base.Path != "" && base.Path != "/") {
		return nil, errors.New("home assistant url must be an HTTP(S) origin")
	}
	if !homeAssistantServicePattern.MatchString(config.Service) {
		return nil, errors.New("home assistant service must name a mobile_app_* notify action")
	}
	if config.Token == "" || config.Username == "" || config.View == "" {
		return nil, errors.New("home assistant token, username, and view are required")
	}
	if origin == nil {
		return nil, errors.New("home assistant delivery requires a public URL")
	}
	// Every node holds the same configuration, so deriving the signing key from
	// it lets any node redeem a token without storing tokens. Rotating the
	// access token also revokes outstanding buttons.
	mac := hmac.New(sha256.New, []byte(config.Token))
	mac.Write([]byte("tintwire notification mark-read v1"))
	return &homeAssistantNotifier{
		homeAssistantConfig: config,
		endpoint:            base.Scheme + "://" + base.Host + "/api/services/notify/" + config.Service,
		store:               data,
		origin:              origin,
		readKey:             mac.Sum(nil),
		proxied:             proxied,
		client: &http.Client{
			Timeout:       8 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// recipient returns the configured reader if they can read the notification.
func (h *homeAssistantNotifier) recipient(ctx context.Context, notificationID string) (store.User, bool) {
	user, err := h.store.UserByUsername(ctx, h.Username)
	if err != nil {
		if !errors.Is(err, store.ErrInvalidCredentials) {
			slog.Error("load home assistant recipient", "error", err)
		}
		return store.User{}, false
	}
	allowed, err := h.store.CanReadNotification(ctx, notificationID, user)
	if err != nil {
		slog.Error("authorize home assistant recipient", "error", err)
		return store.User{}, false
	}
	return user, allowed
}

// matches reports whether the notification belongs to the reader's saved view.
// The view is read each time so edits in Tintwire apply without a restart.
func (h *homeAssistantNotifier) matches(ctx context.Context, n store.Notification, user store.User) bool {
	if user.Username != h.Username {
		return false
	}
	views, err := h.store.ListSavedViews(ctx, user.ID)
	if err != nil {
		slog.Error("load home assistant view", "error", err)
		return false
	}
	for _, view := range views {
		if view.Name != h.View {
			continue
		}
		if len(view.Channels) == 0 || view.State == "dismissed" {
			return false
		}
		values, err := h.store.QueryNotifications(ctx, store.NotificationQuery{
			ID: n.ID, Channels: view.Channels, Search: view.Search, State: view.State, Severity: view.Severity,
			UserID: user.ID, UserAdmin: user.IsAdmin,
		})
		if err != nil {
			slog.Error("match home assistant view", "error", err)
			return false
		}
		return len(values) == 1
	}
	slog.Warn("home assistant view not found; using web push", "view", h.View)
	return false
}

func (h *homeAssistantNotifier) message(n store.Notification, userID string, now time.Time) homeAssistantMessage {
	var card nativeCard
	_ = json.Unmarshal(n.Card, &card)

	n.Text = plainNotificationText(n.Text)
	subject, body := pushPresentation(n)
	subject, body = plainNotificationText(subject), plainNotificationText(body)
	if subject == "" {
		subject = body
		if n.Text != "" {
			subject = truncateLines(n.Text, 240)
		}
		body = ""
	} else {
		body = strings.TrimSpace(strings.TrimPrefix(body, subject))
	}
	switch n.State {
	case "firing":
		subject = "Firing · " + subject
	case "resolved":
		subject = "Resolved · " + subject
	}
	message := subject
	if body != "" {
		message += "\n" + body
	}

	title := n.ChannelName
	for _, candidate := range []string{n.Username, card.Source} {
		if candidate = truncatePushText(candidate, 100); candidate != "" {
			title = candidate
			break
		}
	}
	target := h.origin.String() + notificationPushPayload(n).URL
	return homeAssistantMessage{Title: title, Message: message, Data: homeAssistantData{
		Tag: "tintwire-" + n.ID, URL: target, IconURL: h.image(n.IconURL), Image: h.firstImage(n, card),
		Actions:    []homeAssistantAction{{Action: homeAssistantReadAction, Title: "Mark read"}},
		ActionData: map[string]string{"tintwire_token": h.readToken(userID, n.ID, now)},
	}}
}

func (h *homeAssistantNotifier) firstImage(n store.Notification, card nativeCard) string {
	for _, image := range card.Images {
		if value := h.image(image.URL); value != "" {
			return value
		}
	}
	var attachments []struct {
		ImageURL string `json:"image_url"`
		ThumbURL string `json:"thumb_url"`
	}
	_ = json.Unmarshal(n.Attachments, &attachments)
	for _, attachment := range attachments {
		for _, candidate := range []string{attachment.ImageURL, attachment.ThumbURL} {
			if value := h.image(candidate); value != "" {
				return value
			}
		}
	}
	return ""
}

// image keeps only URLs the phone could download itself.
func (h *homeAssistantNotifier) image(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
		return ""
	}
	if ip := net.ParseIP(parsed.Hostname()); ip != nil && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()) {
		return ""
	}
	if h.proxied != nil && h.proxied(raw) {
		return ""
	}
	return raw
}

// send reports the last attempt number and whether Home Assistant accepted the
// alert. The stable tag makes a repeated alert replace the earlier one.
func (h *homeAssistantNotifier) send(ctx context.Context, n store.Notification, userID string) (int, error) {
	payload, err := json.Marshal(h.message(n, userID, time.Now()))
	if err != nil {
		return 0, err
	}
	for attempt := 1; ; attempt++ {
		var retry bool
		retry, err = h.post(ctx, payload)
		if err == nil || !retry || attempt == homeAssistantAttempts || ctx.Err() != nil {
			return attempt, err
		}
	}
}

func (h *homeAssistantNotifier) post(ctx context.Context, payload []byte) (bool, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, h.endpoint, bytes.NewReader(payload))
	if err != nil {
		return false, err
	}
	request.Header.Set("Authorization", "Bearer "+h.Token)
	request.Header.Set("Content-Type", "application/json")
	response, err := h.client.Do(request)
	if err != nil {
		return true, err
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return response.StatusCode >= 500, fmt.Errorf("home assistant returned status %d", response.StatusCode)
	}
	return false, nil
}

type readTokenClaims struct {
	UserID         string `json:"u"`
	NotificationID string `json:"n"`
	ExpiresAt      int64  `json:"e"`
}

// readToken authorizes marking one notification read for one user, and nothing
// else. Marking read is idempotent, so a repeated use has no further effect.
func (h *homeAssistantNotifier) readToken(userID, notificationID string, now time.Time) string {
	claims, _ := json.Marshal(readTokenClaims{UserID: userID, NotificationID: notificationID, ExpiresAt: now.Add(readTokenLifetime).Unix()})
	encoded := base64.RawURLEncoding.EncodeToString(claims)
	return encoded + "." + base64.RawURLEncoding.EncodeToString(h.signReadToken(encoded))
}

func (h *homeAssistantNotifier) signReadToken(encoded string) []byte {
	mac := hmac.New(sha256.New, h.readKey)
	mac.Write([]byte(encoded))
	return mac.Sum(nil)
}

func (h *homeAssistantNotifier) verifyReadToken(token string, now time.Time) (readTokenClaims, error) {
	encoded, signature, _ := strings.Cut(token, ".")
	provided, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || !hmac.Equal(provided, h.signReadToken(encoded)) {
		return readTokenClaims{}, errInvalidReadToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return readTokenClaims{}, errInvalidReadToken
	}
	var claims readTokenClaims
	if json.Unmarshal(raw, &claims) != nil || claims.UserID == "" || claims.NotificationID == "" || now.Unix() >= claims.ExpiresAt {
		return readTokenClaims{}, errInvalidReadToken
	}
	return claims, nil
}

// redeemReadToken has no session or origin check: the signed token is the whole
// authority, and it is accepted only in a POST body so link previews and access
// logs cannot use or record it.
func (s *Server) redeemReadToken(w http.ResponseWriter, r *http.Request) {
	if s.push == nil || s.push.homeAssistant == nil {
		http.NotFound(w, r)
		return
	}
	var request struct {
		Token string `json:"token"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxReadTokenBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	claims, err := s.push.homeAssistant.verifyReadToken(request.Token, time.Now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	// Access can be withdrawn after the alert was sent.
	user, err := s.store.WorkflowUser(r.Context(), claims.UserID)
	if err != nil {
		http.Error(w, errInvalidReadToken.Error(), http.StatusUnauthorized)
		return
	}
	allowed, err := s.store.CanReadNotification(r.Context(), claims.NotificationID, user)
	if err != nil {
		slog.Error("authorize mark-read token", "error", err)
		http.Error(w, "unable to update inbox state", http.StatusInternalServerError)
		return
	}
	if !allowed {
		http.Error(w, "notification not found", http.StatusNotFound)
		return
	}
	if _, err := s.mutateControl(r.Context(), func(data *store.Store) (any, error) {
		return nil, data.SetNotificationInboxState(r.Context(), user.ID, claims.NotificationID, store.InboxMarkRead, time.Now().UTC())
	}); err != nil {
		slog.Error("redeem mark-read token", "error", err)
		http.Error(w, "unable to update inbox state", http.StatusInternalServerError)
		return
	}
	s.publish(claims.NotificationID)
	w.WriteHeader(http.StatusNoContent)
}

func plainNotificationText(value string) string {
	value = labelledLinkPattern.ReplaceAllString(value, "$1")
	value = bareLinkPattern.ReplaceAllString(value, "$1")
	value = markdownLinkPattern.ReplaceAllString(value, "$1")
	return strings.TrimSpace(html.UnescapeString(markupReplacer.Replace(value)))
}

// truncateLines shortens text like truncatePushText but keeps its line breaks.
func truncateLines(value string, maxRunes int) string {
	runes := []rune(value)
	if len(runes) <= maxRunes {
		return value
	}
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}
