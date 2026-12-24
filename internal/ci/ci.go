package ci

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"tide/internal/audit"
	"tide/internal/catalog"
	"tide/internal/errtext"
	"tide/internal/i18n"
	"tide/internal/notify"
	"tide/internal/plan"
	"tide/internal/rbac"
	"tide/internal/release"
	"tide/internal/settings"
	"tide/internal/store/pg"
	"tide/internal/upstream/kargo"
)

// Defaults for how patiently an intake waits for its freight. A warehouse
// discovers a new image on its own schedule, so minutes are normal; giving up
// eventually keeps a mistyped digest from waiting forever.
const (
	DefaultWait = 30 * time.Minute
	DefaultTick = 20 * time.Second
)

// errWaiting means "not yet", not "no": the intake stays open and is tried
// again on the next tick.
var errWaiting = errors.New("freight not available yet")

// errReady: the freight is there, and the environment only wanted it found.
var errReady = errors.New("freight available; the environment only announces builds")

type Service struct {
	// pass is held for the duration of a Process pass; see Process.
	pass     atomic.Bool
	PG       *pg.Store
	Settings *settings.Store
	Hub      *catalog.Hub
	Notifier *notify.Notifier

	// Wait is how long an intake looks for its freight before expiring;
	// Tick is how often the worker looks. Zero means the defaults.
	Wait time.Duration
	Tick time.Duration
	// DiscoverEvery is how often environments that discover builds have
	// their freight read; zero means DefaultDiscoverEvery. discoverFrom is
	// where the next pass starts, so a pass cut short does not leave the
	// same services unread every time.
	DiscoverEvery time.Duration
	discoverFrom  atomic.Int64
	// waiting is the build each env/service is held on, so the warning
	// that says so is given once per build rather than every pass.
	waiting sync.Map
	// pushing counts registry events being handled; see Pushed.
	pushing atomic.Int32
	// locked counts service locks held; see ingestLocked.
	locked atomic.Int32
}

func (s *Service) wait() time.Duration {
	if s.Wait > 0 {
		return s.Wait
	}
	return DefaultWait
}

func (s *Service) tick() time.Duration {
	if s.Tick > 0 {
		return s.Tick
	}
	return DefaultTick
}

// auditWrite bounds writing an intake's audit entry once the intake is in.
const auditWrite = 5 * time.Second

// Request is one notification from a pipeline.
type Request struct {
	Service string
	Env     string
	Image   string
	Digest  string
	Commit  string
	// Stage is the job that produced this: compile / package / notify.
	// Useful mostly when it failed, because it says where.
	Stage    string
	Pipeline string
	// Repo is the source repository ($CI_PROJECT_URL); optional.
	Repo string
	// Commits is the history behind the build, newest first; optional.
	Commits    []pg.CICommit
	Actor      string
	JiraTicket string
	Reason     string
	// Failed says the build produced nothing. Image and Digest are then
	// empty, no release is created, and Detail carries the failing job's
	// output.
	Failed bool
	Detail string
	// Warning is a build that succeeded but could not finish handing over —
	// no Tide token, no digest. The pipeline goes green and the image is
	// pushed, so without this nobody learns of it until they ask why it
	// never deployed.
	Warning string
	// Key makes a retry the same request; empty falls back to the digest,
	// which is what makes re-running a pipeline safe by default.
	Key string
	// Source is SourceDiscovery or SourceRegistry for an image Tide found
	// itself; empty for a pipeline's report. Recorded in the audit trail to tell them apart.
	Source string
}

// Where an intake came from, besides a pipeline's report: freight Tide found
// itself, or a registry's push event.
const (
	SourceDiscovery = "discovery"
	SourceRegistry  = "registry"
)

// Accept validates what can be checked at once and records the intake. It
// deliberately does not wait for the freight: the pipeline is holding a
// runner open while this call is in flight, and the freight may be minutes
// away. Everything past this point happens on Tide's own clock.
func (s *Service) Accept(ctx context.Context, token *pg.CIToken, req Request) (*pg.CIIntake, bool, error) {
	envs, err := s.Settings.Environments(ctx)
	if err != nil {
		return nil, false, err
	}
	env, ok := envs.Named(req.Env)
	if !ok {
		return s.reject(ctx, token, req, fmt.Errorf("%w: %s", ErrEnvUnknown, req.Env))
	}
	// A build that failed is recorded and announced, and that is all. None
	// of the checks below apply to it: every one of them asks whether an
	// image could be released here, and there is no image.
	//
	// This is why the branch comes first. "This environment does not take
	// releases from CI" is an answer about releases; a build that failed is
	// not asking to release anything, and refusing it there would mean that
	// precisely the environments nobody deploys to automatically are the
	// ones whose broken builds stay silent. Same for a service Tide has
	// never seen and a stage fed by promotion.
	if req.Failed {
		return s.acceptFailure(ctx, token, req)
	}
	if env.CIMode() == settings.CIOff {
		return s.reject(ctx, token, req, fmt.Errorf("%w: %s", ErrCIDisabled, req.Env))
	}
	// Whatever has been built, however old, and never a build: a pipeline is
	// waiting on this reply. A mistyped service name is worth catching here
	// when the answer is free, and is caught by the worker in any case.
	// Nil until the first catalog is built. Refusing then would turn the
	// minute after a restart into every pipeline failing to notify, so an
	// unanswerable question is not asked.
	if snap := s.Hub.Cached(); snap != nil && deploymentIn(snap, req.Service, req.Env) == nil {
		return s.reject(ctx, token, req, fmt.Errorf("%w: %s → %s", ErrNotDeployed, req.Service, req.Env))
	}
	// A stage fed by another stage cannot receive a freshly built image: the
	// freight has to be promoted into it. Accepting anyway buys a half-hour
	// wait and then "freight never arrived", which is true and tells nobody
	// what to do. Refusing now, with the reason, costs one call to Kargo.
	//
	// Deliberately fails open: warehousesFor returns no clients when the
	// upstream could not be reached, and an upstream Tide cannot read is no
	// reason to fail somebody's pipeline.
	if c, _, _, direct := s.warehousesFor(ctx, req.Service, req.Env); c != nil && !direct {
		return s.reject(ctx, token, req, fmt.Errorf("%w: %s", ErrNotDirect, req.Env))
	}
	key := req.Key
	if key == "" {
		key = req.Digest
	}
	in := pg.CIIntake{
		Key: key, Service: req.Service, Env: req.Env, Image: req.Image, Digest: req.Digest,
		Commit: req.Commit, Stage: req.Stage, Pipeline: req.Pipeline, Repo: req.Repo, Commits: req.Commits, Actor: req.Actor,
		JiraTicket: req.JiraTicket, Reason: req.Reason, Warning: req.Warning, TokenID: token.ID,
	}
	got, accepted, err := s.PG.CI.Accept(ctx, in)
	if err != nil {
		return nil, false, err
	}
	if accepted {
		// The intake is in: its audit entry must not be lost to the caller's
		// deadline running out right after.
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditWrite)
		_ = s.PG.Audit.Write(actx, Actor(token), "ci.intake", req.Service, req.JiraTicket, map[string]any{
			"env": req.Env, "image": req.Image, "digest": req.Digest, "commit": req.Commit,
			"pipeline": req.Pipeline, "ciActor": req.Actor, "key": key, "source": cmp.Or(req.Source, "pipeline"),
		})
		cancel()
		if req.Warning != "" {
			s.announce(ctx, req, notify.EventBuildWarning, req.Warning)
		}
	}
	return got, accepted, nil
}

// reject records a report that was turned away, announces it, and still
// returns the refusal. The pipeline's notify step swallows a non-2xx and
// stays green, so without a record here a refused build left no trace
// anywhere: the developer saw green, Tide showed nothing.
//
// The key is its own, never the digest. Holding the digest would make the
// re-run after the cause is fixed look like a retry of this refusal and be
// answered with it, which is the very thing a re-run is for getting past.
// A pipeline re-run while still misconfigured records another refusal;
// each one is a build somebody expected to go somewhere.
func (s *Service) reject(ctx context.Context, token *pg.CIToken, req Request, cause error) (*pg.CIIntake, bool, error) {
	if s.PG == nil {
		return nil, false, cause
	}
	var snap *catalog.Snapshot
	if s.Hub != nil {
		snap = s.Hub.Cached()
	}
	key := pg.ScopedKey(req.Service, req.Env, fmt.Sprintf("rejected:%s:%s:%d", req.Service, req.Env, time.Now().UnixNano()))
	reason := errtext.Recorded(rejectReason(snap, req, cause), zap.String("intake_key", key))
	in, _, err := s.PG.CI.Accept(ctx, pg.CIIntake{
		Key: key, Service: req.Service, Env: req.Env,
		Image: req.Image, Digest: req.Digest, Commit: req.Commit, Stage: req.Stage, Pipeline: req.Pipeline, Repo: req.Repo,
		Commits: req.Commits, Actor: req.Actor, JiraTicket: req.JiraTicket, Reason: req.Reason, TokenID: token.ID,
		Status: pg.IntakeRejected, Error: reason, Warning: req.Warning,
	})
	if err != nil {
		// The refusal is the answer the pipeline is owed; failing to write
		// it down is not a reason to answer something else.
		zap.L().Warn("ci: could not record a refused report", zap.String("service", req.Service), zap.Error(err))
		return nil, false, cause
	}
	_ = s.PG.Audit.Write(ctx, Actor(token), "ci.rejected", req.Service, req.JiraTicket, map[string]any{
		"env": req.Env, "digest": req.Digest, "commit": req.Commit, "pipeline": req.Pipeline, "reason": reason,
	})
	s.announce(ctx, req, notify.EventBuildStranded, reason)
	return in, false, cause
}

// rejectReason says what to go and fix, as specifically as the catalog
// allows: "not deployed" alone does not tell a missing service from a
// missing environment, and those are fixed in different places.
func rejectReason(snap *catalog.Snapshot, req Request, cause error) string {
	switch {
	case errors.Is(cause, ErrEnvUnknown):
		return i18n.T(i18n.Default, "ci.envUnknown") + "：" + req.Env
	case errors.Is(cause, ErrCIDisabled):
		return i18n.T(i18n.Default, "ci.disabledHere") + "：" + req.Env
	case errors.Is(cause, ErrNotDirect):
		return i18n.T(i18n.Default, "ci.notDirect")
	case errors.Is(cause, ErrNotDeployed):
		if r := strandedReason(snap, req.Service, req.Env, ""); r != "" {
			return r
		}
	}
	return cause.Error()
}

// acceptFailure records a build that produced nothing and announces it. The
// intake is terminal from the moment it is written: there is no freight to
// wait for, so the worker must never pick it up.
func (s *Service) acceptFailure(ctx context.Context, token *pg.CIToken, req Request) (*pg.CIIntake, bool, error) {
	key := req.Key
	if key == "" {
		// Without a digest to fall back on, a failure with no key of its own
		// would collide with every other failure. Anything unique will do.
		key = fmt.Sprintf("build-failed:%s:%s:%d", req.Service, req.Env, time.Now().UnixNano())
	}
	got, accepted, err := s.PG.CI.Accept(ctx, pg.CIIntake{
		Key: key, Service: req.Service, Env: req.Env, Commit: req.Commit, Stage: req.Stage,
		Pipeline: req.Pipeline, Repo: req.Repo, Actor: req.Actor, JiraTicket: req.JiraTicket, Reason: req.Reason,
		TokenID: token.ID, Status: pg.IntakeBuildFailed, Error: req.Detail,
	})
	if err != nil {
		return nil, false, err
	}
	if accepted {
		_ = s.PG.Audit.Write(ctx, Actor(token), "ci.buildFailed", req.Service, req.JiraTicket, map[string]any{
			"env": req.Env, "stage": req.Stage, "commit": req.Commit,
			"pipeline": req.Pipeline, "ciActor": req.Actor, "key": key,
		})
		s.announce(ctx, req, notify.EventBuildFailed, req.Detail)
	}
	return got, accepted, nil
}

// announce sends a build outcome to the channels, if there are any. A retry
// of the same pipeline job is the same intake and says nothing twice.
func (s *Service) announce(ctx context.Context, req Request, event, detail string) {
	if s.Notifier == nil {
		return
	}
	s.Notifier.BuildEvent(ctx, notify.Build{
		Service: req.Service, Env: req.Env, Stage: req.Stage, Commit: req.Commit, Image: req.Image,
		Pipeline: req.Pipeline, Actor: req.Actor, Reason: req.Reason, Detail: detail,
	}, event)
}

// Actor is how a token appears in the audit log: the token, not the person
// who created it and not the pipeline that used it. Both of those are in the
// record's detail; the subject is the credential that was presented.
func Actor(t *pg.CIToken) audit.Actor {
	return audit.Actor{Sub: "ci:" + t.ID, Name: t.Name}
}

// Run turns waiting intakes into releases until ctx is cancelled. Only the
// replica holding the advisory lock does it: two replicas would each build a
// release for the same intake, one would lose the target claim, and the
// intake would be marked failed while the other one's release was running —
// the page would say "failed" about a release that is deploying.
func (s *Service) Run(ctx context.Context) {
	pg.Lead(ctx, s.PG.DB(), pg.LockCIIntake, s.tick(), "ci intake", s.Process)
}

// RunDiscovery reads Kargo for environments that discover builds, until ctx
// is cancelled. A loop and a lock of its own: a pass can take most of a
// minute when Kargo is slow, and reported builds must not wait on it.
func (s *Service) RunDiscovery(ctx context.Context) {
	if s.Hub == nil {
		return
	}
	pg.Lead(ctx, s.PG.DB(), pg.LockCIDiscovery, s.discoverEvery(), "ci discovery", s.discover)
}

// warehousesFor resolves which Kargo warehouses feed this service in this
// environment. Shared by the nudge and by the expiry message, which need the
// same three lookups for opposite reasons: one to hurry discovery along, the
// other to explain why it never produced anything.
func (s *Service) warehousesFor(ctx context.Context, service, env string) (c *catalog.Clients, project string, warehouses []string, direct bool) {
	// Cache only, and never a build: this runs while a pipeline waits for a
	// reply. Rebuilding the whole catalog to find one warehouse name costs
	// more than the interval it is trying to save, and a snapshot minutes old
	// names the same warehouse.
	snap := s.Hub.Cached()
	if snap == nil {
		return nil, "", nil, false
	}
	d := deploymentIn(snap, service, env)
	if d == nil || d.ReadOnly || d.KargoProject == "" || d.KargoStage == "" {
		return nil, "", nil, false // not managed by Kargo, or not deployed here
	}
	// By the name the snapshot recorded, not by who serves env now: the
	// environment may have moved to another upstream since, whose Kargo knows
	// nothing of this project.
	c, err := s.Hub.Named(ctx, d.Upstream)
	if err != nil {
		zap.L().Warn("ci: the upstream this service was on is not there", zap.String("env", env), zap.Error(err))
		return nil, "", nil, false
	}
	stage, err := c.Kargo.GetStage(ctx, d.KargoProject, d.KargoStage)
	if err != nil {
		zap.L().Warn("ci: could not read the stage", zap.String("project", d.KargoProject),
			zap.String("stage", d.KargoStage), zap.Error(err))
		return nil, "", nil, false
	}
	names, direct := stage.Warehouses()
	return c, d.KargoProject, names, direct
}

// Nudge asks Kargo to look for the image this intake is waiting for, instead
// of waiting for the warehouse's own interval to come round. It is the whole
// difference between a release appearing in seconds and appearing at the end
// of a polling interval measured in minutes.
//
// Every failure here is logged and swallowed. Kargo's interval still finds
// the image on its own; this only decides whether that happens now or later,
// and an intake must not fail because an optimisation did not.
func (s *Service) Nudge(ctx context.Context, in pg.CIIntake) {
	c, project, names, _ := s.warehousesFor(ctx, in.Service, in.Env)
	if c == nil {
		return
	}
	w, err := s.Hub.Writable(ctx, c.Name)
	if err != nil {
		zap.L().Warn("ci: the upstream takes no changes, no warehouse asked", zap.String("service", in.Service),
			zap.String("env", in.Env), zap.Error(err))
		return
	}
	for _, name := range names {
		// Asked before the refresh, not after: a refresh resets the warehouse
		// to "discovering", so reading it straight afterwards only ever says
		// "not finished yet". What is worth knowing is the verdict of the
		// discovery before this one — a warehouse that could not reach its
		// images last time is about to fail again for the same reason.
		if p := s.discoveryProblem(ctx, c, project, name); p != "" {
			zap.L().Warn("ci: this warehouse could not discover artifacts last time",
				zap.String("project", project), zap.String("warehouse", name), zap.String("problem", errtext.Secrets(p)))
		}
		if err := w.Kargo.RefreshWarehouse(ctx, project, name); err != nil {
			// Worth a line of its own: a permission the token does not have
			// looks exactly like everything working, only slower.
			zap.L().Warn("ci: refreshing the warehouse failed, falling back to kargo's own interval",
				zap.String("project", project), zap.String("warehouse", name), zap.Error(err))
			continue
		}
		zap.L().Info("ci: warehouse refreshed", zap.String("project", project),
			zap.String("warehouse", name), zap.String("service", in.Service), zap.String("env", in.Env))
	}
}

func (s *Service) discoveryProblem(ctx context.Context, c *catalog.Clients, project, warehouse string) string {
	wh, err := c.Kargo.GetWarehouse(ctx, project, warehouse)
	if err != nil {
		return "" // nothing to say rather than something wrong
	}
	return wh.DiscoveryProblem()
}

// whyNothingArrived asks the warehouses behind this service why they produced
// no freight. Empty when they are healthy, or when nobody could be asked —
// the expiry message then reads as it always did.
func (s *Service) whyNothingArrived(ctx context.Context, in pg.CIIntake) string {
	c, project, names, _ := s.warehousesFor(ctx, in.Service, in.Env)
	if c == nil {
		return ""
	}
	for _, w := range names {
		if p := s.discoveryProblem(ctx, c, project, w); p != "" {
			return p
		}
	}
	return ""
}

// Process makes one pass over the waiting intakes. Exported for tests and for
// the handler, which runs a pass right after accepting so a freight that is
// already there releases without waiting for the next tick.
// Process turns waiting intakes into releases. Only one pass runs at a time,
// in this process and — because Run holds a lock for it — across replicas.
//
// Both halves of that are needed. Two passes over the same waiting intake
// each create a release, and only one of them can claim the target: the other
// is left as a draft nobody asked for, next to a real release for the same
// service a second earlier. Eight of those accumulated before anybody
// noticed, because the failure to tidy up the loser was discarded.
func (s *Service) Process(ctx context.Context) {
	if !s.pass.CompareAndSwap(false, true) {
		return
	}
	defer s.pass.Store(false)
	s.expire(ctx)
	list, err := s.PG.CI.Waiting(ctx, 50)
	if err != nil {
		zap.L().Warn("ci: listing waiting intakes failed", zap.Error(err))
		return
	}
	for _, in := range list {
		select {
		case <-ctx.Done():
			return
		default:
		}
		s.process(ctx, in)
	}
}

func (s *Service) expire(ctx context.Context) {
	list, err := s.PG.CI.Expired(ctx, s.wait())
	if err != nil {
		zap.L().Warn("ci: listing expired intakes failed", zap.Error(err))
		return
	}
	for _, in := range list {
		// Before giving up, ask Kargo why. "Check that a warehouse watches this
		// repository" is a guess; "MANIFEST_UNKNOWN: manifest unknown" is the
		// answer, and it is sitting on the warehouse waiting to be read.
		msg := i18n.T(i18n.Default, "ci.freightNeverArrived", in.Digest, s.wait().String())
		if why := s.whyNothingArrived(ctx, in); why != "" {
			msg = i18n.T(i18n.Default, "ci.freightNeverArrivedBecause", in.Digest, s.wait().String(), why)
		}
		if err := s.PG.CI.Resolve(ctx, in.ID, pg.IntakeExpired, "", msg); err != nil {
			zap.L().Warn("ci: expiring intake failed", zap.Int64("intake_id", in.ID), zap.Error(err))
			continue
		}
		zap.L().Warn("ci: intake expired", zap.Int64("intake_id", in.ID), zap.String("service", in.Service),
			zap.String("env", in.Env), zap.String("digest", in.Digest))
		// Say so where a person will see it. The pipeline was green and the
		// intake has just gone quiet; without this the developer's picture
		// is "released", and the first sign otherwise is a user asking why
		// the feature is not there.
		s.stranded(ctx, in, msg)
	}
}

// stranded tells the channels that a build Tide accepted never shipped, and
// why — which of the four things between "CI said done" and "pods run it"
// was missing. The catalog answers the first three without a network call;
// a snapshot a few minutes old is right about whether a service has an
// environment at all.
func (s *Service) stranded(ctx context.Context, in pg.CIIntake, freightMsg string) {
	if s.Notifier == nil {
		return
	}
	var snap *catalog.Snapshot
	if s.Hub != nil {
		snap = s.Hub.Recent(10 * time.Minute)
	}
	s.Notifier.BuildEvent(ctx, notify.Build{
		Service: in.Service, Env: in.Env, Stage: in.Stage, Commit: in.Commit, Image: in.Image,
		Pipeline: in.Pipeline, Actor: in.Actor, Reason: in.Reason,
		Detail: strandedReason(snap, in.Service, in.Env, freightMsg),
	}, notify.EventBuildStranded)
}

// strandedReason is the one line under the notification: not "expired", but
// what to go and fix. Ordered from "Tide cannot see the service at all" to
// "everything is wired and Kargo still found nothing", because each later
// case only means something once the earlier ones are ruled out.
func strandedReason(snap *catalog.Snapshot, service, env, freightMsg string) string {
	if snap == nil {
		return freightMsg
	}
	svc := snap.Find(service)
	if svc == nil {
		return i18n.T(i18n.Default, "ci.strandedNoService", service)
	}
	d := svc.Envs[env]
	if d == nil {
		return i18n.T(i18n.Default, "ci.strandedNoEnv", service, env)
	}
	if d.ReadOnly {
		return i18n.T(i18n.Default, "ci.strandedReadOnly", service, env, d.Upstream)
	}
	if d.KargoStage == "" {
		return i18n.T(i18n.Default, "ci.strandedNoStage", service, env)
	}
	return freightMsg
}

// renudgeAt spaces the retries out: at the default tick of twenty seconds
// these land about one, three, nine and twenty-seven minutes in. Early
// enough that a lost notification is recovered while anyone still cares,
// sparse enough that a warehouse is not asked ninety times.
func renudgeAt(attempts int) bool {
	for n := 3; n <= 81; n *= 3 {
		if attempts == n {
			return true
		}
	}
	return false
}

func (s *Service) process(ctx context.Context, in pg.CIIntake) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	rel, err := s.release(ctx, in)
	switch {
	case errors.Is(err, errReady):
		if err := s.PG.CI.Resolve(ctx, in.ID, pg.IntakeReady, "", ""); err != nil {
			zap.L().Warn("ci: resolving ready intake failed", zap.Int64("intake_id", in.ID), zap.Error(err))
			return
		}
		zap.L().Info("ci: build ready", zap.Int64("intake_id", in.ID), zap.String("service", in.Service), zap.String("env", in.Env))
		if s.Notifier != nil {
			s.Notifier.BuildEvent(ctx, notify.Build{
				Service: in.Service, Env: in.Env, Stage: in.Stage, Commit: in.Commit, Image: in.Image,
				Pipeline: in.Pipeline, Actor: in.Actor, Reason: in.Reason,
			}, notify.EventBuildReady)
		}
		return
	case errors.Is(err, errWaiting):
		// Ask the warehouse again, now and then. The nudge on arrival is one
		// request, and one request can fail — Kargo busy, a timeout, a token
		// without the permission — after which the only thing left was
		// Kargo's own interval, which used to be longer than this wait. The
		// image was in the registry all along and the intake expired anyway.
		//
		// This loop is already awake every twenty seconds and already knows
		// the freight has not arrived, so retrying costs almost nothing. Not
		// every pass, though: that would be a request every twenty seconds
		// per waiting intake for half an hour.
		if renudgeAt(in.Attempts) {
			s.Nudge(ctx, in)
		}
		if err := s.PG.CI.Attempt(ctx, in.ID); err != nil {
			zap.L().Warn("ci: recording attempt failed", zap.Int64("intake_id", in.ID), zap.Error(err))
		}
		return
	case err != nil:
		zap.L().Warn("ci: intake failed", zap.Int64("intake_id", in.ID), zap.String("service", in.Service),
			zap.String("env", in.Env), zap.Error(err))
		if err := s.PG.CI.Resolve(ctx, in.ID, pg.IntakeFailed, "", err.Error()); err != nil {
			zap.L().Warn("ci: resolving failed intake failed", zap.Int64("intake_id", in.ID), zap.Error(err))
		}
		return
	}
	if err := s.PG.CI.Resolve(ctx, in.ID, pg.IntakeReleased, rel.ID, ""); err != nil {
		zap.L().Warn("ci: resolving released intake failed", zap.Int64("intake_id", in.ID), zap.Error(err))
	}
	zap.L().Info("ci: release created", zap.Int64("intake_id", in.ID), zap.String("release", rel.ID),
		zap.String("status", string(rel.Status)))
}

// release builds and submits the release for one intake, then either leaves
// it for a person to confirm or starts it, as the environment says.
func (s *Service) release(ctx context.Context, in pg.CIIntake) (*release.Release, error) {
	envs, err := s.Settings.Environments(ctx)
	if err != nil {
		return nil, err
	}
	env, ok := envs.Named(in.Env)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrEnvUnknown, in.Env)
	}
	// The mode is read now, not when the intake was accepted: turning CI off
	// for an environment must stop releases that have not happened yet.
	mode := env.CIMode()
	if mode == settings.CIOff {
		return nil, fmt.Errorf("%w: %s", ErrCIDisabled, in.Env)
	}
	policy, err := s.Settings.ReleasePolicy(ctx)
	if err != nil {
		return nil, err
	}
	// The release policy — a ticket, a reason, a freeze — governs releases.
	// Announcing a build releases nothing, so none of it applies.
	if mode != settings.CINotify {
		if err := checkPolicy(policy, env, in); err != nil {
			return nil, err
		}
	}
	// Fresh: the whole point is that something changed upstream a moment ago.
	snap, err := s.Hub.Snapshot(ctx, true)
	if err != nil {
		return nil, err
	}
	d := deploymentIn(snap, in.Service, in.Env)
	if d == nil {
		return nil, fmt.Errorf("%w: %s → %s", ErrNotDeployed, in.Service, in.Env)
	}
	if svc := snap.Find(in.Service); svc != nil && len(svc.Conflicts) > 0 {
		return nil, fmt.Errorf("%s: %s", in.Service, strings.Join(svc.Conflicts, "; "))
	}
	if d.ReadOnly {
		return nil, fmt.Errorf("%s → %s: %w", in.Service, in.Env, kargo.ErrNotConfigured)
	}
	gate, err := plan.GateFor(ctx, s.Hub, envs, d)
	if err != nil {
		return nil, err
	}
	freight, err := s.freightFor(ctx, d, gate, in.Digest)
	if err != nil {
		return nil, err
	}
	if mode == settings.CINotify {
		return nil, errReady
	}
	ever, err := s.PG.Releases.EverDeployed(ctx, in.Service, in.Env)
	if err != nil {
		return nil, err
	}
	payload, err := plan.Build(ctx, s.Hub, policy, d, gate, freight, ever)
	if err != nil {
		return nil, err
	}
	// Nobody is here to decide whether unsynced git changes should ride
	// along, so they never do: the release is refused where the policy
	// enforces that, and flagged everywhere else.
	if err := plan.AttachConfigDrift(ctx, s.Hub, d, payload, false); err != nil {
		return nil, err
	}
	if blocked := plan.EnforcedAnomalies(i18n.Default, policy, in.Env, env.Tier, payload.Anomalies); len(blocked) > 0 {
		return nil, errors.New(strings.Join(blocked, "; "))
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return s.submit(ctx, in, env, policy, release.CreateInput{
		Env: in.Env, JiraTicket: in.JiraTicket, Reason: in.Reason, Source: release.SourceCI,
		Items: []release.ItemInput{{Kind: release.KindImage, Sequence: 1, Payload: body}},
	}, payload)
}

// submit creates the release, claims its target and then applies the
// environment's mode. A failure after creation cancels the draft rather than
// leaving one behind holding a target.
func (s *Service) submit(ctx context.Context, in pg.CIIntake, env settings.Environment,
	policy settings.ReleasePolicy, input release.CreateInput, payload *release.ImagePayload) (*release.Release, error) {
	actor, err := s.actor(ctx, in)
	if err != nil {
		return nil, err
	}
	// The person who ran the pipeline, by name; the token stays the identity.
	// Everything that tells CI from a person — automatic release, who may
	// confirm, "mine" — reads the subject, which is still ci:<token>.
	if in.Actor != "" {
		actor.Name = in.Actor
	}
	rel, err := s.PG.Releases.Create(ctx, actor, input)
	if err != nil {
		return nil, err
	}
	rel, err = s.PG.Releases.Submit(ctx, actor, rel.ID)
	if err != nil {
		s.abandon(ctx, actor, rel.ID, "submit", err)
		return nil, err
	}
	s.Hub.Reset()
	if env.CIMode() != settings.CIAuto {
		// Held for a person. They confirm it in Tide, echoing the digest, and
		// the audit records their name against the confirmation.
		s.notify(ctx, rel, "pending")
		return rel, nil
	}
	rule := s.approvalRule(ctx, policy, env, in, payload)
	rel, err = s.PG.Releases.Start(ctx, actor, rel.ID, rule, map[string]any{
		"source": release.SourceCI, "pipeline": in.Pipeline, "ciActor": in.Actor, "commit": in.Commit,
	})
	if err != nil {
		s.abandon(ctx, actor, rel.ID, "auto start", err)
		return nil, err
	}
	if rel.Status == release.Approving {
		s.notify(ctx, rel, "approval_requested")
	}
	return rel, nil
}

// abandon cancels a release that was created and then could not be started,
// so it does not sit in the list as a draft nobody asked for.
//
// The failure to cancel is logged rather than discarded. Eight such drafts
// accumulated before anybody noticed, and because nothing recorded why the
// tidying up had not worked, the only way to find out was to read the list
// and spot that each one had a twin a second older.
func (s *Service) abandon(ctx context.Context, actor audit.Actor, id, step string, cause error) {
	if err := s.PG.Releases.CancelFailed(context.WithoutCancel(ctx), actor, id, step, cause); err != nil {
		zap.L().Warn("ci: could not cancel the release it could not start",
			zap.String("release", id), zap.String("step", step), zap.NamedError("cause", cause), zap.Error(err))
	}
}

func (s *Service) notify(ctx context.Context, rel *release.Release, event string) {
	if s.Notifier != nil {
		s.Notifier.ReleaseEvent(ctx, rel, event)
	}
}

// actor resolves the intake's token into the audit subject. A token revoked
// between the notification and the release stops it: the credential has to be
// good at the moment the change is made, not only when it was announced.
func (s *Service) actor(ctx context.Context, in pg.CIIntake) (audit.Actor, error) {
	list, err := s.PG.CI.ListTokens(ctx)
	if err != nil {
		return audit.Actor{}, err
	}
	for _, t := range list {
		if t.ID != in.TokenID {
			continue
		}
		if t.RevokedAt != nil {
			return audit.Actor{}, pg.ErrCITokenUnknown
		}
		return Actor(&t), nil
	}
	return audit.Actor{}, pg.ErrCITokenUnknown
}

// approvalRule is the rule the environment's policy puts on this release.
// Automatic does not mean unapproved: an environment with an approval rule
// still waits for its approvers, CI or no CI.
func (s *Service) approvalRule(ctx context.Context, policy settings.ReleasePolicy, env settings.Environment,
	in pg.CIIntake, payload *release.ImagePayload) *release.ApprovalRule {
	t := rbac.Target{Env: in.Env, Project: payload.Project}
	if snap, err := s.Hub.Snapshot(ctx, false); err == nil {
		if svc := snap.Find(in.Service); svc != nil {
			t.Project = svc.Project
			if cat, err := s.Settings.Catalog(ctx); err == nil && cat.BatchDimension != "" {
				t.Type = svc.Dimensions[cat.BatchDimension]
			}
		}
	}
	return policy.ApprovalFor(in.Env, env.Tier, t.Project, t.Type)
}

// freightFor finds the freight carrying the digest CI pushed. Not finding it
// is the normal case for a while: the warehouse has not looked yet.
func (s *Service) freightFor(ctx context.Context, d *catalog.Deployment, gate *plan.Gate, digest string) (string, error) {
	cands, err := plan.List(ctx, s.Hub, d, gate, true)
	if err != nil {
		return "", err
	}
	// The same image can sit in two freights after a warehouse changed its
	// repository; only the one under the current repository can be promoted.
	i := slices.IndexFunc(cands.Items, func(c plan.Candidate) bool { return c.Digest == digest && c.Stale == "" })
	if i < 0 {
		return "", errWaiting
	}
	if !cands.Items[i].Available {
		// The freight exists but this stage may not have it yet: upstream
		// verification, or the cross-site gate, has not passed.
		return "", errWaiting
	}
	return cands.Items[i].Freight, nil
}

// checkPolicy applies the parts of the release policy a pipeline can fall
// foul of. A missing ticket or reason fails the intake with words an operator
// can act on rather than being filled in on the pipeline's behalf: the policy
// asks for a person's justification, and inventing one would defeat it.
func checkPolicy(policy settings.ReleasePolicy, env settings.Environment, in pg.CIIntake) error {
	for _, f := range policy.ActiveFreezes(time.Now()) {
		if rbac.EnvMatches(f.Envs, in.Env, env.Tier) {
			return &release.FrozenError{Env: in.Env, Name: f.Name, Until: f.EndsAt, Reason: f.Reason}
		}
	}
	if in.JiraTicket == "" && rbac.EnvMatches(policy.JiraRequired, in.Env, env.Tier) {
		return errors.New(i18n.T(i18n.Default, "ci.jiraRequired", in.Env))
	}
	if in.JiraTicket != "" {
		if !release.ValidJira(in.JiraTicket) {
			return errors.New(i18n.T(i18n.Default, "ci.jiraFormat", in.JiraTicket))
		}
		if project, _, _ := strings.Cut(in.JiraTicket, "-"); len(policy.JiraProjects) > 0 && !slices.Contains(policy.JiraProjects, project) {
			return errors.New(i18n.T(i18n.Default, "ci.jiraProject", project))
		}
	}
	if in.Reason == "" && rbac.EnvMatches(policy.ReasonRequired, in.Env, env.Tier) {
		return errors.New(i18n.T(i18n.Default, "ci.reasonRequired", in.Env))
	}
	return nil
}

func deploymentIn(snap *catalog.Snapshot, service, env string) *catalog.Deployment {
	if svc := snap.Find(service); svc != nil {
		return svc.Envs[env]
	}
	return nil
}
