package server

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kilo666mj/tintwire/internal/store"
)

const testHomeAssistantToken = "synthetic-home-assistant-token"

func homeAssistantTestConfig(username string) string {
	raw, _ := json.Marshal(homeAssistantConfig{
		URL: "https://ha.example.com", Token: testHomeAssistantToken, Service: "mobile_app_example_phone",
		Username: username, View: "News",
	})
	return string(raw)
}

type homeAssistantFixture struct {
	server   *Server
	user     store.User
	hook     string
	status   int
	alerts   []homeAssistantMessage
	webPush  []string
	requests int
}

func newHomeAssistantFixture(t *testing.T) *homeAssistantFixture {
	t.Helper()
	s, _, user, _, hook := workflowServer(t)
	f := &homeAssistantFixture{server: s, user: user, hook: hook, status: http.StatusOK}
	push, err := newPushService(s.store, "mailto:tests@example.com", true)
	if err != nil {
		t.Fatal(err)
	}
	origin, _ := url.Parse("https://tintwire.example.com")
	push.origin = origin
	push.homeAssistant, err = newHomeAssistantNotifier(homeAssistantTestConfig(user.Username), s.store, origin, nil)
	if err != nil {
		t.Fatal(err)
	}
	push.homeAssistant.client.Transport = pushRoundTripperFunc(func(r *http.Request) (*http.Response, error) {
		f.requests++
		if r.URL.String() != "https://ha.example.com/api/services/notify/mobile_app_example_phone" || r.Header.Get("Authorization") != "Bearer "+testHomeAssistantToken {
			t.Errorf("unexpected Home Assistant request to %s", r.URL)
		}
		var message homeAssistantMessage
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			t.Error(err)
		}
		f.alerts = append(f.alerts, message)
		return &http.Response{StatusCode: f.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("[]")), Request: r}, nil
	})
	push.client = &http.Client{Transport: pushRoundTripperFunc(func(r *http.Request) (*http.Response, error) {
		f.webPush = append(f.webPush, r.URL.Host)
		return &http.Response{StatusCode: http.StatusCreated, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})}
	s.push = push
	return f
}

func (f *homeAssistantFixture) subscribe(t *testing.T, endpoints ...string) {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range endpoints {
		if err := f.server.store.SavePushSubscription(context.Background(), store.PushSubscription{
			UserID: f.user.ID, Endpoint: endpoint,
			P256DH: base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef")),
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *homeAssistantFixture) publish(t *testing.T) store.Notification {
	t.Helper()
	n, err := f.server.store.CreateFromWebhook(context.Background(), f.hook, store.IncomingNotification{
		Text:     "**Example 3.8 released**\n<https://example.com/3.8|example.com> · <https://news.example.org/1|discussion>\n`editors`",
		Username: "Example News", IconURL: "https://cdn.example.com/icon.png",
		Attachments: json.RawMessage(`[{"image_url":"https://cdn.example.com/article.jpg"}]`), RawPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *homeAssistantFixture) saveView(t *testing.T, view store.SavedView) {
	t.Helper()
	view.Name = "News"
	if _, err := f.server.store.SaveSavedView(context.Background(), f.user.ID, view); err != nil {
		t.Fatal(err)
	}
}

func (f *homeAssistantFixture) unread(t *testing.T, id string) bool {
	t.Helper()
	values, err := f.server.store.QueryNotifications(context.Background(), store.NotificationQuery{ID: id, UserID: f.user.ID, UserAdmin: f.user.IsAdmin})
	if err != nil || len(values) != 1 {
		t.Fatalf("notification: %+v %v", values, err)
	}
	return values[0].Unread
}

func (f *homeAssistantFixture) redeem(body string) int {
	recorder := httptest.NewRecorder()
	f.server.redeemReadToken(recorder, httptest.NewRequest("POST", "/api/v1/notification-actions/read", strings.NewReader(body)))
	return recorder.Code
}

func (f *homeAssistantFixture) outcomes(t *testing.T, id string) []string {
	t.Helper()
	events, err := f.server.store.DeliveryEvents(context.Background(), id, f.user)
	if err != nil {
		t.Fatal(err)
	}
	values := make([]string, 0, len(events))
	for _, event := range events {
		values = append(values, event.Outcome)
	}
	slices.Sort(values)
	return values
}

func TestHomeAssistantDeliversViewAndMarksRead(t *testing.T) {
	f := newHomeAssistantFixture(t)
	n := f.publish(t)
	f.saveView(t, store.SavedView{Channels: []string{n.ChannelName}, Unread: true})
	f.subscribe(t, "https://web.push.apple.com/phone", "https://push.example.com/desktop")
	f.server.push.deliver(n)

	if len(f.alerts) != 1 {
		t.Fatalf("alerts = %+v", f.alerts)
	}
	alert := f.alerts[0]
	if alert.Title != "Example News" || alert.Message != "Example 3.8 released\nexample.com · discussion\neditors" {
		t.Fatalf("alert text = %q / %q", alert.Title, alert.Message)
	}
	if alert.Data.IconURL != "https://cdn.example.com/icon.png" || alert.Data.Image != "https://cdn.example.com/article.jpg" || alert.Data.Tag != "tintwire-"+n.ID {
		t.Fatalf("alert data = %+v", alert.Data)
	}
	if !strings.HasPrefix(alert.Data.URL, "https://tintwire.example.com/?") || !strings.Contains(alert.Data.URL, n.ID) {
		t.Fatalf("alert url = %q", alert.Data.URL)
	}
	if !slices.Equal(f.webPush, []string{"push.example.com"}) {
		t.Fatalf("web push destinations = %v, want only the non-Apple device", f.webPush)
	}
	if got := f.outcomes(t, n.ID); !slices.Equal(got, []string{"home_assistant_accepted", "provider_accepted", "replaced_by_home_assistant"}) {
		t.Fatalf("outcomes = %v", got)
	}

	other := f.publish(t)
	if !f.unread(t, n.ID) {
		t.Fatal("delivery marked the notification read")
	}
	if code := f.redeem(`{"token":"` + alert.Data.ActionData["tintwire_token"] + `"}`); code != http.StatusNoContent {
		t.Fatalf("redeem = %d", code)
	}
	if f.unread(t, n.ID) || !f.unread(t, other.ID) {
		t.Fatal("token must mark exactly its own notification read")
	}
}

func TestHomeAssistantDeliversWithoutWebPushSubscription(t *testing.T) {
	f := newHomeAssistantFixture(t)
	n := f.publish(t)
	f.saveView(t, store.SavedView{Channels: []string{n.ChannelName}})
	f.server.push.deliver(n)
	if len(f.alerts) != 1 {
		t.Fatalf("alerts = %d, want 1", len(f.alerts))
	}
}

func TestHomeAssistantFailureFallsBackToWebPush(t *testing.T) {
	f := newHomeAssistantFixture(t)
	n := f.publish(t)
	f.saveView(t, store.SavedView{Channels: []string{n.ChannelName}})
	f.subscribe(t, "https://web.push.apple.com/phone")
	f.status = http.StatusBadGateway
	f.server.push.deliver(n)
	if f.requests != homeAssistantAttempts || !slices.Equal(f.webPush, []string{"web.push.apple.com"}) {
		t.Fatalf("requests = %d web push = %v", f.requests, f.webPush)
	}
	f.status, f.requests = http.StatusUnauthorized, 0
	f.server.push.deliver(n)
	if f.requests != 1 {
		t.Fatalf("permanent failure sent %d requests, want 1", f.requests)
	}
}

func TestHomeAssistantIgnoresNotificationsOutsideView(t *testing.T) {
	for name, view := range map[string]*store.SavedView{
		"missing view":  nil,
		"other channel": {Channels: []string{"unrelated"}},
		"search":        {Search: "no such words"},
		"state":         {State: "firing"},
		"severity":      {Severity: "critical"},
		"dismissed":     {State: "dismissed"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHomeAssistantFixture(t)
			n := f.publish(t)
			if view != nil {
				if len(view.Channels) == 0 {
					view.Channels = []string{n.ChannelName}
				}
				f.saveView(t, *view)
			}
			f.subscribe(t, "https://web.push.apple.com/phone")
			f.server.push.deliver(n)
			if len(f.alerts) != 0 || len(f.webPush) != 1 {
				t.Fatalf("alerts = %d web push = %v", len(f.alerts), f.webPush)
			}
		})
	}
}

func TestHomeAssistantRespectsMutedChannel(t *testing.T) {
	f := newHomeAssistantFixture(t)
	n := f.publish(t)
	f.saveView(t, store.SavedView{Channels: []string{n.ChannelName}})
	if err := f.server.store.SetChannelNotificationPreference(context.Background(), f.user, n.ChannelID, "muted"); err != nil {
		t.Fatal(err)
	}
	f.server.push.deliver(n)
	if len(f.alerts) != 0 {
		t.Fatal("muted channel was delivered")
	}
}

func TestReadTokenRejectsForgeryExpiryAndRevokedUsers(t *testing.T) {
	f := newHomeAssistantFixture(t)
	n := f.publish(t)
	ha := f.server.push.homeAssistant
	valid := ha.readToken(f.user.ID, n.ID, time.Now())
	_, signature, _ := strings.Cut(valid, ".")
	forged := base64.RawURLEncoding.EncodeToString([]byte(`{"u":"`+f.user.ID+`","n":"another","e":9999999999}`)) + "." + signature
	other := *ha
	other.readKey = []byte("another key")

	for name, test := range map[string]struct {
		body string
		want int
	}{
		"empty":         {``, http.StatusBadRequest},
		"unknown field": {`{"token":"x","action":"dismiss"}`, http.StatusBadRequest},
		"trailing data": {`{"token":"` + valid + `"} {}`, http.StatusBadRequest},
		"no token":      {`{}`, http.StatusUnauthorized},
		"no signature":  {`{"token":"` + strings.TrimSuffix(valid, signature) + `"}`, http.StatusUnauthorized},
		"forged claims": {`{"token":"` + forged + `"}`, http.StatusUnauthorized},
		"wrong key":     {`{"token":"` + other.readToken(f.user.ID, n.ID, time.Now()) + `"}`, http.StatusUnauthorized},
		"expired":       {`{"token":"` + ha.readToken(f.user.ID, n.ID, time.Now().Add(-readTokenLifetime)) + `"}`, http.StatusUnauthorized},
		"unknown user":  {`{"token":"` + ha.readToken("usr_missing", n.ID, time.Now()) + `"}`, http.StatusUnauthorized},
	} {
		if code := f.redeem(test.body); code != test.want {
			t.Errorf("%s = %d, want %d", name, code, test.want)
		}
	}
	if !f.unread(t, n.ID) {
		t.Fatal("a rejected token marked the notification read")
	}
	f.server.push.homeAssistant = nil
	if code := f.redeem(`{"token":"` + valid + `"}`); code != http.StatusNotFound {
		t.Fatalf("disabled endpoint = %d", code)
	}
}

func TestHomeAssistantImagesMustBeReachableByPhone(t *testing.T) {
	h := &homeAssistantNotifier{proxied: func(raw string) bool { return strings.HasPrefix(raw, "https://images.example.com/") }}
	for raw, want := range map[string]bool{
		"https://cdn.example.com/a.jpg?w=1": true,
		"http://cdn.example.com/a.jpg":      false,
		"https://192.168.1.2/a.jpg":         false,
		"https://user:pw@example.com/a.jpg": false,
		"https://images.example.com/a.jpg":  false,
		"/api/v1/notifications/x/images/0":  false,
		"":                                  false,
	} {
		if got := h.image(raw) != ""; got != want {
			t.Errorf("image(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestHomeAssistantConfigurationIsValidatedWithoutLeakingToken(t *testing.T) {
	origin, _ := url.Parse("https://tintwire.example.com")
	if h, err := newHomeAssistantNotifier(" ", nil, nil, nil); h != nil || err != nil {
		t.Fatalf("unset configuration = %v %v", h, err)
	}
	good := homeAssistantTestConfig("reader")
	if _, err := newHomeAssistantNotifier(good, nil, nil, nil); err == nil {
		t.Error("accepted configuration without a public URL")
	}
	for name, raw := range map[string]string{
		"malformed":     testHomeAssistantToken,
		"unknown field": strings.Replace(good, `"view"`, `"channel"`, 1),
		"path":          strings.Replace(good, "ha.example.com", "ha.example.com/api", 1),
		"service":       strings.Replace(good, "mobile_app_example_phone", "../homeassistant/stop", 1),
		"no view":       strings.Replace(good, "News", "", 1),
	} {
		_, err := newHomeAssistantNotifier(raw, nil, origin, nil)
		if err == nil || strings.Contains(err.Error(), testHomeAssistantToken) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}

func TestReadTokenRouteNeedsNoSessionButIsTheOnlyAuthority(t *testing.T) {
	f := newHomeAssistantFixture(t)
	n := f.publish(t)
	options := Options{AuthRequired: true, PublicURL: "https://tintwire.example.com", HomeAssistant: homeAssistantTestConfig(f.user.Username)}
	if _, err := NewWithOptions(f.server.store, options); err == nil {
		t.Fatal("accepted Home Assistant delivery without web push")
	}
	options.VAPIDContact = "mailto:tests@example.com"
	handler, err := NewWithOptions(f.server.store, options)
	if err != nil {
		t.Fatal(err)
	}
	token := f.server.push.homeAssistant.readToken(f.user.ID, n.ID, time.Now())
	request := func(method, path, body string) int {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(method, "https://tintwire.example.com"+path, strings.NewReader(body)))
		return recorder.Code
	}
	if code := request("GET", "/api/v1/notification-actions/read?token="+token, ""); code == http.StatusNoContent || !f.unread(t, n.ID) {
		t.Fatalf("GET = %d, must not mark read", code)
	}
	if code := request("POST", "/api/v1/notification-actions/read", `{"token":"`+token+`"}`); code != http.StatusNoContent || f.unread(t, n.ID) {
		t.Fatalf("POST = %d, want the notification marked read", code)
	}
}
