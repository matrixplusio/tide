package v1

import (
	"archive/zip"
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"tide/internal/catalog"
	"tide/internal/i18n"
	"tide/internal/kargogen"
	"tide/internal/server/api/errcode"
	"tide/internal/server/api/respond"
	"tide/internal/settings"
	"tide/internal/upstream/gitea"
	"tide/internal/upstream/gitlab"
	pusher "tide/internal/upstream/repo"
)

// generateKargo previews the Kargo pipeline for one business domain, or for
// all of them. It generates and returns text; nothing is written anywhere.
func (a *API) generateKargo(c *gin.Context) {
	p := newParams(c)
	domain := p.text("domain", 128)
	project := p.text("project", 128)
	upstream := p.text("upstream", 64)
	if err := p.err(); err != nil {
		respond.Fail(c, err)
		return
	}
	res, snap, cfg, err := a.kargoPlan(c.Request.Context(), upstream, domain, project)
	if err != nil {
		respond.Fail(c, err)
		return
	}
	// pushable is here, not read off the settings by the page: whoever may
	// generate need not be allowed to read the repository's configuration.
	respond.OK(c, gin.H{
		"result":    res,
		"domains":   domainsOf(snap),
		"at":        snap.At,
		"pushable":  cfg.repo.Configured(),
		"upstream":  cfg.upstream,
		"upstreams": upstreamNames(snap),
	})
}

// downloadKargo returns the same files as a zip. Not under the response
// envelope: it is a file, and a browser downloading it has nowhere to put a
// `code` field.
func (a *API) downloadKargo(c *gin.Context) {
	p := newParams(c)
	domain := p.text("domain", 128)
	project := p.text("project", 128)
	upstream := p.text("upstream", 64)
	if err := p.err(); err != nil {
		respond.Fail(c, err)
		return
	}
	res, _, cfg, err := a.kargoPlan(c.Request.Context(), upstream, domain, project)
	if err != nil {
		respond.Fail(c, err)
		return
	}
	files := res.Files()
	if len(files) == 0 {
		respond.Fail(c, errcode.NewKey(errcode.NotFound, "kargogen.nothingToGenerate"))
		return
	}

	name := "kargo-pipeline-" + cfg.upstream
	if domain != "" {
		name += "-" + domain
	}
	c.Header("Content-Type", "application/zip")
	c.Header("Content-Disposition", `attachment; filename="`+name+`.zip"`)
	z := zip.NewWriter(c.Writer)
	for _, f := range files {
		// A fixed timestamp keeps the archive byte-identical between two runs
		// over the same catalog, so "did anything change" is answerable by
		// comparing files rather than by reading them.
		w, err := z.CreateHeader(&zip.FileHeader{Name: f.Path, Method: zip.Deflate,
			Modified: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)})
		if err != nil {
			break
		}
		if _, err := w.Write([]byte(f.YAML)); err != nil {
			break
		}
	}
	_ = z.Close()
}

// planTarget is the upstream a plan was made for and the repository that
// serves it (the zero value when none does).
type planTarget struct {
	upstream string
	repo     settings.PipelineRepo
}

// kargoPlan runs the generator over the current catalog, for one upstream:
// each site's Kargo reads its own pipelines. An empty upstream is the first
// one, which is what every caller meant before there was a second.
func (a *API) kargoPlan(ctx context.Context, upstream, domain, project string) (kargogen.Result, *catalog.Snapshot, planTarget, error) {
	// Fresh: the generated pipeline describes what is deployed right now, and
	// a stale snapshot would silently leave out a service somebody added
	// minutes ago. This is not a page anyone opens repeatedly.
	snap, err := a.Hub.Snapshot(ctx, true)
	if err != nil {
		return kargogen.Result{}, nil, planTarget{}, err
	}
	envs, err := a.Settings.Environments(ctx)
	if err != nil {
		return kargogen.Result{}, nil, planTarget{}, err
	}
	cat, err := a.Settings.Catalog(ctx)
	if err != nil {
		return kargogen.Result{}, nil, planTarget{}, err
	}
	repoCfg, upstream, err := a.Settings.PipelineRepoFor(ctx, upstream)
	if err != nil {
		return kargogen.Result{}, nil, planTarget{}, err
	}
	if !slices.Contains(upstreamNames(snap), upstream) {
		return kargogen.Result{}, nil, planTarget{}, errcode.NewKey(errcode.NotFound, "s.unknownUpstream", upstream)
	}
	// A service parked at zero replicas has no running container and so no
	// image in the catalog, which would drop it from the pipeline without
	// anyone noticing. Generating is a deliberate action, not a page load, so
	// it can afford to go and ask what git says those services should run.
	a.desiredImages(ctx, snap)
	// The labels Tide reads the catalog by are the labels the generated
	// stages should carry: a promotion policy selecting on them then means the
	// same thing as a filter on the services page.
	strategy, pattern := repoCfg.Selection()
	return kargogen.Generate(snap, envs, kargogen.Options{
		Upstream:      upstream,
		Domain:        domain,
		Project:       project,
		ProjectPrefix: !repoCfg.BareDomain,
		NamePrefix:    repoCfg.ProjectNamePrefix,
		ImageStrategy: strategy,
		ImageName:     repoCfg.ImageEntry(),
		TagPattern:    pattern,
		ServiceLabel:  labelOrDefault(cat.ServiceLabel, "tide.io/service"),
		EnvLabel:      labelOrDefault(cat.EnvLabel, "tide.io/env"),
	}), snap, planTarget{upstream: upstream, repo: repoCfg}, nil
}

// upstreamNames lists the upstreams in the catalog, in settings order.
func upstreamNames(snap *catalog.Snapshot) []string {
	out := make([]string, 0, len(snap.Upstreams))
	for _, u := range snap.Upstreams {
		out = append(out, u.Name)
	}
	return out
}

// labelOrDefault ignores the pseudo-labels that mean "read this from the Argo
// CD project rather than from a label": they are not label keys and cannot be
// written onto a stage.
func labelOrDefault(key, fallback string) string {
	if key == "" || strings.Contains(key, ":") {
		return fallback
	}
	return key
}

// domainsOf lists the business domains in the catalog with how many services
// each holds, so the page can offer a choice without generating everything
// first.
func domainsOf(snap *catalog.Snapshot) []gin.H {
	count := map[string]int{}
	for _, s := range snap.Services {
		if s.Domain != "" {
			count[s.Domain]++
		}
	}
	names := make([]string, 0, len(count))
	for n := range count {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]gin.H, 0, len(names))
	for _, n := range names {
		out = append(out, gin.H{"name": n, "services": count[n]})
	}
	return out
}

// pushKargo commits the generated pipeline to the configured repository, in
// one commit. It writes text into git and nothing into a cluster: Argo CD
// applies it afterwards, which is what keeps the cluster and the repository
// telling the same story.
func (a *API) pushKargo(c *gin.Context) {
	var req struct {
		Upstream string `json:"upstream"`
		Domain   string `json:"domain"`
		Project  string `json:"project"`
		// Message overrides the commit message; empty takes the default.
		Message string `json:"message"`
	}
	if err := bindJSON(c, &req); err != nil {
		respond.Fail(c, err)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), bulkLimit)
	defer cancel()

	domain, project := strings.TrimSpace(req.Domain), strings.TrimSpace(req.Project)
	res, snap, target, err := a.kargoPlan(ctx, strings.TrimSpace(req.Upstream), domain, project)
	if err == nil {
		// A plan cut short by the deadline is not the whole of one: reading
		// the manifests leaves out what it could not read.
		err = ctx.Err()
	}
	if err != nil {
		respond.Fail(c, pushErr(err))
		return
	}
	// A read-only upstream has no Kargo to apply a pipeline to, and pruning
	// on its behalf would delete what a site with one still uses.
	if readOnly(snap, target.upstream) {
		respond.Fail(c, errcode.NewKey(errcode.NotManagedByKargo, "kargogen.readOnly", target.upstream))
		return
	}
	// Never another site's repository: an upstream without its own entry
	// has nowhere to push to, and that is the answer.
	cfg := target.repo
	if !cfg.Configured() {
		respond.Fail(c, errcode.NewKey(errcode.NoUpstreams, "kargogen.repoNotConfigured"))
		return
	}
	// An upstream that did not answer produces an empty list of Applications,
	// which is indistinguishable from an upstream that genuinely holds none.
	// Pushing the second is right — Argo CD decides what exists, and what it
	// no longer has should go. Pushing the first deletes a working pipeline
	// because a network was down for a moment, and with pruning on that
	// reaches the cluster before anybody sees it.
	//
	// So: nothing at all while an upstream is unreachable. Deleting is only
	// allowed on an answer.
	if down := unreachable(snap, target.upstream); down != "" {
		respond.Fail(c, errcode.NewKey(errcode.UpstreamError, "kargogen.upstreamDown", down))
		return
	}
	files := res.Files()
	if len(files) == 0 {
		respond.Fail(c, errcode.NewKey(errcode.NotFound, "kargogen.nothingToGenerate"))
		return
	}

	prefix := strings.Trim(cfg.PathPrefix, "/")
	out := make([]pusher.File, 0, len(files))
	for _, f := range files {
		path := f.Path
		if prefix != "" {
			path = prefix + "/" + path
		}
		out = append(out, pusher.File{Path: path, Content: f.YAML})
	}

	message := strings.TrimSpace(req.Message)
	if message == "" {
		message = defaultCommitMessage(domain, project, res)
	}
	// By the settings, like every other change, not only by the catalog the
	// pipeline was generated from.
	w, err := a.Hub.Writable(ctx, target.upstream)
	if err != nil {
		respond.Fail(c, pushErr(err))
		return
	}
	commit, err := w.Pipelines(cfg).Push(ctx, cfg.Branch, message, out, pruneScope(prefix, domain, project, res))
	detail := map[string]any{
		"upstream": target.upstream, "pathPrefix": prefix, "provider": cfg.Host(), "project": cfg.Project, "branch": cfg.Branch,
		"files": len(out), "stages": res.Stages, "warehouses": res.Warehouses,
	}
	if err != nil {
		if pushUnsure(err) {
			detail["incomplete"], detail["unknown"] = true, "commit"
			a.auditDone(ctx, currentUser(c).Actor(), "kargo.push", req.Domain, "", detail)
		}
		respond.Fail(c, pushErr(err))
		return
	}
	detail["commit"] = commit.ID
	a.auditDone(ctx, currentUser(c).Actor(), "kargo.push", req.Domain, "", detail)
	respond.OK(c, gin.H{"commit": commit, "branch": cfg.Branch, "files": len(out), "result": res, "upstream": target.upstream})
}

// readOnly reports whether upstream was built without a Kargo. One the
// catalog does not know counts as read-only: only an answer allows a push.
func readOnly(snap *catalog.Snapshot, upstream string) bool {
	if snap == nil {
		return true
	}
	for _, u := range snap.Upstreams {
		if u.Name == upstream {
			return !u.KargoConfigured
		}
	}
	return true
}

// unreachable names upstream if its Argo CD did not answer while this
// snapshot was built, or "" when it did. Only that one: a push writes only
// its own site's pipelines, and the other site being down says nothing
// about them — refusing anyway would let one site's outage stop the other's
// changes.
func unreachable(snap *catalog.Snapshot, upstream string) string {
	if snap == nil {
		return "no catalog"
	}
	for _, u := range snap.Upstreams {
		if u.Name == upstream && !u.ArgoCDOK {
			return u.Name + ": " + shorten(u.ArgoCDError)
		}
	}
	return ""
}

// pruneScope names the directories this push is authoritative over, so that
// what the generator no longer emits is deleted rather than left for Argo CD
// to go on applying. A warehouse whose file stopped being generated because
// the service now builds into a different repository keeps creating freight
// from the old one otherwise, and nothing about the cluster says why.
//
// Generating everything owns the whole tree, which is what lets a domain that
// has no services left disappear. Generating a part — one domain, one line,
// or one of each — owns exactly the directories it produced; naming their
// parent instead would delete every other project in the same commit, and
// with pruning on the cluster would follow within seconds.
func pruneScope(prefix, domain, project string, res kargogen.Result) []string {
	if domain == "" && project == "" {
		return []string{prefix}
	}
	out := make([]string, 0, len(res.Domains))
	for _, d := range res.Domains {
		if prefix == "" {
			out = append(out, d.Name)
			continue
		}
		out = append(out, prefix+"/"+d.Name)
	}
	return out
}

// defaultCommitMessage says what changed in the subject, because a repository
// full of "update pipeline" tells nobody anything six months later.
func defaultCommitMessage(domain, project string, res kargogen.Result) string {
	what := i18n.T(i18n.Default, "kargogen.commitAll")
	switch {
	case domain != "" && project != "":
		what = project + "-" + domain
	case project != "":
		what = project
	case domain != "":
		what = domain
	}
	return i18n.T(i18n.Default, "kargogen.commitMessage", what, res.Warehouses, res.Stages)
}

// appsRepoClient is pipelineRepoClient for the manifest repository, which has its own
// credentials on purpose: which repositories Tide can write is meant to be
// readable off one page, not inherited.
func appsRepoClient(cfg settings.AppsRepo) pusher.Reader {
	if cfg.Host() == settings.ProviderGitea {
		return gitea.New(cfg.BaseURL, cfg.Project, cfg.Token, false)
	}
	return gitlab.New(cfg.BaseURL, cfg.Project, cfg.Token, false)
}

// pipelineRepoClient reads the configured host; committing to it takes a
// catalog.Writer.
func pipelineRepoClient(cfg settings.PipelineRepo) pusher.Reader {
	if cfg.Host() == settings.ProviderGitea {
		return gitea.New(cfg.BaseURL, cfg.Project, cfg.Token, false)
	}
	return gitlab.New(cfg.BaseURL, cfg.Project, cfg.Token, false)
}

// shorten keeps an upstream's own words but not all of them; a host's error
// body can be long and this one ends up on a page.
func shorten(s string) string {
	const limit = 300
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "…"
}

// kargoRepoIdentity says who the configured token belongs to. The page shows
// it because a token is an opaque string: "which account will these commits
// be authored by" cannot be read off it, and the answer only matters before
// anything has been pushed.
func (a *API) kargoRepoIdentity(c *gin.Context) {
	ctx := c.Request.Context()
	p := newParams(c)
	upstream := p.text("upstream", 64)
	if err := p.err(); err != nil {
		respond.Fail(c, err)
		return
	}
	cfg, _, err := a.Settings.PipelineRepoFor(ctx, upstream)
	if err != nil {
		respond.Fail(c, err)
		return
	}
	if !cfg.Configured() {
		respond.OK(c, nil)
		return
	}
	tctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
	defer cancel()
	id, err := pipelineRepoClient(cfg).Whoami(tctx)
	if err != nil {
		// Not a failure of the page: the settings are there, the host is not
		// answering. Saying so beats an error state over the whole form.
		respond.OK(c, gin.H{"error": publicError(ctx, err)})
		return
	}
	respond.OK(c, id)
}

// desiredImages replaces every deployment's image with the one its manifests
// ask for, rather than the one its pods happen to be running.
//
// The catalog reads status.summary.images, which is what is running now. For
// everything the catalog is for — what version is live, is it healthy — that
// is the right answer. For generating a warehouse it is the wrong one: a
// warehouse exists to discover the images a service will pull next, so it has
// to subscribe to the repository the manifests point at. The two differ
// exactly when somebody has changed the manifests and the change has not
// rolled out yet — which is precisely when a pipeline is being regenerated.
//
// Cost is one call per deployment instead of a handful. That is affordable
// here and nowhere else: this runs when an administrator presses generate,
// not on the path that builds the catalog every minute.
func (a *API) desiredImages(ctx context.Context, snap *catalog.Snapshot) {
	type todo struct {
		d   *catalog.Deployment
		env string
	}
	var work []todo
	for i := range snap.Services {
		for env, d := range snap.Services[i].Envs {
			if d != nil && d.Workload && d.App != "" {
				work = append(work, todo{d, env})
			}
		}
	}
	if len(work) == 0 {
		return
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, w := range work {
		wg.Add(1)
		go func(w todo) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			c, err := a.Hub.ClientsFor(ctx, w.env)
			if err != nil {
				return
			}
			images, err := c.ArgoCD.ImagesFromManifests(ctx, w.d.App)
			if err != nil || len(images) == 0 {
				// Keep whatever the catalog had: an Application whose
				// manifests cannot be read is better described by the image
				// its pods are running than by nothing at all.
				zap.L().Warn("kargo: no image in the desired manifests",
					zap.String("app", w.d.App), zap.Error(err))
				return
			}
			mu.Lock()
			w.d.Images = images
			w.d.Image, w.d.Tag = splitImageRef(images[0])
			mu.Unlock()
		}(w)
	}
	wg.Wait()
}

// splitImageRef separates "repo:tag" without mistaking a registry port for a
// tag: a colon before the last slash belongs to the host.
func splitImageRef(ref string) (repo, tag string) {
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i], ref[i+1:]
	}
	return ref, ""
}
