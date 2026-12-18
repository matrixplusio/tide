package notify

import (
	"fmt"
	"html"
	"regexp"
	"strings"
	"unicode/utf16"

	"tide/internal/i18n"
	"tide/internal/settings"
	"tide/internal/store/pg"
)

// Telegram takes sendMessage with HTML markup: the only one of its three
// formats where escaping is three characters and a mention by numeric id
// is an ordinary link. Every value from a release, a build or a person goes
// through html.EscapeString; the only markup is what this file writes.

const telegramAPI = "https://api.telegram.org"

// telegramLimit is under the 4096 characters Telegram allows after parsing
// the markup. Telegram counts UTF-16 code units, so an emoji is two; and
// counting the markup too, as this does, errs on the safe side.
const telegramLimit = 4000

// utf16Len counts as Telegram does.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// One mark per card colour: a message has no coloured header, and the
// mark is what a phone shows in the chat list before it is opened.
var telegramMark = map[string]string{"orange": "🟠", "red": "🔴", "green": "🟢", "blue": "🔵", "grey": "⚪"}

// TelegramEndpoint is the sendMessage URL for a bot token. The token is
// checked here as well as when saved: it is written into the path.
func TelegramEndpoint(token string) (string, error) {
	if !settings.TelegramToken.MatchString(token) {
		return "", fmt.Errorf("telegram: the bot token is not shaped like one")
	}
	return telegramAPI + "/bot" + token + "/sendMessage", nil
}

// TelegramMessage renders msg as the sendMessage body for ch.
func TelegramMessage(ch settings.Channel, msg Message) map[string]any {
	text, link, button := telegramText(msg)
	body := map[string]any{
		"chat_id":              ch.ChatID,
		"text":                 text,
		"parse_mode":           "HTML",
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	if ch.ThreadID > 0 {
		body["message_thread_id"] = ch.ThreadID
	}
	// Telegram refuses a button whose URL it does not take, and with it the
	// whole message; only http(s) links become one.
	if strings.HasPrefix(link, "https://") || strings.HasPrefix(link, "http://") {
		body["reply_markup"] = map[string]any{"inline_keyboard": [][]map[string]string{{{"text": button, "url": link}}}}
	}
	return body
}

// bold turns the **x** an item line carries for Lark into <b>x</b>. Run on
// text already escaped, so what it wraps cannot be markup.
var bold = regexp.MustCompile(`\*\*(.+?)\*\*`)

func telegramText(msg Message) (text, link, button string) {
	h := html.EscapeString
	var title, color string
	var facts, body []string
	fact := func(k i18n.Key, v string) { facts = append(facts, "<b>"+h(plain(t(k)))+"</b>: "+h(v)) }
	switch {
	case msg.Test:
		title, color = t("n.testTitle", msg.System.SiteName), "blue"
		body = append(body, h(msg.Text))
		link, button = strings.TrimRight(msg.System.BaseURL, "/"), msg.System.SiteName
	case msg.Build != nil:
		b := msg.Build
		title, color = fmt.Sprintf("%s · %s", b.Service, t(eventText[msg.Event])), cardColor[msg.Event]
		fact("n.fieldEnv", b.Env)
		if b.Stage != "" {
			fact("n.fieldStage", b.Stage)
		}
		if b.Actor != "" {
			fact("n.fieldCreator", b.Actor)
		}
		if b.Commit != "" {
			facts = append(facts, "<b>Commit</b>: <code>"+h(clip(b.Commit, 12))+"</code>")
		}
		if tag := imageTag(b.Image); tag != "" {
			fact("n.fieldTag", tag)
		}
		if b.Reason != "" {
			body = append(body, h(plain(t("n.fieldReason"))+": "+b.Reason))
		}
		if b.Detail != "" {
			body = append(body, "<pre>"+h(clip(b.Detail, 800))+"</pre>")
		}
		link, button = b.Pipeline, t("n.viewPipeline")
	case msg.Release != nil:
		r := msg.Release
		title, color = fmt.Sprintf("%s · %s", subjectOf(r), headline(r, msg.Event)), cardColor[msg.Event]
		jira := r.JiraTicket
		if jira == "" {
			jira = "—"
		}
		fact("n.fieldEnv", r.Env)
		fact("n.fieldCreator", r.CreatedByName)
		facts = append(facts, "<b>Jira</b>: "+h(jira))
		fact("n.fieldRelease", r.ID)
		if sum := outcome(r); sum != "" {
			fact("n.fieldOutcome", sum)
		}
		for _, l := range strings.Split(itemLines(r), "\n") {
			if l != "" {
				body = append(body, bold.ReplaceAllString(h(l), "<b>$1</b>"))
			}
		}
		if r.Reason != "" {
			body = append(body, h(plain(t("n.fieldReason"))+": "+r.Reason))
		}
		if msg.Event == EventApproval && r.ApprovalRule != nil {
			body = append(body, h(plain(t("n.fieldApproval"))+": "+approvalLine(r)))
		}
		if msg.System.BaseURL != "" {
			link = strings.TrimRight(msg.System.BaseURL, "/") + "/releases/" + r.ID
		}
		button = t("n.viewRelease")
		switch msg.Event {
		case EventApproval:
			button = t("n.goApprove")
		case EventPending:
			button = t("n.goConfirm")
		case EventSwitch:
			button = t("n.goSwitch")
		}
	}
	mark := telegramMark[color]
	if mark == "" {
		mark = telegramMark["blue"]
	}
	head := []string{mark + " <b>" + h(title) + "</b>"}
	if ats := telegramAts(msg.Mentions); ats != "" {
		head = append(head, ats)
	}
	if len(facts) > 0 {
		head = append(head, strings.Join(facts, "\n"))
	}
	// A large batch is cut short rather than refused, as on Teams.
	dropped := 0
	for {
		parts := append(append([]string{}, head...), body...)
		if dropped > 0 {
			parts = append(parts, "<i>"+h(t("n.teamsTruncated", dropped))+"</i>")
		}
		text = strings.Join(parts, "\n")
		if utf16Len(text) <= telegramLimit || len(body) == 0 {
			return text, link, button
		}
		body = body[:len(body)-1]
		dropped++
	}
}

// telegramAts mentions people by numeric user id, the one form that needs
// no username and works for anyone in the chat. Only ids shaped like one
// are written; the name is escaped like every other value.
func telegramAts(ms []pg.Mention) string {
	var b strings.Builder
	for _, m := range ms {
		if !pg.TelegramIDPattern.MatchString(m.TelegramID) {
			continue
		}
		name := m.Name
		if name == "" {
			name = m.TelegramID
		}
		fmt.Fprintf(&b, `<a href="tg://user?id=%s">%s</a> `, m.TelegramID, html.EscapeString(name))
	}
	return strings.TrimSpace(b.String())
}
