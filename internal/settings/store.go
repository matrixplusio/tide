// Package settings reads and writes the settings table. Everything except
// DATABASE_URL and ENCRYPTION_KEY lives here and is edited through the UI.
package settings

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"tide/internal/audit"
	"tide/internal/crypto"
	"tide/internal/i18n"
	"tide/internal/rbac"
	"tide/internal/release"
	"tide/internal/store/pg"
	"tide/internal/validate"
)

type OIDC struct {
	Issuer       string `json:"issuer"`
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret" secret:"true" boundTo:"Issuer"`
	GroupsClaim  string `json:"groupsClaim"`
	// LarkIDClaim names the token claim carrying the person's Lark user_id
	// or open_id, so a notification can mention them. Empty: not read.
	LarkIDClaim string `json:"larkIdClaim,omitempty"`
	// TeamsIDClaim names the token claim carrying the person's Microsoft
	// Entra object id, so a Teams card can mention them. Empty: not read.
	TeamsIDClaim string   `json:"teamsIdClaim,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
	// RedirectURL is the externally visible callback, e.g. https://tide.example.com/auth/callback.
	RedirectURL string `json:"redirectUrl"`
}

// Upstream is one Kargo + Argo CD + Registry trio, e.g. "onprem". Which
// environments it serves is decided by Environments.
type Upstream struct {
	Name          string `json:"name"`
	KargoURL      string `json:"kargoUrl"`
	KargoToken    string `json:"kargoToken" secret:"true" boundTo:"KargoURL,InsecureTLS"`
	ArgoCDURL     string `json:"argocdUrl"`
	ArgoCDToken   string `json:"argocdToken" secret:"true" boundTo:"ArgoCDURL,InsecureTLS"`
	RegistryURL   string `json:"registryUrl"`
	RegistryUser  string `json:"registryUser"`
	RegistryToken string `json:"registryToken" secret:"true" boundTo:"RegistryURL,InsecureTLS"`
	InsecureTLS   bool   `json:"insecureTls"`
	// The day each credential stops working, "2026-10-22", or empty when
	// nobody wrote it down. Tide does not read an expiry out of the token
	// itself: every issuer encodes it differently — a JWT carries `exp`, a
	// registry token needs an API call — and a date somebody types once when
	// they create the credential costs nothing and cannot be wrong about a
	// format Tide has not met yet.
	KargoExpires    string `json:"kargoExpires,omitempty"`
	ArgoCDExpires   string `json:"argocdExpires,omitempty"`
	RegistryExpires string `json:"registryExpires,omitempty"`
	// GrafanaURL is an optional template; {service} and {env} are substituted.
	GrafanaURL string `json:"grafanaUrl,omitempty"`
}

// HasKargo reports whether the upstream has a Kargo to release through. One
// without is read-only: Argo CD alone lists and watches services, but every
// release and operation goes through a Kargo Stage.
func (u Upstream) HasKargo() bool { return u.KargoURL != "" }

// ExpiryWarnDays is how early a credential's expiry starts being mentioned.
// Two weeks is long enough to get a new token issued through whatever process
// owns it, and short enough that a credential rotated monthly is not
// permanently complaining.
const ExpiryWarnDays = 14

// DateLayout is how expiry dates are written: a day, no time and no zone. A
// credential expires on a date wherever you read it from, and pretending to
// know the hour would only invite arguments about which zone it was in.
const DateLayout = "2006-01-02"

// CredentialExpiry is one credential whose recorded expiry is near or past.
type CredentialExpiry struct {
	Upstream string `json:"upstream"`
	// Kind is "kargo", "argocd" or "registry" — which credential, so the
	// message can say what to go and reissue.
	Kind    string `json:"kind"`
	Expires string `json:"expires"`
	// Days remaining, negative once the date has gone by.
	Days int `json:"days"`
}

// CredentialDates carries the three recorded expiry dates away from the
// tokens they belong to, so the catalog can warn about them without holding
// the credentials themselves.
type CredentialDates struct {
	Kargo, ArgoCD, Registry string
}

func (u Upstream) CredentialDates() CredentialDates {
	return CredentialDates{Kargo: u.KargoExpires, ArgoCD: u.ArgoCDExpires, Registry: u.RegistryExpires}
}

// Expiring reports the credentials expiring within `within` days, soonest
// first. A credential with no recorded date says nothing: Tide knows nothing
// about it, and a guess would be worse than silence.
func (d CredentialDates) Expiring(upstream string, now time.Time, within int) []CredentialExpiry {
	today := now.UTC().Truncate(24 * time.Hour)
	var out []CredentialExpiry
	for _, c := range []struct{ kind, date string }{
		{"kargo", d.Kargo}, {"argocd", d.ArgoCD}, {"registry", d.Registry},
	} {
		if c.date == "" {
			continue
		}
		t, err := time.Parse(DateLayout, c.date)
		if err != nil {
			continue // validation rejects these on save; an old row is not worth a crash
		}
		days := int(t.Sub(today).Hours() / 24)
		if days > within {
			continue
		}
		out = append(out, CredentialExpiry{Upstream: upstream, Kind: c.kind, Expires: c.date, Days: days})
	}
	slices.SortFunc(out, func(a, b CredentialExpiry) int { return a.Days - b.Days })
	return out
}

type Upstreams struct {
	Items []Upstream `json:"items"`
}

// PipelineRepo is where generated Kargo pipelines are committed. Tide writes
// text through the host's API rather than driving git: it already speaks HTTP
// to every upstream, and a git binary in the image would need a working tree,
// an ssh agent and a credential helper to do the same job.
type PipelineRepo struct {
	// Provider is which API to speak; empty means GitLab. The two hosts
	// disagree about enough — content encoding, whether an update needs the
	// old blob's id, how a branch is created — that guessing from the URL
	// would be guessing about the part that breaks.
	Provider string `json:"provider,omitempty"`
	// BaseURL is the host, e.g. https://gitlab.example.com.
	BaseURL string `json:"baseUrl"`
	// Project is the path with namespace, e.g. "devops/k8s-pipelines".
	Project string `json:"project"`
	// Branch to commit on. It is created from the default branch when absent,
	// so pointing this at a review branch costs nothing and keeps generated
	// configuration out of the default branch until somebody has read it.
	Branch string `json:"branch"`
	// PathPrefix is prepended to every generated file's path.
	PathPrefix string `json:"pathPrefix,omitempty"`
	// Token needs api scope: writing a commit is not a read.
	Token string `json:"token" secret:"true" boundTo:"BaseURL"`
	// ImageName is the name of the image entry in the deployment repository's
	// kustomization.yaml, which is what kustomize matches on — not the image
	// being pulled. Empty means DefaultImageName; see ImageEntry.
	//
	// Getting this wrong is not an error: the promotion appends a second entry
	// beside the first instead of changing it, the two work as a chain, and
	// the first entry's tag never moves again.
	ImageName string `json:"imageName,omitempty"`
	// ImageStrategy is how Kargo picks the newest image. Kargo's own default
	// is SemVer, which finds nothing at all when tags are not semantic
	// versions — and finding nothing looks exactly like a credential problem.
	ImageStrategy string `json:"imageStrategy,omitempty"`
	// TagPattern keeps non-build tags out of the running. Under Lexical a tag
	// like "cache" or "latest" sorts above any digit and would be chosen as
	// the newest image.
	TagPattern string `json:"tagPattern,omitempty"`
	// BareDomain names Kargo projects after the business domain alone
	// ("base") instead of after the line and the domain ("acme-base"). A
	// Kargo project is a cluster-scoped namespace, so the prefixed form is
	// the safe default: two business lines both having a "base" domain is
	// ordinary, and the second one to be generated would collide.
	BareDomain bool `json:"bareDomain,omitempty"`
	// ProjectNamePrefix goes in front of every generated Kargo project name.
	//
	// A Kargo project creates a cluster-scoped namespace of the same name, so
	// the names it takes are names nothing else can have. Left to the domain
	// alone they are exactly the names a cluster reserves for the workloads
	// themselves — "base", "orders" — and an environment that later wants one
	// finds it occupied by a project holding no workloads at all. A prefix
	// keeps the two apart; "kargo-" is the obvious one.
	//
	// Changing it renames every project, which means the old ones are deleted
	// and new ones created. The Applications' authorized-stage annotations
	// name the project too, and Kargo refuses a promotion whose annotation
	// does not match — without saying that is why. So the annotations have to
	// move first.
	ProjectNamePrefix string `json:"projectNamePrefix,omitempty"`
	// Name is the upstream this configuration serves; empty means the first
	// upstream, which is what a configuration written before there was more
	// than one keeps meaning. One Kargo reads one repository, so a second
	// upstream — another site's Argo CD and Kargo — has its own entry in
	// Others, and a push never writes one site's stages where the other
	// site's Kargo would apply them. See For.
	Name string `json:"name,omitempty"`
	// Others are the entries for the remaining upstreams, each with Name
	// set. Matched by Name when secrets are kept across a save.
	Others []PipelineRepo `json:"others,omitempty"`
}

// AppsRepo is the repository holding the service registry the ApplicationSet
// renders Applications from. Tide edits one field of one row in it to take a
// service out of an environment, or put it back.
//
// It is a separate setting from PipelineRepo even where both point at the same
// host and the same credential, and the token is not inherited from there.
// Sharing one silently would mean a reader of the configuration cannot tell
// which repositories Tide can write, and the answer to "what can this
// credential reach" is the first thing anyone asks after an incident.
type AppsRepo struct {
	// Provider is which API to speak; empty means GitLab, as in PipelineRepo.
	Provider string `json:"provider,omitempty"`
	// BaseURL is the host, e.g. https://gitlab.example.com.
	BaseURL string `json:"baseUrl"`
	// Project is the path with namespace, e.g. "acme/k8s-apps".
	Project string `json:"project"`
	// Branch the ApplicationSet reads. Writing anywhere else changes nothing:
	// the generator pulls one revision, so a review branch would leave the
	// release waiting for a merge nobody is watching for.
	Branch string `json:"branch"`
	// Registry is where a business line's registry file lives, with {line}
	// standing for the line: "{line}/services.yaml". One file per line, so a
	// mistake is contained to the line it was made in.
	Registry string `json:"registry,omitempty"`
	// LineDimension names the catalog dimension holding the business line, for
	// a setup where it is not the catalog's project. Empty means the project is
	// the line — which is what the project label already groups by, so nothing
	// needs filling in for the ordinary case.
	//
	// Never derived from the service's name: a name carries the line in some
	// business lines and not others, so a rule read off one of them works by
	// accident and fails silently on the rest.
	LineDimension string `json:"lineDimension,omitempty"`
	// Token needs write access to the project, and the branch it writes is
	// usually protected — so the token's role has to be one the protection
	// admits, which is not the same question as its scope.
	Token string `json:"token" secret:"true" boundTo:"BaseURL"`
}

func owner(name, first string) string {
	if name == "" {
		return first
	}
	return name
}

// DefaultRegistryPath is where a line's registry sits when nothing says
// otherwise.
const DefaultRegistryPath = "{line}/services.yaml"

// RegistryPath is the registry file for one business line.
func (a AppsRepo) RegistryPath(line string) string {
	pattern := a.Registry
	if pattern == "" {
		pattern = DefaultRegistryPath
	}
	return strings.ReplaceAll(pattern, "{line}", line)
}

// Host is Provider with the default filled in.
func (a AppsRepo) Host() string {
	if a.Provider == "" {
		return ProviderGitLab
	}
	return a.Provider
}

// Configured reports whether an edit can even be attempted.
func (a AppsRepo) Configured() bool {
	return a.BaseURL != "" && a.Project != "" && a.Token != "" && a.Branch != ""
}

// Repository providers Tide can push to.
const (
	ProviderGitLab = "gitlab"
	ProviderGitea  = "gitea"
)

var Providers = []string{ProviderGitLab, ProviderGitea}

// How Kargo orders the tags it discovers.
const (
	// StrategyLexical suits tags that begin with a sortable timestamp, where
	// dictionary order is chronological.
	StrategyLexical = "Lexical"
	StrategySemVer  = "SemVer"
	// StrategyNewestBuild reads each image's build time, which means one
	// manifest fetch per tag per warehouse — expensive at a few hundred
	// warehouses, and unnecessary when the tag already sorts.
	StrategyNewestBuild = "NewestBuild"
	StrategyDigest      = "Digest"
)

var ImageStrategies = []string{StrategyLexical, StrategySemVer, StrategyNewestBuild, StrategyDigest}

// DefaultTagPattern admits only tags that start with a digit, which leaves
// out "latest", "cache", "main" and branch names. Without it the first
// Lexical discovery would pick whichever of those sorts highest.
const DefaultTagPattern = `^[0-9]`

// DefaultImageName is the literal the deployment repository's generator
// leaves as a manifest's image until a build exists: a marker meaning "no
// image yet", not a convention meant for anybody else. It matters here for a
// mechanical reason only — every overlay renames that literal, so it is the
// entry name kustomize matches on, and a promotion that names anything else
// appends a second entry instead of changing the first. Nobody should have
// to know that to use Tide, hence a default rather than a form field to fill.
const DefaultImageName = "PLACEHOLDER"

// ImageEntry is ImageName with the default applied.
func (p PipelineRepo) ImageEntry() string {
	if p.ImageName == "" {
		return DefaultImageName
	}
	return p.ImageName
}

// Selection is the image strategy and tag filter with the defaults applied.
func (p PipelineRepo) Selection() (strategy, pattern string) {
	strategy, pattern = p.ImageStrategy, p.TagPattern
	if strategy == "" {
		strategy = StrategyLexical
	}
	if pattern == "" {
		pattern = DefaultTagPattern
	}
	return strategy, pattern
}

// Host is Provider with the default filled in.
func (p PipelineRepo) Host() string {
	if p.Provider == "" {
		return ProviderGitLab
	}
	return p.Provider
}

// For is the pipeline repository serving upstream; first is the first
// upstream's name, which an entry without a Name serves. The zero value
// when none does: pushing one site's stages to the other's repository is
// the thing this exists to prevent, so there is no fallback.
func (p PipelineRepo) For(upstream, first string) PipelineRepo {
	if owner(p.Name, first) == upstream {
		p.Others = nil
		return p
	}
	for _, o := range p.Others {
		if o.Name == upstream {
			o.Others = nil
			return o
		}
	}
	return PipelineRepo{}
}

// Configured reports whether a push can even be attempted.
func (p PipelineRepo) Configured() bool {
	return p.BaseURL != "" && p.Project != "" && p.Token != ""
}

func (u Upstreams) Named(name string) (Upstream, bool) {
	for _, it := range u.Items {
		if it.Name == name {
			return it, true
		}
	}
	return Upstream{}, false
}

// Environment is one deployment environment. The order of Environments.Items
// is the promotion chain.
type Environment struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Tier        string `json:"tier"` // rbac.Tier*
	Description string `json:"description"`
	// Upstream serving this environment; empty while not connected.
	Upstream string `json:"upstream"`
	// PromotesFrom names the environment whose verification this one relies
	// on when they live in different Kargo projects (another site): Tide then
	// only lets through images whose digest was verified there. Empty when
	// Kargo itself links the stages, or the environment takes CI builds.
	PromotesFrom string `json:"promotesFrom"`
	// CI decides what a build pipeline's webhook may do here: CIOff refuses
	// it, CINotify only has the new image found, CIApprove leaves the release
	// for a person to confirm, CIAuto starts it without one. An approval rule
	// still applies under CIAuto.
	CI string `json:"ci"`
	// Discover is the id of the CI token Tide acts as when it finds new
	// images in this environment's warehouses itself, for builds whose
	// pipeline cannot reach Tide. What it finds is handled as a pipeline's
	// report would be, under CI. Empty: only pipelines report builds.
	Discover string `json:"discover,omitempty"`
}

// CI modes for Environment.CI. Empty means CIOff: an environment takes CI
// releases only once somebody has said so.
const (
	CIOff = "off"
	// CINotify: a build is only announced. Tide asks Kargo to look for it
	// at once, so the version is there to pick when somebody wants it,
	// rather than after the warehouse's next scheduled look — and nothing
	// is released. For an environment where releasing is a person's
	// decision but waiting a quarter of an hour for a build is not.
	CINotify  = "notify"
	CIApprove = "approve"
	CIAuto    = "auto"
)

var CIModes = []string{CIOff, CINotify, CIApprove, CIAuto}

// CIMode is e.CI with the default filled in.
func (e Environment) CIMode() string {
	if e.CI == "" {
		return CIOff
	}
	return e.CI
}

type Environments struct {
	Items []Environment `json:"items"`
}

func (e Environments) Order() []string {
	out := make([]string, len(e.Items))
	for i, it := range e.Items {
		out[i] = it.Name
	}
	return out
}

func (e Environments) Named(name string) (Environment, bool) {
	for _, it := range e.Items {
		if it.Name == name {
			return it, true
		}
	}
	return Environment{}, false
}

// Catalog says how Argo CD Applications map onto Tide's service catalog.
// Everything is read from Application labels; nothing is hard-coded to one
// organisation's conventions.
type Catalog struct {
	// ServiceLabel, EnvLabel and DomainLabel override the name-based defaults
	// (service = app name minus "-<env>", domain = namespace minus "-<env>").
	ServiceLabel string `json:"serviceLabel"`
	EnvLabel     string `json:"envLabel"`
	DomainLabel  string `json:"domainLabel"`
	// ProjectLabel groups domains into projects; without it the Kargo project
	// managing the Application is used. Batch releases stay within a project.
	ProjectLabel string `json:"projectLabel"`
	// Dimensions become filters on the services page, e.g. type or tier.
	Dimensions []Dimension `json:"dimensions"`
	// BatchDimension names the dimension (by key) that batch releases must
	// not mix, e.g. "role". Its configured value order is the required order:
	// a later value waits until earlier values have nothing in flight.
	BatchDimension string `json:"batchDimension"`
}

type Dimension struct {
	Key   string `json:"key"`   // URL-safe id, e.g. "role"
	Name  string `json:"name"`  // shown to people, e.g. "kind"
	Label string `json:"label"` // Application label to read, e.g. "example.com/role"
	// Values fixes order and display names; values found on Applications but
	// not listed here still show up, after these, under their raw value.
	Values []DimensionValue `json:"values"`
}

// Dimension returns the dimension with key, if configured.
func (c Catalog) Dimension(key string) (Dimension, bool) {
	for _, d := range c.Dimensions {
		if d.Key == key {
			return d, true
		}
	}
	return Dimension{}, false
}

// ValueName is the display name of v, or v itself.
func (d Dimension) ValueName(v string) string {
	for _, x := range d.Values {
		if x.Value == v && x.Name != "" {
			return x.Name
		}
	}
	return v
}

// Rank is v's position in the configured order, or -1 when not configured.
func (d Dimension) Rank(v string) int {
	for i, x := range d.Values {
		if x.Value == v {
			return i
		}
	}
	return -1
}

type DimensionValue struct {
	Value string `json:"value"`
	Name  string `json:"name"`
}

func DefaultCatalog() Catalog {
	return Catalog{ServiceLabel: "tide.io/service", EnvLabel: "tide.io/env", DomainLabel: "tide.io/domain", ProjectLabel: "tide.io/project", Dimensions: []Dimension{}}
}

type Notify struct {
	Channels []Channel    `json:"channels"`
	Rules    []NotifyRule `json:"rules"`
}

// dropUnused forgets the Kargo credential of an upstream whose Kargo was
// removed. A blank token means "keep" to Save, so without this the old token
// would stay stored, encrypted and unused, after its address was cleared.
func (u *Upstreams) dropUnused() {
	for i := range u.Items {
		if !u.Items[i].HasKargo() {
			u.Items[i].KargoToken = ""
			u.Items[i].KargoExpires = ""
		}
	}
}

// dropUnused clears what a channel's kind does not use. Keeping secrets
// would otherwise carry a URL saved on a Telegram channel forward for good,
// with nothing able to send it back empty.
func (n *Notify) dropUnused() {
	for i := range n.Channels {
		if n.Channels[i].Kind == "telegram" {
			n.Channels[i].URL = ""
		}
	}
}

type Channel struct {
	Name string `json:"name"`
	Kind string `json:"kind"` // lark / teams / webhook / telegram
	// URL is where lark, teams and webhook channels post. A telegram channel
	// has none: it always posts to the Bot API.
	URL string `json:"url" secret:"true"`
	// Secret is the Lark signing secret (optional) or the Telegram bot
	// token (required).
	Secret string `json:"secret" secret:"true" boundTo:"URL"`
	// ChatID and ThreadID say where a telegram channel posts: a numeric
	// chat id or @channelname, and optionally a forum topic in it.
	ChatID   string `json:"chatId,omitempty"`
	ThreadID int64  `json:"threadId,omitempty"`
	Enabled  bool   `json:"enabled"`
}

// TelegramToken is a bot token as BotFather issues it. Checked because it
// becomes part of the request path: nothing else may.
var TelegramToken = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{20,64}$`)

// TelegramChat is a numeric chat id (negative for groups) or @channelname.
var TelegramChat = regexp.MustCompile(`^(-?[1-9][0-9]{0,19}|@[A-Za-z][A-Za-z0-9_]{4,31})$`)

type NotifyRule struct {
	Name     string   `json:"name"`
	Enabled  bool     `json:"enabled"`
	Envs     []string `json:"envs"`   // env selectors: "*", "tier:<tier>", "<env>"
	Events   []string `json:"events"` // release.started / succeeded / failed / cancelled
	Channels []string `json:"channels"`
	// Services narrows a rule to some of them, as exact names or "cart-*"
	// globs. Empty means every service, which is what every rule written
	// before this field existed meant.
	Services []string `json:"services,omitempty"`
	// NoMention turns off mentioning people in the messages this rule
	// sends. Off by default: a rule written before the switch existed
	// mentions, as every rule does unless told not to.
	NoMention bool `json:"noMention,omitempty"`
}

func DefaultNotify() Notify { return Notify{Channels: []Channel{}, Rules: []NotifyRule{}} }

// Security is sign-in protection and session lifetime.
type Security struct {
	// SessionTTLMinutes is how long a session stays valid without being
	// used; each request pushes it out again.
	SessionTTLMinutes int `json:"sessionTtlMinutes"`
	// SessionMaxHours caps how long one sign-in can last however busy it is.
	// Without it, renewing on use would mean a tab left open never expires —
	// several pages poll on a timer, so "in use" would not need a person.
	SessionMaxHours          int  `json:"sessionMaxHours"`
	LoginWindowMinutes       int  `json:"loginWindowMinutes"`
	CaptchaAfterUserFailures int  `json:"captchaAfterUserFailures"`
	CaptchaAfterIPFailures   int  `json:"captchaAfterIpFailures"`
	LockAfterUserFailures    int  `json:"lockAfterUserFailures"`
	LockAfterIPFailures      int  `json:"lockAfterIpFailures"`
	LocalLoginAdminsOnly     bool `json:"localLoginAdminsOnly"`
}

func DefaultSecurity() Security {
	return Security{SessionTTLMinutes: 60, SessionMaxHours: 12, LoginWindowMinutes: 15, CaptchaAfterUserFailures: 3, CaptchaAfterIPFailures: 5,
		LockAfterUserFailures: 10, LockAfterIPFailures: 30}
}

// ReleasePolicy tunes the release flow. ConfirmReadSeconds can only be raised
// above the product minimum (MinConfirmReadSeconds).
type ReleasePolicy struct {
	ConfirmReadSeconds    int `json:"confirmReadSeconds"`
	ConfirmTTLMinutes     int `json:"confirmTtlMinutes"`
	ExecuteTimeoutMinutes int `json:"executeTimeoutMinutes"`
	// SwitchTimeoutMinutes is how long a blue-green or canary rollout may wait
	// for a person to let it continue. Past it the rollout is aborted: that
	// only ever sends traffic back to the version already running, and a wait
	// nobody is attending to holds two copies of the service and blocks its
	// next release.
	SwitchTimeoutMinutes int    `json:"switchTimeoutMinutes"`
	MinSoakMinutes       int    `json:"minSoakMinutes"`   // a candidate that ran upstream shorter than this is flagged
	MultiVersionJump     int    `json:"multiVersionJump"` // flag when the target is more than this many builds ahead
	JiraBaseURL          string `json:"jiraBaseUrl"`
	// JiraRequired selects the environments where a Jira ticket is mandatory
	// ("*", "tier:<tier>", env names). Empty: optional everywhere.
	// SoakEnforced / VersionJumpEnforced select the environments where the
	// minSoakMinutes / multiVersionJump thresholds block a release instead of
	// only being highlighted on the confirmation sheet. Same selector syntax.
	// Approvals: the first rule whose envs match the release's environment
	// sends a confirmed release to approval before it executes.
	Approvals           []ApprovalPolicy `json:"approvals"`
	SoakEnforced        []string         `json:"soakEnforced"`
	VersionJumpEnforced []string         `json:"versionJumpEnforced"`
	// ConfigDriftEnforced selects the environments where an upgrade is
	// refused while the Application has unsynced git changes, unless the
	// creator explicitly sends them along (withConfig).
	ConfigDriftEnforced []string `json:"configDriftEnforced"`
	JiraRequired        []string `json:"jiraRequired"`
	// ReasonRequired selects the environments where a reason is mandatory.
	ReasonRequired []string `json:"reasonRequired"`
	JiraProjects   []string `json:"jiraProjects"` // allowed project keys; empty = any
	Freezes        []Freeze `json:"freezes"`
}

type Freeze struct {
	Name     string    `json:"name"`
	Envs     []string  `json:"envs"`
	StartsAt time.Time `json:"startsAt"`
	EndsAt   time.Time `json:"endsAt"`
	Reason   string    `json:"reason"`
}

func DefaultReleasePolicy() ReleasePolicy {
	return ReleasePolicy{ConfirmReadSeconds: 10, ConfirmTTLMinutes: 10, ExecuteTimeoutMinutes: 15, SwitchTimeoutMinutes: DefaultSwitchTimeoutMinutes, MinSoakMinutes: 30,
		MultiVersionJump: 3, Approvals: []ApprovalPolicy{}, SoakEnforced: []string{}, VersionJumpEnforced: []string{}, ConfigDriftEnforced: []string{}, JiraRequired: []string{"tier:production"}, ReasonRequired: []string{"*"}, JiraProjects: []string{}, Freezes: []Freeze{}}
}

func (p ReleasePolicy) ConfirmRead() time.Duration {
	return time.Duration(max(p.ConfirmReadSeconds, MinConfirmReadSeconds)) * time.Second
}

func (p ReleasePolicy) ConfirmTTL() time.Duration {
	return time.Duration(p.ConfirmTTLMinutes) * time.Minute
}

func (p ReleasePolicy) ExecuteTimeout() time.Duration {
	return time.Duration(p.ExecuteTimeoutMinutes) * time.Minute
}

// DefaultSwitchTimeoutMinutes is a day: long enough to wait overnight for the
// person who started it, short enough that a forgotten wait does not linger.
const DefaultSwitchTimeoutMinutes = 1440

// SwitchTimeout is SwitchTimeoutMinutes with the default for a policy saved
// before the setting existed.
func (p ReleasePolicy) SwitchTimeout() time.Duration {
	if p.SwitchTimeoutMinutes <= 0 {
		return DefaultSwitchTimeoutMinutes * time.Minute
	}
	return time.Duration(p.SwitchTimeoutMinutes) * time.Minute
}

// MinConfirmReadSeconds is a product boundary, not a setting.
//
// Three seconds is what is left once the confirmation sheet lists every
// change and the creator has already read it while building the release; the
// wait only has to stop a click that lands before the sheet has rendered.
const MinConfirmReadSeconds = 3

// ActiveFreezes returns the freezes in effect at t.
func (p ReleasePolicy) ActiveFreezes(t time.Time) []Freeze {
	out := []Freeze{}
	for _, f := range p.Freezes {
		if !t.Before(f.StartsAt) && t.Before(f.EndsAt) {
			out = append(out, f)
		}
	}
	return out
}

type Announcement struct {
	Enabled bool   `json:"enabled"`
	Level   string `json:"level"` // info / warning
	Text    string `json:"text"`
}

type System struct {
	SiteName string `json:"siteName"`
	// BaseURL is the externally visible Tide URL, used in notification links.
	BaseURL      string       `json:"baseUrl"`
	Announcement Announcement `json:"announcement"`
}

func DefaultSystem() System {
	return System{SiteName: "Tide", Announcement: Announcement{Level: "info"}}
}

const (
	SectionOIDC         = "oidc"
	SectionUpstreams    = "upstreams"
	SectionEnvironments = "environments"
	SectionSecurity     = "security"
	SectionRelease      = "release"
	SectionCatalog      = "catalog"
	SectionNotify       = "notify"
	SectionSystem       = "system"
	SectionSetup        = "setup"
	SectionPipelineRepo = "pipeline"
	SectionAppsRepo     = "apps"
)

var ErrNotConfigured = errors.New("not configured")

// Masked is what the API returns in place of a stored secret, and what a
// client sends back to mean "keep the current value". What a secret is for is
// part of that value: see keepSecrets.
const Masked = "••••••"

type Store struct {
	PG  *pg.Store
	Box *crypto.Box

	mu sync.RWMutex
	// cache holds decoded sections, and gen the cache_generation counter they
	// were read at. Another replica saving settings bumps that counter in the
	// same transaction, so the next read here sees a newer number and starts
	// over. Without it this cache had no expiry at all: a replica that missed
	// a change kept the old settings until the process restarted, which meant
	// a change freeze or a permission change could go unenforced on one pod.
	cache map[string]json.RawMessage
	gen   int64
}

// Invalidate drops this replica's copy. It is the local half of a change;
// the other replicas are reached through the generation counter.
func (s *Store) Invalidate() {
	s.mu.Lock()
	s.cache, s.gen = nil, 0
	s.mu.Unlock()
}

// Load decrypts section into v (a pointer). ErrNotConfigured when absent.
func (s *Store) Load(ctx context.Context, section string, v any) error {
	gen, err := s.PG.Cache.Generation(ctx, pg.ScopeSettings)
	if err != nil {
		return err
	}
	s.mu.RLock()
	raw, ok := s.cache[section]
	stale := s.gen != gen
	s.mu.RUnlock()
	if !ok || stale {
		b, err := s.PG.Settings.Get(ctx, section)
		if err != nil {
			return err
		}
		if b == nil {
			return ErrNotConfigured
		}
		raw = b
		s.mu.Lock()
		if s.gen != gen {
			// Everything cached describes an older world, not just this section.
			s.cache, s.gen = map[string]json.RawMessage{}, gen
		}
		if s.cache == nil {
			s.cache = map[string]json.RawMessage{}
		}
		s.cache[section] = raw
		s.mu.Unlock()
	}
	return s.decode(raw, v)
}

// LoadForUpdate is Load inside tx, past the cache and under the row lock Save
// takes: what it returns is what the save in the same transaction replaces.
func (s *Store) LoadForUpdate(ctx context.Context, tx *pg.Store, section string, v any) error {
	raw, err := tx.Settings.GetForUpdate(ctx, section)
	if err != nil {
		return err
	}
	if raw == nil {
		return ErrNotConfigured
	}
	return s.decode(raw, v)
}

func (s *Store) decode(raw []byte, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return err
	}
	return walkSecrets(reflect.ValueOf(v), s.Box.Decrypt)
}

// Save stores next (a pointer) inside tx and audits the change. It reads the
// current value under a row lock, keeps secrets the client sent back as
// Masked or empty, encrypts secrets, and records before/after with secrets
// redacted. A Masked secret it may not keep fails the save with
// validate.Errors: whatever was checked before, this is the check that counts.
func (s *Store) Save(ctx context.Context, tx *pg.Store, actor audit.Actor, section string, next any) error {
	prevRaw, err := tx.Settings.GetForUpdate(ctx, section)
	if err != nil {
		return err
	}
	var prev any
	if prevRaw != nil {
		prev = reflect.New(reflect.TypeOf(next).Elem()).Interface()
		if err := s.decode(prevRaw, prev); err != nil {
			return err
		}
	}
	if err := validate.Collect(keepSecrets(reflect.ValueOf(next), reflect.ValueOf(prev)).refused...); err != nil {
		return err
	}
	if n, ok := next.(*Notify); ok {
		n.dropUnused()
	}
	if u, ok := next.(*Upstreams); ok {
		u.dropUnused()
	}
	changed := diffSecrets(reflect.ValueOf(next), reflect.ValueOf(prev), "")
	enc := deepCopy(next)
	if err := walkSecrets(reflect.ValueOf(enc), s.Box.Encrypt); err != nil {
		return err
	}
	b, err := json.Marshal(enc)
	if err != nil {
		return err
	}
	if err := tx.Settings.Put(ctx, section, b, actor.Sub); err != nil {
		return err
	}
	// Inside the caller's transaction: the counter and the row commit
	// together, so no replica can read one without the other.
	if err := tx.Cache.Bump(ctx, pg.ScopeSettings); err != nil {
		return err
	}
	s.Invalidate()
	var before map[string]any
	if prev != nil {
		before = Redacted(prev)
	}
	return tx.Audit.Write(ctx, actor, "settings.update", section, "", map[string]any{
		"before": before, "after": Redacted(next), "secretsChanged": changed,
	})
}

// Redacted returns v as a generic map with every secret masked.
func Redacted(v any) map[string]any {
	cp := deepCopy(v)
	_ = walkSecrets(reflect.ValueOf(cp), func(s string) (string, error) {
		if s == "" {
			return "", nil
		}
		return Masked, nil
	})
	b, _ := json.Marshal(cp)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func deepCopy(v any) any {
	b, _ := json.Marshal(v)
	cp := reflect.New(reflect.TypeOf(v).Elem()).Interface()
	_ = json.Unmarshal(b, cp)
	return cp
}

func walkSecrets(v reflect.Value, fn func(string) (string, error)) error {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return nil
		}
		return walkSecrets(v.Elem(), fn)
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			f := v.Field(i)
			if t.Field(i).Tag.Get("secret") == "true" && f.Kind() == reflect.String {
				out, err := fn(f.String())
				if err != nil {
					return err
				}
				f.SetString(out)
				continue
			}
			if err := walkSecrets(f, fn); err != nil {
				return err
			}
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			if err := walkSecrets(v.Index(i), fn); err != nil {
				return err
			}
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			elem := reflect.New(v.Type().Elem()).Elem()
			elem.Set(v.MapIndex(k))
			if err := walkSecrets(elem, fn); err != nil {
				return err
			}
			v.SetMapIndex(k, elem)
		}
	}
	return nil
}

// Unmask fills in the secrets a caller left masked or empty, from what is
// already stored, and refuses with validate.Errors a mask it may not fill in.
//
// Save does this too, but a caller that wants to *use* a secret before saving
// — to check the credentials actually work, say — needs it earlier: the mask
// is not a password, and checking with it fails as surely as a wrong one.
func (s *Store) Unmask(ctx context.Context, section string, next any) error {
	_, err := s.Borrow(ctx, section, next)
	return err
}

// Borrow is Unmask for a caller that goes on to Save. giveBack masks again
// what was filled in, so that Save decides on it anew, under the row lock:
// checking credentials takes a while, and the stored ones may have moved to
// another address or been replaced by then.
func (s *Store) Borrow(ctx context.Context, section string, next any) (giveBack func(), err error) {
	prev := reflect.New(reflect.TypeOf(next).Elem()).Interface()
	if err := s.Load(ctx, section, prev); err != nil {
		if !errors.Is(err, ErrNotConfigured) {
			return nil, err
		}
		prev = nil
	}
	k := keepSecrets(reflect.ValueOf(next), reflect.ValueOf(prev))
	return func() {
		for _, f := range k.filled {
			f.SetString(Masked)
		}
	}, validate.Collect(k.refused...)
}

// kept is what keepSecrets did.
type kept struct {
	filled  []reflect.Value        // fields given a stored secret
	refused []*validate.FieldError // masks with no stored secret to stand for
}

// keepSecrets copies secrets from prev where next has Masked or "". Slice
// items are matched by their Name field. prev may be the zero Value.
//
// A stored secret is kept only for what it was stored for, which its boundTo
// tag lists: sent anywhere else it would be handed to whoever wrote the new
// address, who may never have been allowed to see it. Addresses are compared
// as text on purpose; telling whether two spellings are one host is where such
// checks go wrong, and typing the secret again costs little. A secret that
// may not be kept is refused when it came masked, and left empty when empty.
func keepSecrets(next, prev reflect.Value) kept {
	var k kept
	k.walk(next, prev, "", "s.reenterNotStored")
	return k
}

// walk uses missing to refuse a mask where prev has no counterpart.
func (k *kept) walk(next, prev reflect.Value, path string, missing i18n.Key) {
	for next.Kind() == reflect.Pointer {
		if next.IsNil() {
			return
		}
		next = next.Elem()
		if prev.Kind() == reflect.Pointer {
			prev = prev.Elem() // the zero Value when nil
		}
	}
	switch next.Kind() {
	case reflect.Struct:
		t := next.Type()
		for i := 0; i < next.NumField(); i++ {
			if !t.Field(i).IsExported() {
				continue
			}
			f := next.Field(i)
			name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
			if t.Field(i).Tag.Get("secret") == "true" && f.Kind() == reflect.String {
				k.secret(next, prev, i, path+name, missing)
				continue
			}
			var p reflect.Value
			if prev.IsValid() {
				p = prev.Field(i)
			}
			k.walk(f, p, path+name+".", missing)
		}
	case reflect.Slice:
		for i := 0; i < next.Len(); i++ {
			n, why := next.Index(i), i18n.Key("s.reenterNotStored")
			p, ok := matchElem(n, prev)
			if !ok && p.IsValid() {
				p, why = reflect.Value{}, "s.reenterAfterKind"
			}
			k.walk(n, p, path+strconv.Itoa(i)+".", why)
		}
	}
}

func (k *kept) secret(next, prev reflect.Value, i int, path string, missing i18n.Key) {
	f := next.Field(i)
	if f.String() != Masked && f.String() != "" {
		return
	}
	bound := next.Type().Field(i).Tag.Get("boundTo")
	why := missing
	if prev.IsValid() {
		if why = moved(next, prev, bound); why == "" {
			f.SetString(prev.Field(i).String())
			if f.String() != "" {
				k.filled = append(k.filled, f)
			}
			return
		}
	}
	switch {
	case f.String() == "":
	case addressGone(next, bound):
		// Nothing left to send it to: forgotten, not asked for again.
		f.SetString("")
	default:
		k.refused = append(k.refused, validate.FieldKey(path, why))
	}
}

// moved says why a secret bound to these fields may not go from prev to next,
// or "" when it may. A flag only matters when it is turned on: those bound to
// are the ones that take a protection away.
func moved(next, prev reflect.Value, bound string) i18n.Key {
	for name := range strings.SplitSeq(bound, ",") {
		if name == "" {
			continue
		}
		n, p := next.FieldByName(name), prev.FieldByName(name)
		switch {
		case n.Kind() == reflect.Bool:
			if n.Bool() && !p.Bool() {
				return "s.reenterAfterTLS"
			}
		case strings.TrimSpace(n.String()) != strings.TrimSpace(p.String()):
			return "s.reenterAfterAddress"
		}
	}
	return ""
}

// addressGone reports whether an address the secret is bound to was cleared.
// One that is itself a secret does not count: empty, it means the stored one.
func addressGone(next reflect.Value, bound string) bool {
	for name := range strings.SplitSeq(bound, ",") {
		f, ok := next.Type().FieldByName(name)
		if ok && f.Type.Kind() == reflect.String && f.Tag.Get("secret") != "true" && strings.TrimSpace(next.FieldByName(name).String()) == "" {
			return true
		}
	}
	return false
}

// matchElem finds n's counterpart in prev by name. One of another kind is
// returned with false: it is there, but nothing of it carries over.
func matchElem(n reflect.Value, prev reflect.Value) (reflect.Value, bool) {
	if n.Kind() == reflect.Struct && prev.IsValid() {
		if nf := n.FieldByName("Name"); nf.IsValid() {
			for j := 0; j < prev.Len(); j++ {
				if strings.TrimSpace(prev.Index(j).FieldByName("Name").String()) == strings.TrimSpace(nf.String()) {
					// Same name, other kind (a notification channel turned
					// from Lark into Telegram): what it stored was the other
					// kind's credential and is not this one's to keep.
					if kf := n.FieldByName("Kind"); kf.IsValid() && kf.Kind() == reflect.String &&
						prev.Index(j).FieldByName("Kind").String() != kf.String() {
						return prev.Index(j), false
					}
					return prev.Index(j), true
				}
			}
			return reflect.Value{}, false
		}
	}
	return reflect.Value{}, false
}

func diffSecrets(next, prev reflect.Value, path string) []string {
	var out []string
	for next.Kind() == reflect.Pointer {
		if next.IsNil() {
			return nil
		}
		next = next.Elem()
		if prev.IsValid() && prev.Kind() == reflect.Pointer {
			if prev.IsNil() {
				prev = reflect.Value{}
			} else {
				prev = prev.Elem()
			}
		}
	}
	switch next.Kind() {
	case reflect.Struct:
		t := next.Type()
		for i := 0; i < next.NumField(); i++ {
			name := t.Field(i).Tag.Get("json")
			name, _, _ = strings.Cut(name, ",")
			var pf reflect.Value
			if prev.IsValid() {
				pf = prev.Field(i)
			}
			if t.Field(i).Tag.Get("secret") == "true" {
				old := ""
				if pf.IsValid() {
					old = pf.String()
				}
				if next.Field(i).String() != old {
					out = append(out, path+name)
				}
				continue
			}
			out = append(out, diffSecrets(next.Field(i), pf, path+name+".")...)
		}
	case reflect.Slice:
		for i := 0; i < next.Len(); i++ {
			n := next.Index(i)
			p := reflect.Value{}
			if prev.IsValid() {
				if m, ok := matchElem(n, prev); ok {
					p = m
				}
			}
			label := path
			if n.Kind() == reflect.Struct && n.FieldByName("Name").IsValid() {
				label += n.FieldByName("Name").String() + "."
			}
			out = append(out, diffSecrets(n, p, label)...)
		}
	}
	return out
}

// ApprovalPolicy is an approval rule and the environments it applies to.
type ApprovalPolicy struct {
	Envs []string `json:"envs"` // environment selectors
	// Projects and Types narrow the rule to services of these projects /
	// batch-dimension values; empty or "*" means all.
	Projects []string `json:"projects"`
	Types    []string `json:"types"`
	release.ApprovalRule
}

// specificity ranks matching rules: a project beats a type beats neither.
func (a ApprovalPolicy) specificity() int {
	n := 0
	if !rbac.ScopeMatches(a.Projects, "") {
		n += 2
	}
	if !rbac.ScopeMatches(a.Types, "") {
		n++
	}
	return n
}

// ApprovalFor returns the rule for a service of project / type in an
// environment, or nil when its releases need no approval. The most specific
// matching rule wins; among equally specific ones, the first.
func (p ReleasePolicy) ApprovalFor(env, tier, project, typ string) *release.ApprovalRule {
	best, score := -1, -1
	for i, a := range p.Approvals {
		if rbac.EnvMatches(a.Envs, env, tier) && rbac.ScopeMatches(a.Projects, project) && rbac.ScopeMatches(a.Types, typ) && a.specificity() > score {
			best, score = i, a.specificity()
		}
	}
	if best < 0 {
		return nil
	}
	r := p.Approvals[best].ApprovalRule
	return &r
}
