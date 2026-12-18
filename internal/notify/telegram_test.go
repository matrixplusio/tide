package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"tide/internal/release"
	"tide/internal/settings"
	"tide/internal/store/pg"
)

// Shaped like a bot token, and no more: tests never hold a real one.
const tgBot = "123456:AAH-example_token_0123456789abc"

func tgChannel() settings.Channel {
	return settings.Channel{Name: "tg", Kind: "telegram", Secret: tgBot, ChatID: "-100123", Enabled: true}
}

func tgBody(t *testing.T, ch settings.Channel, msg Message) (string, map[string]any) {
	t.Helper()
	b, err := payload(ch, msg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m["text"].(string), m
}

// A Telegram message mentions by numeric user id, as a tg:// link around
// the escaped name. Ids of other channels, and anything not digits, are left out.
func TestATelegramMessageMentionsByUserID(t *testing.T) {
	r := &release.Release{ID: "REL-1", Env: "uat", Title: "order → uat", CreatedByName: "Alice",
		ApprovalRule: &release.ApprovalRule{Name: "uat", Approvers: []string{"group:Ops"}}}
	text, body := tgBody(t, tgChannel(), Message{Release: r, Event: EventApproval, System: settings.System{BaseURL: "https://tide.example.com"},
		Mentions: []pg.Mention{{TelegramID: "987654321", Name: "Bob <b>"}, {ID: "ee11aa22", Name: "Lark only"}, {TelegramID: "@erin", Name: "Erin"}}})
	if !strings.Contains(text, `<a href="tg://user?id=987654321">Bob &lt;b&gt;</a>`) {
		t.Errorf("no mention of Bob by id: %s", text)
	}
	if strings.Contains(text, "Lark only") || strings.Contains(text, "erin") {
		t.Errorf("mentioned someone without a Telegram id: %s", text)
	}
	if body["parse_mode"] != "HTML" || body["chat_id"] != "-100123" {
		t.Errorf("body %v", body)
	}
	if _, ok := body["message_thread_id"]; ok {
		t.Error("a topic was set on a channel that has none")
	}
	kb, _ := json.Marshal(body["reply_markup"])
	if !strings.Contains(string(kb), `"url":"https://tide.example.com/releases/REL-1"`) {
		t.Errorf("no button back to the release: %s", kb)
	}
}

// Every value from a release is text, never markup: a title or a reason
// cannot open a tag, and only the item lines' own bold becomes <b>.
func TestTelegramEscapesWhatItIsGiven(t *testing.T) {
	r := &release.Release{ID: "REL-2", Env: "qa", Title: "<i>cart</i> & co", CreatedByName: "<a href=x>Alice</a>",
		Reason: "fix <script>", Status: release.Succeeded}
	text, _ := tgBody(t, tgChannel(), Message{Release: r, Event: EventSucceeded})
	for _, raw := range []string{"<i>cart", "<script>", "<a href=x>"} {
		if strings.Contains(text, raw) {
			t.Errorf("%q went through unescaped: %s", raw, text)
		}
	}
	if !strings.Contains(text, "&lt;i&gt;cart&lt;/i&gt; &amp; co") || !strings.HasPrefix(text, "🟢 <b>") {
		t.Errorf("title: %s", text)
	}
}

// A topic goes along when the channel names one; a link Telegram would
// refuse as a button is left off rather than losing the message.
func TestTelegramTopicAndButton(t *testing.T) {
	ch := tgChannel()
	ch.ThreadID = 42
	_, body := tgBody(t, ch, Message{Build: &Build{Service: "cart", Env: "dev", Pipeline: "gitlab.example.com/p/1", Detail: "boom"}, Event: EventBuildFailed})
	if body["message_thread_id"] != float64(42) {
		t.Errorf("topic %v", body["message_thread_id"])
	}
	if _, ok := body["reply_markup"]; ok {
		t.Error("a link without a scheme became a button")
	}
	text, _ := tgBody(t, ch, Message{Build: &Build{Service: "cart", Env: "dev", Detail: "a < b"}, Event: EventBuildFailed})
	if !strings.Contains(text, "<pre>a &lt; b</pre>") || !strings.HasPrefix(text, "🔴") {
		t.Errorf("build log: %s", text)
	}
}

// Telegram counts UTF-16 units, so an emoji is two: a reason full of them
// must still fit.
func TestEmojiCountTwiceTowardsTheTelegramLimit(t *testing.T) {
	r := &release.Release{ID: "REL-4", Env: "qa", Title: "cart → qa", Reason: strings.Repeat("🚀", 3000)}
	text, _ := tgBody(t, tgChannel(), Message{Release: r, Event: EventSucceeded})
	if n := utf16Len(text); n > telegramLimit {
		t.Errorf("%d UTF-16 units", n)
	}
}

// A batch too long for one message is cut short, and says so.
func TestALargeBatchStillFitsATelegramMessage(t *testing.T) {
	r := &release.Release{ID: "REL-3", Env: "qa", Title: "batch → qa"}
	for i := 0; i < 400; i++ {
		p, _ := json.Marshal(release.ImagePayload{Service: fmt.Sprintf("service-with-a-long-name-%03d", i), Env: "qa",
			To: release.Artifact{Version: "v1.0.0", Tag: "20260917150452-938efb5c-0006"}})
		r.Items = append(r.Items, release.Item{Kind: release.KindImage, Payload: p, Status: release.ItemSucceeded})
	}
	text, _ := tgBody(t, tgChannel(), Message{Release: r, Event: EventSucceeded})
	if n := utf16Len(text); n > telegramLimit {
		t.Errorf("%d characters", n)
	}
	if !strings.Contains(text, "<i>") {
		t.Error("cut short without saying so")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The bot token is in the request path. When the request fails it must not
// reach the error, which is logged and shown on the settings page.
func TestTheBotTokenStaysOutOfErrors(t *testing.T) {
	var path string
	fail := &Notifier{HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		path = r.URL.Path
		return nil, errors.New("dial tcp: no route to host")
	})}}
	err := fail.send(context.Background(), tgChannel(), Message{Test: true, Text: "hi"})
	if err == nil || strings.Contains(err.Error(), tgBot) || strings.Contains(err.Error(), "AAH") {
		t.Errorf("error %v", err)
	}
	if path != "/bot"+tgBot+"/sendMessage" {
		t.Errorf("posted to %q", path)
	}
	refuse := &Notifier{HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"ok":false,"description":"Bad Request: chat not found"}`))}, nil
	})}}
	err = refuse.send(context.Background(), tgChannel(), Message{Test: true, Text: "hi"})
	if err == nil || strings.Contains(err.Error(), "AAH") || !strings.Contains(err.Error(), "chat not found") {
		t.Errorf("error %v", err)
	}
	// A token that is not shaped like one never becomes a URL.
	ch := tgChannel()
	ch.Secret = "1:abc/../../x?y"
	if err := fail.send(context.Background(), ch, Message{Test: true, Text: "hi"}); err == nil || strings.Contains(err.Error(), "abc") {
		t.Errorf("error %v", err)
	}
}

// The same holds for a webhook: its path is the credential too.
func TestAWebhookPathStaysOutOfErrors(t *testing.T) {
	n := &Notifier{HTTP: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("timeout")
	})}}
	ch := settings.Channel{Name: "hook", Kind: "webhook", URL: "https://hooks.example.com/services/s3cr3t", Enabled: true}
	if err := n.send(context.Background(), ch, Message{Text: "hi"}); err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("error %v", err)
	}
}
