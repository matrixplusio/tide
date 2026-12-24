// Package notify pushes release events to chat channels (Lark / Teams group
// bots, Telegram, or a generic JSON webhook) according to per-environment rules.
// Groups only, no @mentions, so no identity mapping is needed.
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"tide/internal/errtext"
	"tide/internal/i18n"
	"tide/internal/rbac"
	"tide/internal/release"
	"tide/internal/settings"
	"tide/internal/store/pg"
	"tide/internal/upstream"
)

// Events a rule can subscribe to.
const (
	EventStarted   = "release.started"
	EventSucceeded = "release.succeeded"
	EventFailed    = "release.failed"
	EventCancelled = "release.cancelled"
	// EventApproval: confirmed and waiting for approvers; EventRejected: an approver rejected it.
	EventApproval = "release.approval_requested"
	EventRejected = "release.rejected"
	// EventPending: CI created a release in an environment that holds it for
	// a person. Nobody is watching Tide for it, so the channel is how they
	// find out there is something to confirm.
	EventPending = "release.pending"
	// EventSwitch: a blue-green or canary rollout has stopped for its
	// creator to let it go on. Sent when the wait starts and once more
	// halfway to the point where Tide aborts it.
	EventSwitch = "release.awaiting_switch"
	// EventBuildFailed and EventBuildWarning never become releases: the
	// first built nothing, the second built something but could not hand it
	// over. Both are green pipelines as far as GitLab is concerned, so a
	// channel is the only place they can surface.
	EventBuildFailed  = "build.failed"
	EventBuildWarning = "build.warning"
	// EventBuildStranded: the build succeeded, Tide accepted it, and then
	// nothing shipped — the service has no CD in that environment, or Kargo
	// never found the image. The pipeline is green and the intake quietly
	// expires, so without this a developer believes the release happened.
	EventBuildStranded = "build.stranded"
	// EventBuildReady: in an environment that only announces builds, the new
	// image has been found and can be picked. Off unless a rule asks for it.
	EventBuildReady = "build.ready"
)

var Events = []string{EventPending, EventApproval, EventSwitch, EventStarted, EventSucceeded, EventFailed, EventRejected, EventCancelled,
	EventBuildFailed, EventBuildWarning, EventBuildStranded, EventBuildReady}

// A notification goes to a shared channel rather than to one person's session,
// so there is no request to take a language from. Like audit records, these
// render in the deployment's default language and read the same for everyone.
var eventText = map[string]i18n.Key{EventPending: "n.eventPending", EventApproval: "n.eventApproval", EventSwitch: "n.eventSwitch", EventStarted: "n.eventStarted",
	EventSucceeded: "n.eventSucceeded", EventFailed: "n.eventFailed", EventRejected: "n.eventRejected", EventCancelled: "n.eventCancelled",
	EventBuildFailed: "n.eventBuildFailed", EventBuildWarning: "n.eventBuildWarning", EventBuildStranded: "n.eventBuildStranded", EventBuildReady: "n.eventBuildReady"}

// t renders a notification message in the deployment's language.
func t(k i18n.Key, args ...any) string { return i18n.T(i18n.Default, k, args...) }

type Notifier struct {
	Settings *settings.Store
	HTTP     *http.Client
	// People finds whom a release event is for, by Lark id. Nil: nobody is
	// mentioned.
	People People
}

// People looks up the Lark ids of users by subject or group.
type People interface {
	LarkMentions(ctx context.Context, subs, groups []string) ([]pg.Mention, error)
}

// larkID is what a Lark user_id or open_id looks like. Checked again here,
// not only where the id is stored: it is written into message markup, and
// nothing else may be.
var larkID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// whom names the people a release event is mentioned to: whoever started
// the release from Tide, on every event of it, and the approvers as well
// while it waits for approval. A release CI created mentions nobody: its
// starter is a pipeline token, and the person behind the pipeline is a
// GitLab account Tide does not know.
func whom(r *release.Release, event string) (subs, groups []string) {
	if r.Source == release.SourceCI {
		return nil, nil
	}
	if r.CreatedBy != "" {
		subs = append(subs, r.CreatedBy)
	}
	if event == EventApproval && r.ApprovalRule != nil {
		for _, a := range r.ApprovalRule.Approvers {
			kind, v, _ := strings.Cut(a, ":")
			switch kind {
			case "user":
				subs = append(subs, v)
			case "group":
				groups = append(groups, v)
			}
		}
	}
	return subs, groups
}

func (n *Notifier) mentions(ctx context.Context, r *release.Release, event string) []pg.Mention {
	if n.People == nil {
		return nil
	}
	subs, groups := whom(r, event)
	if len(subs) == 0 && len(groups) == 0 {
		return nil
	}
	ms, err := n.People.LarkMentions(ctx, subs, groups)
	if err != nil {
		// A message without its mentions still says what happened.
		zap.L().Warn("looking up whom to mention failed", zap.String("release", r.ID), zap.Error(err))
		return nil
	}
	// Each channel renders only the id it uses; a person with neither
	// usable id is nobody to mention.
	return slices.DeleteFunc(ms, func(m pg.Mention) bool {
		return !larkID.MatchString(m.ID) && !pg.TeamsIDPattern.MatchString(m.TeamsID) && !pg.TelegramIDPattern.MatchString(m.TelegramID)
	})
}

func (n *Notifier) client() *http.Client {
	if n.HTTP != nil {
		return n.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// ReleaseEvent takes the executor's short event names (started, succeeded,
// failed, cancelled) and delivers to every channel of every matching rule.
func (n *Notifier) ReleaseEvent(ctx context.Context, r *release.Release, event string) {
	event = "release." + event
	cfg, err := n.Settings.Notify(ctx)
	if err != nil || len(cfg.Rules) == 0 {
		return
	}
	envs, _ := n.Settings.Environments(ctx)
	tier := ""
	if e, ok := envs.Named(r.Env); ok {
		tier = e.Tier
	}
	if Suppressed(r, event) {
		return
	}
	targets := Targets(cfg, r.Env, tier, event, serviceOf(r))
	if len(targets) == 0 {
		return
	}
	sys, _ := n.Settings.System(ctx)
	mentionOn := MentionChannels(cfg, r.Env, tier, event, serviceOf(r))
	var mentions []pg.Mention
	if len(mentionOn) > 0 {
		mentions = n.mentions(ctx, r, event)
	}
	for _, ch := range targets {
		msg := Message{Release: r, Event: event, System: sys}
		if mentionOn[ch.Name] {
			msg.Mentions = mentions
		}
		if err := n.send(ctx, ch, msg); err != nil {
			zap.L().Warn("notification failed", zap.String("channel", ch.Name), zap.String("release", r.ID), zap.Error(err))
		}
	}
}

// Suppressed keeps a release to two messages: one when it is submitted
// (waiting for approval, or starting), one when it ends. A release that went
// through approval already announced itself, so its start is not repeated.
func Suppressed(r *release.Release, event string) bool {
	return event == EventStarted && r.ApprovalRule != nil
}

// MentionChannels names the channels whose messages for this event mention
// people: those reached through a matching rule that has not turned
// mentions off. A channel two rules reach mentions if either of them does.
func MentionChannels(cfg settings.Notify, env, tier, event, service string) map[string]bool {
	on := map[string]bool{}
	for _, rule := range cfg.Rules {
		if rule.Enabled && !rule.NoMention && slices.Contains(rule.Events, event) && rbac.EnvMatches(rule.Envs, env, tier) &&
			ServiceMatches(rule.Services, service) {
			for _, c := range rule.Channels {
				on[c] = true
			}
		}
	}
	return on
}

// Targets resolves the enabled channels for an event in env, each once.
// service narrows it further where a rule asks for that; an empty service
// only matches rules that did not.
func Targets(cfg settings.Notify, env, tier, event, service string) []settings.Channel {
	var names []string
	for _, rule := range cfg.Rules {
		if rule.Enabled && slices.Contains(rule.Events, event) && rbac.EnvMatches(rule.Envs, env, tier) &&
			ServiceMatches(rule.Services, service) {
			for _, c := range rule.Channels {
				if !slices.Contains(names, c) {
					names = append(names, c)
				}
			}
		}
	}
	var out []settings.Channel
	for _, ch := range cfg.Channels {
		if ch.Enabled && slices.Contains(names, ch.Name) {
			out = append(out, ch)
		}
	}
	return out
}

// ServiceMatches reports whether service is one a rule with these selectors
// wants. No selectors means every service: rules written before the field
// existed must keep behaving as they did.
func ServiceMatches(selectors []string, service string) bool {
	if len(selectors) == 0 {
		return true
	}
	for _, sel := range selectors {
		if sel == "*" {
			return true
		}
		if ok, err := path.Match(sel, service); err == nil && ok {
			return true
		}
	}
	return false
}

// serviceOf is the one service a release is about, or "" when it touches
// several — a rule scoped to one service should not fire on a batch that
// merely happens to include it.
func serviceOf(r *release.Release) string {
	name := ""
	for _, it := range r.Items {
		s := ""
		if p, err := r.RestartPayload(it); err == nil {
			s = p.Service
		} else if p, err := r.ImagePayload(it); err == nil {
			s = p.Service
		}
		if s == "" {
			continue
		}
		if name != "" && name != s {
			return ""
		}
		name = s
	}
	return name
}

// BuildEvent delivers a pipeline outcome that will never become a release.
// Unlike ReleaseEvent there is nothing to suppress and nothing to look up:
// the pipeline told Tide everything this message contains.
func (n *Notifier) BuildEvent(ctx context.Context, b Build, event string) {
	cfg, err := n.Settings.Notify(ctx)
	if err != nil || len(cfg.Rules) == 0 {
		return
	}
	envs, _ := n.Settings.Environments(ctx)
	tier := ""
	if e, ok := envs.Named(b.Env); ok {
		tier = e.Tier
	}
	targets := Targets(cfg, b.Env, tier, event, b.Service)
	if len(targets) == 0 {
		return
	}
	if event == EventBuildStranded {
		// Tide's reason and Kargo's words. The other build events carry what
		// the pipeline chose to say, and stay as it said it.
		b.Detail = errtext.Public(b.Detail)
	}
	sys, _ := n.Settings.System(ctx)
	for _, ch := range targets {
		if err := n.send(ctx, ch, Message{Build: &b, Event: event, System: sys}); err != nil {
			zap.L().Warn("notification failed", zap.String("channel", ch.Name),
				zap.String("service", b.Service), zap.Error(err))
		}
	}
}

// Test sends a test message through ch regardless of rules or enabled state.
//
// It goes out in the same shape a real notification would — a card where the
// channel renders cards — because a test that arrives as plain text while
// every real message arrives as a card has not tested what it claims to:
// a card can be refused (keyword rules, signature) where text is accepted.
//
// The person testing is mentioned when Tide knows their Lark id: that is how
// whoever sets up mentions finds out whether the id works in this channel.
func (n *Notifier) Test(ctx context.Context, ch settings.Channel, by string) error {
	sys, _ := n.Settings.System(ctx)
	var ms []pg.Mention
	if n.People != nil && by != "" {
		if found, err := n.People.LarkMentions(ctx, []string{by}, nil); err == nil {
			ms = found
		}
	}
	return n.send(ctx, ch, Message{Test: true, System: sys, Text: t("n.test", sys.SiteName, ch.Name), Mentions: ms})
}

// Message is one notification: either a release event (rendered per channel
// kind) or plain text.
type Message struct {
	Release *release.Release
	Build   *Build
	Event   string
	System  settings.System
	Text    string
	// Test marks the message the "test this channel" button sends. It has
	// no release and no build behind it, and still renders as a card.
	Test bool
	// Mentions are the people the message asks something of. Lark, Teams
	// and Telegram render them, each by its own id; a webhook leaves them out.
	Mentions []pg.Mention
}

// Build is a pipeline outcome that produced no release: a failed build, or
// one that succeeded and could not tell Tide about it.
type Build struct {
	Service  string
	Env      string
	Stage    string // which job: compile / package / notify
	Commit   string
	Pipeline string // link back to GitLab
	Actor    string
	Reason   string // the commit title
	Detail   string // the failing job's last lines, or the warning
	Image    string // the image reference the pipeline reported; empty when the build failed
}

func (m Message) text() string {
	switch {
	case m.Build != nil:
		return BuildText(m.Build, m.Event, m.System)
	case m.Release != nil:
		return Text(m.Release, m.Event, m.System)
	}
	return m.Text
}

// BuildText renders a build outcome for the channels that take plain text.
func BuildText(b *Build, event string, sys settings.System) string {
	var w strings.Builder
	fmt.Fprintf(&w, "[%s] %s → %s  %s\n", sys.SiteName, b.Service, b.Env, t(eventText[event]))
	if b.Stage != "" {
		fmt.Fprint(&w, t("n.fieldStage")+b.Stage+"\n")
	}
	if tag := imageTag(b.Image); tag != "" {
		fmt.Fprint(&w, t("n.fieldTag")+tag+"\n")
	}
	if b.Actor != "" {
		fmt.Fprint(&w, t("n.fieldCreator")+b.Actor+"\n")
	}
	if b.Reason != "" {
		fmt.Fprint(&w, t("n.fieldReason")+b.Reason+"\n")
	}
	if b.Detail != "" {
		fmt.Fprintf(&w, "%s\n", clip(b.Detail, 800))
	}
	if b.Pipeline != "" {
		fmt.Fprint(&w, b.Pipeline)
	}
	return w.String()
}

// clip cuts to n runes, not bytes: a channel's limit is not a reason to send
// half a character.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func (n *Notifier) send(ctx context.Context, ch settings.Channel, msg Message) error {
	body, err := payload(ch, msg, time.Now())
	if err != nil {
		return err
	}
	endpoint := ch.URL
	if ch.Kind == "telegram" {
		if endpoint, err = TelegramEndpoint(ch.Secret); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("notify: cannot build the request to " + redactURL(endpoint))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.client().Do(req)
	if err != nil {
		// The error quotes the whole URL, and the path is the credential:
		// a Lark or webhook token, the Telegram bot token. It is logged and
		// shown on the settings page, so only scheme and host stay.
		var ue *url.Error
		if errors.As(err, &ue) {
			ue.URL = redactURL(ue.URL)
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= 300 {
		return upstream.NewHTTPError(req, redactURL(endpoint), resp.StatusCode, string(b))
	}
	// Lark answers HTTP 200 with a non-zero code on errors (bad signature, keyword).
	if ch.Kind == "lark" {
		var r struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if json.Unmarshal(b, &r) == nil && r.Code != 0 {
			return fmt.Errorf("lark: code %d: %s", r.Code, r.Msg)
		}
	}
	if ch.Kind == "telegram" {
		var r struct {
			OK          bool   `json:"ok"`
			Description string `json:"description"`
		}
		if json.Unmarshal(b, &r) == nil && !r.OK {
			return fmt.Errorf("telegram: %s", r.Description)
		}
	}
	return nil
}

// redactURL keeps scheme and host: webhook paths carry the credential.
func redactURL(u string) string {
	// Parsed, not cut at "/": credentials also travel as user:password@ in
	// front of the host and in a query with no path before it.
	p, err := url.Parse(u)
	if err != nil || p.Scheme == "" || p.Host == "" {
		return "webhook"
	}
	return p.Scheme + "://" + p.Host + "/…"
}

// larkAts renders mentions the way a Lark card's markdown takes them. The
// name between the tags is ignored by Lark, which shows the person's own.
func larkAts(ms []pg.Mention) string {
	var b strings.Builder
	for _, m := range ms {
		if larkID.MatchString(m.ID) {
			fmt.Fprintf(&b, "<at id=%s></at> ", m.ID)
		}
	}
	return strings.TrimSpace(b.String())
}

func payload(ch settings.Channel, msg Message, now time.Time) ([]byte, error) {
	switch ch.Kind {
	case "teams":
		return json.Marshal(TeamsMessage(msg))
	case "telegram":
		return json.Marshal(TelegramMessage(ch, msg))
	case "lark":
		body := map[string]any{"msg_type": "text", "content": map[string]string{"text": msg.text()}}
		if card := LarkCard(msg); card != nil {
			body = map[string]any{"msg_type": "interactive", "card": card}
		}
		if ch.Secret != "" {
			ts := strconv.FormatInt(now.Unix(), 10)
			body["timestamp"], body["sign"] = ts, LarkSign(ts, ch.Secret)
		}
		return json.Marshal(body)
	default: // webhook
		return json.Marshal(map[string]string{"text": msg.text()})
	}
}

// Card colours: waiting for approval stands out, results read at a glance.
// Orange is for the two cards that ask somebody to do something; the rest
// only report.
var cardColor = map[string]string{
	EventPending: "orange", EventApproval: "orange", EventSwitch: "orange", EventStarted: "blue", EventSucceeded: "green",
	EventFailed: "red", EventRejected: "red", EventCancelled: "grey",
	EventBuildFailed: "red", EventBuildWarning: "orange", EventBuildStranded: "orange", EventBuildReady: "green",
}

// LarkCard renders a release event as a Lark interactive card with a button
// back to Tide (approvers land straight on the release). Plain text messages
// (the channel test) return nil and go out as text.
func LarkCard(msg Message) map[string]any {
	if msg.Test {
		return larkTestCard(msg)
	}
	if msg.Build != nil {
		return larkBuildCard(msg)
	}
	r := msg.Release
	if r == nil {
		return nil
	}
	color := cardColor[msg.Event]
	if color == "" {
		color = "blue"
	}
	link := ""
	if msg.System.BaseURL != "" {
		link = strings.TrimRight(msg.System.BaseURL, "/") + "/releases/" + r.ID
	}
	jira := r.JiraTicket
	if jira == "" {
		jira = "—"
	}
	fields := []any{
		larkField(t("n.fieldEnv") + r.Env),
		larkField(t("n.fieldCreator") + r.CreatedByName),
		larkField("**Jira**\n" + jira),
		larkField(t("n.fieldRelease") + r.ID),
	}
	if sum := outcome(r); sum != "" {
		fields = append(fields, larkField(t("n.fieldOutcome")+sum))
	}
	elements := []any{}
	if at := larkAts(msg.Mentions); at != "" {
		elements = append(elements, map[string]any{"tag": "div", "text": larkText(at)})
	}
	elements = append(elements, map[string]any{"tag": "div", "fields": fields})
	if lines := itemLines(r); lines != "" {
		elements = append(elements, map[string]any{"tag": "div", "text": larkText(lines)})
	}
	if r.Reason != "" {
		elements = append(elements, map[string]any{"tag": "div", "text": larkText(t("n.fieldReason") + r.Reason)})
	}
	if msg.Event == EventApproval && r.ApprovalRule != nil {
		elements = append(elements, map[string]any{"tag": "div", "text": larkText(t("n.fieldApproval") + approvalLine(r))})
	}
	if link != "" {
		// The button says what is wanted, not just where it goes: these two
		// cards land in a channel precisely because somebody must act.
		label := t("n.viewRelease")
		switch msg.Event {
		case EventApproval:
			label = t("n.goApprove")
		case EventPending:
			label = t("n.goConfirm")
		case EventSwitch:
			label = t("n.goSwitch")
		}
		elements = append(elements, map[string]any{"tag": "action", "actions": []any{map[string]any{
			"tag": "button", "type": "primary", "url": link,
			"text": map[string]string{"tag": "plain_text", "content": label},
		}}})
	}
	return map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": color,
			// t(), not the key: eventText holds catalog keys, and printing one
			// straight into the title puts "n.eventPending" on the card.
			"title": map[string]string{"tag": "plain_text", "content": fmt.Sprintf("%s · %s", subjectOf(r), headline(r, msg.Event))},
		},
		"elements": elements,
	}
}

// larkTestCard proves the channel works, in the shape the real ones use.
func larkTestCard(msg Message) map[string]any {
	elements := []any{map[string]any{"tag": "div", "text": larkText(msg.Text)}}
	if at := larkAts(msg.Mentions); at != "" {
		elements = append(elements, map[string]any{"tag": "div", "text": larkText(at)})
	}
	if msg.System.BaseURL != "" {
		elements = append(elements, map[string]any{"tag": "action", "actions": []any{map[string]any{
			"tag": "button", "type": "primary", "url": strings.TrimRight(msg.System.BaseURL, "/"),
			"text": map[string]string{"tag": "plain_text", "content": msg.System.SiteName},
		}}})
	}
	return map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": "blue",
			"title":    map[string]string{"tag": "plain_text", "content": t("n.testTitle", msg.System.SiteName)},
		},
		"elements": elements,
	}
}

// larkBuildCard is the build outcome's card. The button goes to GitLab, not
// to Tide: there is no release to look at, and the pipeline log is what the
// person reading this needs.
func larkBuildCard(msg Message) map[string]any {
	b := msg.Build
	color := cardColor[msg.Event]
	if color == "" {
		color = "red"
	}
	stage := b.Stage
	if stage == "" {
		stage = "—"
	}
	fields := []any{
		larkField(t("n.fieldEnv") + b.Env),
		larkField(t("n.fieldStage") + stage),
	}
	if b.Actor != "" {
		fields = append(fields, larkField(t("n.fieldCreator")+b.Actor))
	}
	if b.Commit != "" {
		fields = append(fields, larkField("**Commit**\n"+clip(b.Commit, 12)))
	}
	if tag := imageTag(b.Image); tag != "" {
		fields = append(fields, larkField(t("n.fieldTag")+tag))
	}
	elements := []any{map[string]any{"tag": "div", "fields": fields}}
	if b.Reason != "" {
		elements = append(elements, map[string]any{"tag": "div", "text": larkText(t("n.fieldReason") + b.Reason)})
	}
	if b.Detail != "" {
		elements = append(elements, map[string]any{"tag": "div", "text": larkText("```\n" + clip(b.Detail, 800) + "\n```")})
	}
	if b.Pipeline != "" {
		elements = append(elements, map[string]any{"tag": "action", "actions": []any{map[string]any{
			"tag": "button", "type": "primary", "url": b.Pipeline,
			"text": map[string]string{"tag": "plain_text", "content": t("n.viewPipeline")},
		}}})
	}
	return map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": color,
			"title":    map[string]string{"tag": "plain_text", "content": fmt.Sprintf("%s · %s", b.Service, t(eventText[msg.Event]))},
		},
		"elements": elements,
	}
}

// larkField is a half-width field; four of them make two rows.
func larkField(md string) map[string]any {
	return map[string]any{"is_short": true, "text": larkText(md)}
}

func larkText(md string) map[string]string {
	return map[string]string{"tag": "lark_md", "content": md}
}

// subjectOf is the release title, with the environment appended unless the
// generated title already ends in it.
func subjectOf(r *release.Release) string {
	if strings.HasSuffix(r.Title, " "+r.Env) {
		return r.Title
	}
	return r.Title + " → " + r.Env
}

// itemStatusText is the item's status in the reader's language. Left as the
// stored word it was the one English phrase in a Chinese message.
func itemStatusText(st release.ItemStatus) string {
	return t(i18n.Key("n.itemStatus." + string(st)))
}

// partlyFailed reports a failed release that did not fail completely.
func partlyFailed(r *release.Release) bool {
	if r.Status != release.Failed || len(r.Items) < 2 {
		return false
	}
	for _, it := range r.Items {
		if it.Status == release.ItemSucceeded {
			return true
		}
	}
	return false
}

// headline is the word in the card's title. "Failed" on a batch where six of
// seven worked is true and reads as though none of them did — and a title is
// all a phone shows before the message is opened.
func headline(r *release.Release, event string) string {
	if partlyFailed(r) {
		return t("n.eventPartlyFailed")
	}
	return t(eventText[event])
}

// outcome tallies a batch: "6 succeeded · 1 failed".
//
// A release of seven where one item failed is reported as failed, which is
// right — it did not all work — but on its own the word says a batch of
// seven came to nothing. The tally is the difference between "one service
// needs looking at" and "tonight is ruined", and the person reading the
// message on their phone should not have to open Tide to tell which.
//
// Empty for a single item: there the release's own status is the item's.
func outcome(r *release.Release) string {
	if len(r.Items) < 2 {
		return ""
	}
	counts := map[release.ItemStatus]int{}
	for _, it := range r.Items {
		counts[it.Status]++
	}
	var parts []string
	for _, st := range []release.ItemStatus{release.ItemSucceeded, release.ItemFailed, release.ItemSkipped, release.ItemCancelled, release.ItemExecuting, release.ItemPending} {
		if n := counts[st]; n > 0 {
			parts = append(parts, t(i18n.Key("n.count."+string(st)), n))
		}
	}
	return strings.Join(parts, t("n.countJoin"))
}

// itemLines renders one line per item, the same content as the text message.
func itemLines(r *release.Release) string {
	var b strings.Builder
	for _, it := range r.Items {
		switch it.Kind {
		case release.KindRestart:
			if p, err := r.RestartPayload(it); err == nil {
				fmt.Fprint(&b, t("n.itemRestart", p.Service, label(&p.Current)))
			}
		case release.KindSync:
			if p, err := r.SyncPayload(it); err == nil {
				fmt.Fprint(&b, t("n.itemSync", p.Service, len(p.Changes)))
			}
		case release.KindScale:
			// Both numbers: "scaled to 2" reads as good news whether it came
			// from 1 or from 8.
			if p, err := it.ScalePayload(); err == nil {
				fmt.Fprint(&b, t("n.itemScale", p.Service, p.From, p.To))
			}
		default:
			if p, err := r.ImagePayload(it); err == nil {
				// With its status: a card that lists seven services and marks
				// none of them leaves the reader counting error lines to work
				// out which one the headline is about.
				fmt.Fprintf(&b, "· %s %s → **%s** [%s]\n", p.Service, label(p.From), label(&p.To), itemState(it))
			}
		}
		if it.Error != "" {
			fmt.Fprintf(&b, "  %s\n", itemError(it, 200))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// itemError is an item's failure for a channel. Records made from now on are
// already cut down; one stored before may still finish its release after.
func itemError(it release.Item, n int) string { return clip(errtext.Public(it.Error), n) }

func approvalLine(r *release.Release) string {
	rule := r.ApprovalRule
	mode := t("n.modeAny")
	switch rule.Mode {
	case release.ApproveAll:
		mode = t("n.modeAll")
	case release.ApproveCount:
		mode = t("n.modeAtLeast", rule.MinApprovals)
	}
	return t("n.approvalLine", rule.Name, mode, strings.Join(rule.Approvers, ", "))
}

// LarkSign implements the Lark custom bot signature: HMAC-SHA256 keyed with
// "timestamp\nsecret" over an empty message, base64 encoded.
func LarkSign(timestamp, secret string) string {
	h := hmac.New(sha256.New, []byte(timestamp+"\n"+secret))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// Text renders a release event as plain text.
func Text(r *release.Release, event string, sys settings.System) string {
	var b strings.Builder
	jira := r.JiraTicket
	if jira == "" {
		jira = "—"
	}
	// The title already ends in the environment ("svc → uat", "svc restart @ uat"),
	// so only add it when it does not.
	subject := r.Title
	if !strings.HasSuffix(subject, " "+r.Env) {
		subject += " → " + r.Env
	}
	fmt.Fprint(&b, t("n.plainHeader", sys.SiteName, r.ID, subject, headline(r, event), jira, r.CreatedByName))
	if sum := outcome(r); sum != "" {
		fmt.Fprint(&b, t("n.fieldOutcomePlain")+sum+"\n")
	}
	for _, it := range r.Items {
		if p, err := r.RestartPayload(it); err == nil {
			fmt.Fprint(&b, t("n.itemRestartStatus", p.Service, label(&p.Current), itemStatusText(it.Status)))
		} else if p, err := r.ImagePayload(it); err == nil {
			fmt.Fprintf(&b, "· %s %s → %s [%s]\n", p.Service, label(p.From), label(&p.To), itemState(it))
		} else {
			continue
		}
		if it.Error != "" {
			fmt.Fprintf(&b, "  %s\n", itemError(it, 300))
		}
	}
	if sys.BaseURL != "" {
		fmt.Fprintf(&b, "%s/releases/%s", strings.TrimRight(sys.BaseURL, "/"), r.ID)
	}
	return b.String()
}

// label names an artifact with its tag always: the version alone is what a
// person reads, but the tag is what they copy into the next release, a
// rollback or a search of the registry.
func label(a *release.Artifact) string {
	if a == nil {
		return t("n.firstTime")
	}
	switch {
	case a.Version != "" && a.Tag != "" && a.Version != a.Tag:
		return a.Version + " · " + a.Tag
	case a.Version != "":
		return a.Version
	}
	return a.Tag
}

// imageTag is the tag of an image reference, or "" when it has none — a
// port in the registry host is not a tag.
func imageTag(ref string) string {
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	if c := strings.LastIndex(ref, ":"); c > strings.LastIndex(ref, "/") {
		return ref[c+1:]
	}
	return ""
}

// itemState is an item's status as a message shows it: an item stopped at a
// blue-green or canary rollout is "awaiting switch", not merely "executing" —
// that is the word somebody reading the channel has to act on.
func itemState(it release.Item) string {
	if it.Status == release.ItemExecuting && it.PausedSince != nil {
		return t("n.itemAwaitingSwitch")
	}
	return itemStatusText(it.Status)
}
