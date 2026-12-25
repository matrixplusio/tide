package v1

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"

	"tide/internal/audit"
	"tide/internal/executor"
	"tide/internal/release"
	"tide/internal/server/api/errcode"
	"tide/internal/upstream"
	"tide/internal/upstream/repo"
)

// How long a request that changes an upstream may take in all. A request keeps
// to the settings it began with, so this is also how long it can go on writing
// to an upstream that has been made read-only meanwhile. Past it nothing more
// is sent and what is under way is given up on. Variables for the tests only.
var (
	// One item is a handful of calls: the limit of every other request that
	// talks to an upstream.
	decideLimit = upstreamTimeout
	// A batch is up to fifty items one after another, and a push first
	// rebuilds the catalog, which alone may take 45 seconds. Under the minute
	// most proxies wait and the server's own 90 seconds, so that the answer
	// still arrives.
	bulkLimit = 50 * time.Second
)

// auditLimit bounds writing down what a request did once its own time is up.
const auditLimit = 5 * time.Second

// auditDone records what was already done upstream. Neither the deadline nor
// the caller hanging up may lose it.
func (a *API) auditDone(ctx context.Context, actor audit.Actor, action, target, jira string, detail map[string]any) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditLimit)
	defer cancel()
	if err := a.PG.Audit.Write(ctx, actor, action, target, jira, detail); err != nil {
		zap.L().Error("audit: a change made upstream was not recorded", zap.String("action", action), zap.String("target", target), zap.Error(err))
	}
}

// auditDecision records a decision on an item's rollouts that ended in err:
// all of it, or as far as it got. One that changed nothing leaves no record.
func (a *API) auditDecision(ctx context.Context, actor audit.Actor, rel *release.Release, detail map[string]any, err error) {
	if err != nil {
		var part *executor.ActError
		if !errors.As(err, &part) {
			return
		}
		detail["incomplete"], detail["done"] = true, append([]string{}, part.Done...)
		if part.Unsure != "" {
			detail["unknown"] = part.Unsure
		}
	}
	a.auditDone(ctx, actor, "release.rollout", rel.ID, rel.JiraTicket, detail)
}

// decisionErr says how far a decision got when time ran out; any other error
// is passed on as it is.
func decisionErr(err error) error {
	if !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var part *executor.ActError
	if !errors.As(err, &part) {
		return errcode.WrapKey(errcode.UpstreamTimeout, err, "r.rolloutTimedOut")
	}
	done := strings.Join(part.Done, ", ")
	switch {
	case part.Unsure == "":
		return errcode.WrapKey(errcode.UpstreamTimeout, err, "r.rolloutPartly", done)
	case done == "":
		return errcode.WrapKey(errcode.UpstreamTimeout, err, "r.rolloutUnsure", part.Unsure)
	}
	return errcode.WrapKey(errcode.UpstreamTimeout, err, "r.rolloutPartlyUnsure", done, part.Unsure)
}

// pushUnsure reports whether a push that ended in err may be in the repository.
func pushUnsure(err error) bool {
	var asked *repo.CommitError
	return errors.As(err, &asked) && upstream.Unsure(asked.Err)
}

// pushErr is decisionErr for a push, which is one commit or none.
func pushErr(err error) error {
	switch {
	case !errors.Is(err, context.DeadlineExceeded):
		return err
	case pushUnsure(err):
		return errcode.WrapKey(errcode.UpstreamTimeout, err, "kargogen.pushUnsure")
	}
	return errcode.WrapKey(errcode.UpstreamTimeout, err, "kargogen.pushTimedOut")
}
