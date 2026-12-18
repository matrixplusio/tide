package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"tide/internal/audit"
	"tide/internal/ci"
	"tide/internal/release"
	"tide/internal/server/api/errcode"
	"tide/internal/server/api/respond"
	"tide/internal/store/pg"
	"tide/internal/upstream/repo"
	"tide/internal/validate"
)

var (
	reImageRef   = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]{0,252}$`)
	reCommitSHA  = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	reIdemKey    = regexp.MustCompile(`^[A-Za-z0-9._:@/-]{1,200}$`)
	reTokenID    = regexp.MustCompile(`^[0-9a-f-]{36}$`)
	ciActorRe    = regexp.MustCompile(`^[^\x00-\x1f]{0,100}$`)
	intakeStates = []string{pg.IntakeWaiting, pg.IntakeReleased, pg.IntakeFailed, pg.IntakeExpired, pg.IntakeBuildFailed, pg.IntakeRejected, pg.IntakeReady}
)

type ciReleaseReq struct {
	// Status is "succeeded" or "failed". Absent means succeeded: a pipeline
	// written before this field existed only ever reported the one outcome,
	// and must keep working unchanged.
	Status  string `json:"status" binding:"max=16" label:"status"`
	Service string `json:"service" binding:"required,max=253" label:"service"`
	Env     string `json:"env" binding:"required,max=32" label:"env"`
	// Digest is required for a build that succeeded and meaningless for one
	// that did not, so the rule is in Check rather than in a binding tag.
	Digest string `json:"digest" binding:"max=200" label:"digest"`
	Image  string `json:"image" binding:"max=253" label:"image"`
	Commit string `json:"commit" binding:"max=64" label:"commit"`
	// Stage is which job this is about: compile / package / notify.
	Stage    string `json:"stage" binding:"max=32" label:"stage"`
	Pipeline string `json:"pipeline" binding:"max=500" label:"pipeline"`
	// Repo is the source repository the image was built from ($CI_PROJECT_URL).
	// Optional, and older pipeline components do not send it.
	Repo string `json:"repo" binding:"max=500" label:"repo"`
	// Commits is the last of the history behind the build, newest first.
	// Capped rather than refused: a pipeline that sends more is trimmed to
	// what the page would show anyway.
	Commits    []ciCommitReq `json:"commits" binding:"max=200,dive" label:"commits"`
	Actor      string        `json:"actor" binding:"max=100" label:"ciActor"`
	JiraTicket string        `json:"jiraTicket" binding:"max=64" label:"jira"`
	Reason     string        `json:"reason" binding:"max=2000" label:"reason"`
	// Error is the failing job's last lines. Kept short enough to read in a
	// chat message; a pipeline with more to say has a link.
	Error string `json:"error" binding:"max=4000" label:"error"`
	// Warning is a build that worked and could not hand over: no token, no
	// digest. It still counts as succeeded.
	Warning string `json:"warning" binding:"max=1000" label:"warning"`
}

type ciCommitReq struct {
	ID     string `json:"id" binding:"required,max=64"`
	Title  string `json:"title" binding:"max=200"`
	Author string `json:"author" binding:"max=100"`
	At     string `json:"at" binding:"max=40"`
}

// CI statuses. Anything else is refused rather than guessed at: a typo that
// silently meant "succeeded" would start a deployment nobody asked for.
const (
	ciSucceeded = "succeeded"
	ciFailed    = "failed"
)

var ciStageRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

func (r *ciReleaseReq) failed() bool { return r.Status == ciFailed }

func (r *ciReleaseReq) Normalize() {
	trim(&r.Service, &r.Env, &r.Digest, &r.Image, &r.Commit, &r.Stage, &r.Pipeline, &r.Repo, &r.Actor,
		&r.JiraTicket, &r.Reason, &r.Error, &r.Warning)
	r.Status, r.Stage = strings.ToLower(r.Status), strings.ToLower(r.Stage)
	if r.Status == "" {
		r.Status = ciSucceeded
	}
	r.JiraTicket = strings.ToUpper(r.JiraTicket)
	// A pipeline usually has the repository and tag to hand but not always
	// the digest on its own; "repo@sha256:..." is accepted and split here.
	if _, d, ok := strings.Cut(r.Digest, "@"); ok {
		r.Digest = d
	}
	r.Digest = strings.ToLower(r.Digest)
}

func (r *ciReleaseReq) Check() error {
	errs := []*validate.FieldError{}
	if !reDNSName.MatchString(r.Service) {
		errs = append(errs, validate.FieldKey("service", "r.serviceFormat"))
	}
	if !reEnv.MatchString(r.Env) {
		errs = append(errs, validate.FieldKey("env", "r.envFormat"))
	}
	if r.Status != ciSucceeded && r.Status != ciFailed {
		errs = append(errs, validate.FieldKey("status", "ci.statusFormat"))
	}
	// A failed build has nothing to report an image for. Demanding one would
	// make the common case — the build died before the push — unreportable.
	switch {
	case r.failed():
		if r.Digest != "" && !reDigest.MatchString(r.Digest) {
			errs = append(errs, validate.FieldKey("digest", "r.digestFormat"))
		}
	case !reDigest.MatchString(r.Digest):
		errs = append(errs, validate.FieldKey("digest", "r.digestFormat"))
	}
	if r.Stage != "" && !ciStageRe.MatchString(r.Stage) {
		errs = append(errs, validate.FieldKey("stage", "ci.stageFormat"))
	}
	if r.Image != "" && !reImageRef.MatchString(r.Image) {
		errs = append(errs, validate.FieldKey("image", "ci.imageFormat"))
	}
	if r.Commit != "" && !reCommitSHA.MatchString(r.Commit) {
		errs = append(errs, validate.FieldKey("commit", "ci.commitFormat"))
	}
	errs = append(errs, validate.HTTPURL("pipeline", r.Pipeline, false, validate.AnyURL))
	errs = append(errs, validate.HTTPURL("repo", r.Repo, false, validate.AnyURL))
	for i, c := range r.Commits {
		if !reCommitSHA.MatchString(c.ID) {
			errs = append(errs, validate.FieldKey(fmt.Sprintf("commits.%d.id", i), "ci.commitFormat"))
			break
		}
	}
	if !ciActorRe.MatchString(r.Actor) {
		errs = append(errs, validate.FieldKey("actor", "ci.actorFormat"))
	}
	if r.JiraTicket != "" && !release.ValidJira(r.JiraTicket) {
		errs = append(errs, validate.FieldKey("jiraTicket", "r.jiraFormat"))
	}
	return validate.Collect(errs...)
}

// ciToken authenticates a build pipeline. It is deliberately separate from
// the session middleware: a token is not a person, may not browse anything,
// and can only reach the endpoints registered behind this.
func (a *API) ciToken(c *gin.Context) {
	plain := ci.BearerToken(c.GetHeader("Authorization"))
	if plain == "" {
		respond.FailCode(c, errcode.Unauthorized, "")
		c.Abort()
		return
	}
	token, err := a.PG.CI.TokenByHash(c.Request.Context(), ci.HashToken(plain))
	if err != nil {
		if !errors.Is(err, pg.ErrCITokenUnknown) {
			respond.Fail(c, err)
			c.Abort()
			return
		}
		// Unknown and revoked are the same answer: a caller learns only that
		// this token does not work.
		zap.L().Warn("ci: token rejected", zap.String("request_id", c.GetString("request_id")),
			zap.String("client_ip", c.ClientIP()))
		respond.FailCode(c, errcode.CITokenInvalid, "")
		c.Abort()
		return
	}
	if err := a.PG.CI.TouchToken(c.Request.Context(), token.ID); err != nil {
		// Recording the use is bookkeeping; it must not refuse a good token.
		zap.L().Warn("ci: touching token failed", zap.String("token_id", token.ID), zap.Error(err))
	}
	c.Set(ctxCIToken, token)
	c.Set("user_id", "ci:"+token.ID)
	c.Next()
}

func ciTokenOf(c *gin.Context) *pg.CIToken {
	v, _ := c.Get(ctxCIToken)
	t, _ := v.(*pg.CIToken)
	return t
}

// ciRelease is what a pipeline calls after pushing an image. It records the
// notification and returns; it does not wait for the release, because the
// freight may be minutes away and the pipeline is holding a runner open.
func (a *API) ciRelease(c *gin.Context) {
	var req ciReleaseReq
	if err := bindJSON(c, &req); err != nil {
		respond.Fail(c, err)
		return
	}
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if key != "" && !reIdemKey.MatchString(key) {
		respond.Fail(c, errcode.Invalid(errcode.FieldError{Field: "Idempotency-Key", Key: "ci.keyFormat"}))
		return
	}
	token := ciTokenOf(c)
	intake, accepted, err := a.CI.Accept(c.Request.Context(), token, ci.Request{
		Service: req.Service, Env: req.Env, Image: req.Image, Digest: req.Digest, Commit: req.Commit,
		Stage: req.Stage, Pipeline: req.Pipeline, Repo: req.Repo, Commits: req.commits(), Actor: req.Actor, JiraTicket: req.JiraTicket,
		Reason: req.Reason, Key: key, Failed: req.failed(), Detail: req.Error, Warning: req.Warning,
	})
	if err != nil {
		// A refusal that was written down says where: the record is what
		// somebody looks at to see why the build went nowhere.
		if intake != nil {
			err = errcode.From(err).WithData(gin.H{"intakeId": intake.ID})
		}
		respond.Fail(c, err)
		return
	}
	// A failed build is already over: there is no freight to look for and no
	// release to make. It was recorded and announced inside Accept.
	if accepted && !req.failed() {
		// Nudge only. Turning the intake into a release is the worker's job,
		// and the worker runs on one replica because a lock says so.
		//
		// This used to make the pass here as well, to save waiting for the
		// next tick. But this runs on whichever replica the pipeline happened
		// to reach, which is not the replica holding that lock: both then
		// walked the same waiting intake and each created a release for it.
		// Only one can claim the target, so the other was left as a draft
		// beside a real release for the same service a second earlier.
		//
		// What is lost is a few seconds. The pipeline is not waiting for any
		// of this — it has its answer already.
		ctx := withoutRequest(c)
		// A copy, because the goroutine outlives this handler.
		waiting := *intake
		go a.CI.Nudge(ctx, waiting)
	}
	respond.OK(c, ciIntakeView{CIIntake: intake, Accepted: accepted})
}

// ciIntakeView adds whether this call created the intake; a retried pipeline
// gets Accepted=false and the original intake, which is what makes re-running
// a job safe.
type ciIntakeView struct {
	*pg.CIIntake
	Accepted bool `json:"accepted"`
}

func (a *API) listCIIntakes(c *gin.Context) {
	p := newParams(c)
	f := pg.IntakeFilter{Status: p.enum("status", intakeStates), Service: p.text("service", 128), Env: p.text("env", 64)}
	page, size := p.page()
	if err := p.err(); err != nil {
		respond.Fail(c, err)
		return
	}
	items, total, err := a.PG.CI.ListIntakes(c.Request.Context(), f, page, size)
	if err != nil {
		respond.Fail(c, err)
		return
	}
	respond.Page(c, items, total, page, size)
}

func (a *API) listCITokens(c *gin.Context) {
	list, err := a.PG.CI.ListTokens(c.Request.Context())
	if err != nil {
		respond.Fail(c, err)
		return
	}
	respond.OK(c, gin.H{"items": list})
}

type createCITokenReq struct {
	Name string `json:"name" binding:"required,max=64" label:"name"`
}

func (r *createCITokenReq) Normalize() { trim(&r.Name) }

// createCIToken mints a token and returns it once. Tide stores only the hash,
// so there is no second chance to read it: a lost token is replaced.
func (a *API) createCIToken(c *gin.Context) {
	var req createCITokenReq
	if err := bindJSON(c, &req); err != nil {
		respond.Fail(c, err)
		return
	}
	plain, hash, prefix, err := ci.NewToken()
	if err != nil {
		respond.Fail(c, err)
		return
	}
	u := currentUser(c)
	token := pg.CIToken{ID: uuid.NewString(), Name: req.Name, Prefix: prefix, CreatedBy: u.Sub, CreatedByName: u.Name}
	if err := a.PG.CI.CreateToken(c.Request.Context(), token, hash); err != nil {
		respond.Fail(c, err)
		return
	}
	_ = a.PG.Audit.Write(c.Request.Context(), u.Actor(), "ci.token.create", token.ID, "", map[string]any{
		"name": token.Name, "prefix": token.Prefix,
	})
	token.CreatedAt = time.Now()
	respond.OK(c, gin.H{"token": token, "secret": plain})
}

func (a *API) revokeCIToken(c *gin.Context) {
	p := newParams(c)
	id := p.path("token", reTokenID, "label.tokenId")
	if err := p.err(); err != nil {
		respond.Fail(c, err)
		return
	}
	if err := a.PG.CI.RevokeToken(c.Request.Context(), id); err != nil {
		respond.Fail(c, err)
		return
	}
	_ = a.PG.Audit.Write(c.Request.Context(), currentUser(c).Actor(), "ci.token.revoke", id, "", nil)
	respond.OK(c, nil)
}

// ciSnippet renders the pipeline step for an environment, so nobody has to
// assemble the call by hand and the field names stay in one place. The token
// is never rendered into it: the snippet reads it from a CI variable.
func (a *API) ciSnippet(c *gin.Context) {
	p := newParams(c)
	env := p.match("env", reEnv, "label.envName")
	if err := p.err(); err != nil {
		respond.Fail(c, err)
		return
	}
	ctx := c.Request.Context()
	sys, err := a.Settings.System(ctx)
	if err != nil {
		respond.Fail(c, err)
		return
	}
	envs, err := a.Settings.Environments(ctx)
	if err != nil {
		respond.Fail(c, err)
		return
	}
	if env == "" && len(envs.Items) > 0 {
		env = envs.Items[0].Name
	}
	e, ok := envs.Named(env)
	if !ok {
		respond.Fail(c, errcode.NewKey(errcode.NotFound, "s.envNotFound", env))
		return
	}
	base := strings.TrimSuffix(sys.BaseURL, "/")
	if base == "" {
		base = "https://" + c.Request.Host
	}
	respond.OK(c, gin.H{
		"env":      e.Name,
		"mode":     e.CIMode(),
		"url":      base + apiPrefix + "/ci/releases",
		"variable": "TIDE_WEBHOOK_URL",
		"snippet":  ciSnippet(base+apiPrefix+"/ci/releases", e.Name),
	})
}

// ciSnippet is the GitLab job step, in both directions: one job that runs
// when the build worked and one that runs when it did not.
//
// Neither can fail the pipeline. On success the image is already pushed and
// losing a notification is a smaller problem than marking a good build red;
// on failure the pipeline is red already and a second red job only hides
// which one mattered. Tide is idempotent on the key, so a re-run neither
// releases nor announces twice.
func ciSnippet(url, env string) string {
	return `# Tell Tide how the build went. Needs TIDE_WEBHOOK_URL and TIDE_TOKEN
# (masked, not protected) as group or project CI/CD variables.
#
# Two jobs: one for a build that worked, one for a build that did not.
# The second only reports — a failed build creates no release.
notify-tide:
  stage: deploy
  script:
    - |
      if [ -z "${TIDE_WEBHOOK_URL:-}" ]; then echo "TIDE_WEBHOOK_URL is not set, skipping"; exit 0; fi
      ` + ciJSONEscape + `
      body="{\"status\":\"succeeded\",\"service\":\"$(j "$APP_NAME")\",\"env\":\"` + env + `\",\"image\":\"$(j "${IMAGE_REPO}:${IMAGE_TAG}")\",\"digest\":\"$(j "$IMAGE_DIGEST")\",\"commit\":\"$(j "$CI_COMMIT_SHA")\",\"pipeline\":\"$(j "$CI_PIPELINE_URL")\",\"actor\":\"$(j "$GITLAB_USER_LOGIN")\",\"reason\":\"$(j "$CI_COMMIT_TITLE")\"}"
      curl -sS -m 10 -X POST "$TIDE_WEBHOOK_URL" \
        -H "Authorization: Bearer $TIDE_TOKEN" \
        -H "Content-Type: application/json" \
        -H "Idempotency-Key: $IMAGE_DIGEST" \
        -d "$body" \
        || echo "Could not reach Tide; the image is pushed and the release can be started there by hand"
  variables:
    TIDE_WEBHOOK_URL: "` + url + `"

notify-tide-failed:
  stage: deploy
  # Only when something earlier in the pipeline failed.
  when: on_failure
  variables:
    TIDE_WEBHOOK_URL: "` + url + `"
    # Which job broke. Set it per pipeline if the build is split into steps
    # (compile / package / notify); it is what says where, and "pipeline
    # failed" does not.
    FAILED_STAGE: "$CI_JOB_STAGE"
  script:
    - |
      if [ -z "${TIDE_WEBHOOK_URL:-}" ]; then exit 0; fi
      ` + ciJSONEscape + `
      body="{\"status\":\"failed\",\"service\":\"$(j "$APP_NAME")\",\"env\":\"` + env + `\",\"stage\":\"$(j "$FAILED_STAGE")\",\"commit\":\"$(j "$CI_COMMIT_SHA")\",\"pipeline\":\"$(j "$CI_PIPELINE_URL")\",\"actor\":\"$(j "$GITLAB_USER_LOGIN")\",\"reason\":\"$(j "$CI_COMMIT_TITLE")\"}"
      # No digest to fall back on here, so the key has to be the job.
      curl -sS -m 10 -X POST "$TIDE_WEBHOOK_URL" \
        -H "Authorization: Bearer $TIDE_TOKEN" \
        -H "Content-Type: application/json" \
        -H "Idempotency-Key: ${CI_PIPELINE_ID}-${FAILED_STAGE}" \
        -d "$body" \
        || true
`
}

// ciJSONEscape is the shell function both jobs build their body with. A
// commit title is whatever its author typed: pasted raw, a quote ends the
// string early and the rest becomes JSON of the author's choosing — a second
// "env", say, which the decoder would take over the first. Escaping here keeps
// the pipeline working with any title; bindJSON refusing repeated names is
// what holds against a snippet pasted before this one.
//
// POSIX tr and sed only, so it runs on busybox images; jq is often absent,
// and a missing jq would fail inside "|| echo" without anyone noticing.
const ciJSONEscape = `j() { printf '%s' "$1" | tr '\t\r\n' '   ' | tr -d '\000-\037' | sed 's/\\/\\\\/g; s/"/\\"/g'; }`

// withoutRequest detaches the background pass from the request that started
// it: the client's connection closing must not cancel a release in progress.
func withoutRequest(c *gin.Context) context.Context {
	ctx := context.WithoutCancel(c.Request.Context())
	return audit.WithMeta(ctx, audit.Meta{RequestID: c.GetString("request_id"), ClientIP: c.ClientIP()})
}

// commits is the history as stored: trimmed to what the page shows, titles
// cut to a line, times parsed leniently — a pipeline's clock format is not a
// reason to refuse its build.
func (r *ciReleaseReq) commits() []pg.CICommit {
	n := len(r.Commits)
	if n > repo.MaxChanges {
		n = repo.MaxChanges
	}
	out := make([]pg.CICommit, 0, n)
	for _, c := range r.Commits[:n] {
		at, _ := time.Parse(time.RFC3339, strings.TrimSpace(c.At))
		out = append(out, pg.CICommit{ID: strings.TrimSpace(c.ID), Title: strings.TrimSpace(c.Title), Author: strings.TrimSpace(c.Author), At: at})
	}
	return out
}

// A registry's push event (Harbor's default webhook format). It is
// authenticated by a CI token like a pipeline, sent as the webhook's auth
// header, and counts only for environments that discover builds with it.

// maxRegistryBody bounds the event. Harbor's is well under a kilobyte per
// pushed tag.
const maxRegistryBody = 64 << 10

// maxRegistryResources bounds the images one event may name. A push names
// one; the bound is for whoever holds the token.
const maxRegistryResources = 10

var reTag = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)

// harborEvent is the part of Harbor's payload Tide reads. Unknown fields are
// expected: the payload carries far more than this.
type harborEvent struct {
	Type      string `json:"type"`
	EventData struct {
		Resources []harborResource `json:"resources"`
	} `json:"event_data"`
}

type harborResource struct {
	Digest      string `json:"digest"`
	Tag         string `json:"tag"`
	ResourceURL string `json:"resource_url"`
}

// pushes checks every resource and returns the images with a tag. A push
// by digest alone is skipped, not refused: there is nothing a warehouse
// could select it by.
func (e *harborEvent) pushes() ([]ci.Push, error) {
	res := e.EventData.Resources
	if len(res) == 0 || len(res) > maxRegistryResources {
		return nil, errcode.Invalid(errcode.FieldError{Field: "event_data.resources", Key: "ci.resourceCount", Args: []any{maxRegistryResources}})
	}
	var out []ci.Push
	var errs []errcode.FieldError
	for i, r := range res {
		f := func(name string) string { return fmt.Sprintf("event_data.resources.%d.%s", i, name) }
		digest := strings.ToLower(strings.TrimSpace(r.Digest))
		if !reDigest.MatchString(digest) {
			errs = append(errs, errcode.FieldError{Field: f("digest"), Key: "r.digestFormat"})
		}
		if r.Tag == "" {
			continue
		}
		if !reTag.MatchString(r.Tag) {
			errs = append(errs, errcode.FieldError{Field: f("tag"), Key: "ci.tagFormat"})
			continue
		}
		image, ok := strings.CutSuffix(r.ResourceURL, ":"+r.Tag)
		if !ok {
			errs = append(errs, errcode.FieldError{Field: f("resource_url"), Key: "ci.resourceURL"})
			continue
		}
		if !reImageRef.MatchString(image) || !strings.Contains(image, "/") || strings.Contains(image, "//") {
			errs = append(errs, errcode.FieldError{Field: f("resource_url"), Key: "ci.imageFormat"})
			continue
		}
		out = append(out, ci.Push{Image: image, Tag: r.Tag, Digest: digest})
	}
	if len(errs) > 0 {
		return nil, errcode.Invalid(errs...)
	}
	return out, nil
}

func readHarborEvent(c *gin.Context) (*harborEvent, error) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxRegistryBody)
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, errcode.NewKey(errcode.BadRequest, "b.bodyTooBig")
		}
		return nil, errcode.WrapKey(errcode.BadRequest, err, "b.jsonUnparsable")
	}
	// Two "type" keys would let a reader other than this one see another
	// event than Tide acted on.
	if k, dup := duplicateKey(body); dup {
		if r := []rune(k); len(r) > 64 {
			k = string(r[:64]) + "…"
		}
		return nil, errcode.NewKey(errcode.BadRequest, "b.jsonDuplicateField", k)
	}
	var ev harborEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		k, a := jsonErrorText(err)
		return nil, errcode.WrapKey(errcode.BadRequest, err, k, a...)
	}
	return &ev, nil
}

// ciRegistry takes a registry's push event. It answers as soon as the event
// is checked; finding the services and recording intakes happens after.
func (a *API) ciRegistry(c *gin.Context) {
	ev, err := readHarborEvent(c)
	if err != nil {
		respond.Fail(c, err)
		return
	}
	// Other events are answered with success once the token is, or the
	// registry would retry them: a deleted tag or a scan result is nothing
	// to act on. Said in the log, because a webhook sending another payload
	// format would otherwise do nothing without a word.
	var pushes []ci.Push
	if ev.Type == "PUSH_ARTIFACT" {
		if pushes, err = ev.pushes(); err != nil {
			respond.Fail(c, err)
			return
		}
	} else {
		zap.L().Info("ci registry: event ignored", zap.String("type", clipType(ev.Type)), zap.String("request_id", c.GetString("request_id")))
	}
	switch err := a.CI.Pushed(withoutRequest(c), ciTokenOf(c), pushes); {
	case errors.Is(err, ci.ErrNotDiscovering):
		respond.Fail(c, errcode.NewKey(errcode.Forbidden, "ci.notDiscovering"))
	case errors.Is(err, ci.ErrBusy):
		respond.FailCode(c, errcode.RateLimited, "")
	case err != nil:
		respond.Fail(c, err)
	default:
		respond.OK(c, registryView{Queued: len(pushes)})
	}
}

// clipType keeps an unknown event type fit for a log line: it is the
// caller's text.
func clipType(t string) string {
	t = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, t)
	if r := []rune(t); len(r) > 64 {
		return string(r[:64])
	}
	return t
}

// registryView is how many images were taken for looking; whether any
// became an intake is in the intake list.
type registryView struct {
	Queued int `json:"queued"`
}
