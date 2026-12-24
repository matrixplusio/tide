package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// gate lists who may touch what can change an upstream, for what the compiler
// cannot see: who opens a writer, who sends a request, who asks for a refresh.
// Names are resolved by type, so an import's alias, a dot import or a method
// value is the same name. "value T" is T made or declared other than as *T.
//
// A new line is a new way to change an upstream. It goes through Writable
// first, gets its case in the readonly_entries tests, and only then is added.
var gate = map[string][]string{
	// Opened by Build, for an upstream that has a Kargo, and nowhere else.
	up + "argocd.NewWriter":              {"internal/catalog/catalog.go Build"},
	up + "kargo.NewWriter":               {"internal/catalog/catalog.go Build"},
	up + "gitea.NewWriter":               {"internal/catalog/catalog.go Writer.Manifests", "internal/catalog/catalog.go Writer.Pipelines"},
	up + "gitlab.NewWriter":              {"internal/catalog/catalog.go Writer.Manifests", "internal/catalog/catalog.go Writer.Pipelines"},
	"value " + up + "argocd.Writer":      {"internal/upstream/argocd/argocd.go NewWriter"},
	"value " + up + "kargo.Writer":       {"internal/upstream/kargo/kargo.go NewWriter"},
	"value " + up + "gitea.Writer":       {"internal/upstream/gitea/gitea.go NewWriter"},
	"value " + up + "gitlab.Writer":      {"internal/upstream/gitlab/gitlab.go NewWriter"},
	"value tide/internal/catalog.Writer": {"internal/catalog/catalog.go Build"},

	// Commits to git.
	"(" + up + "repo.Pusher).Push":    {"internal/executor/scale.go Scale.Execute", "internal/server/api/v1/kargogen.go API.pushKargo"},
	"(*" + up + "gitea.Writer).Push":  nil,
	"(*" + up + "gitlab.Writer).Push": nil,

	// Argo CD re-reading git: a comparison, on writable upstreams, and the
	// poll of a scale already pushed, on any.
	"(*" + up + "argocd.Client).Refresh":       {"internal/plan/sync.go refreshApp", "internal/upstream/argocd/argocd.go Client.RefreshPushed"},
	"(*" + up + "argocd.Client).RefreshPushed": {"internal/executor/scale.go Scale.Poll"},
	up + "argocd.pushedKey":                    {"internal/upstream/argocd/argocd.go NewReadOnly", "internal/upstream/argocd/argocd.go Client.RefreshPushed"},
	up + "argocd.refreshParam":                 {"internal/upstream/argocd/argocd.go NewReadOnly", "internal/upstream/argocd/argocd.go Client.Refresh"},
	`"refresh"`:                                {"internal/upstream/argocd/argocd.go"},

	// Whatever sends a request.
	up[:len(up)-1] + ".DoJSON": {
		"internal/upstream/argocd/argocd.go Client.get",
		"internal/upstream/argocd/argocd.go Writer.RunResourceAction",
		"internal/upstream/argocd/argocd.go Writer.Sync",
		"internal/upstream/gitea/gitea.go Client.do",
		"internal/upstream/gitlab/gitlab.go Client.do",
		"internal/upstream/kargo/kargo.go Client.GetVersionInfo", // a POST that only reads
		"internal/upstream/kargo/kargo.go Client.get",
		"internal/upstream/kargo/kargo.go Writer.post",
	},
	up[:len(up)-1] + ".NewHTTPClient": {
		"internal/upstream/argocd/argocd.go New", "internal/upstream/kargo/kargo.go New",
		"internal/upstream/gitea/gitea.go New", "internal/upstream/gitea/gitea.go NewWriter",
		"internal/upstream/gitlab/gitlab.go New", "internal/upstream/gitlab/gitlab.go NewWriter",
		"internal/upstream/registry/registry.go New",
	},
	"(*net/http.Client).Do":             senders,
	"net/http.NewRequestWithContext":    senders,
	"net/http.NewRequest":               nil,
	"(*net/http.Client).Get":            nil,
	"(*net/http.Client).Head":           nil,
	"(*net/http.Client).Post":           nil,
	"(*net/http.Client).PostForm":       nil,
	"net/http.Get":                      nil,
	"net/http.Head":                     nil,
	"net/http.Post":                     nil,
	"net/http.PostForm":                 nil,
	"net/http.DefaultClient":            nil,
	"net/http.DefaultTransport":         {"internal/upstream/httpc.go NewHTTPClient"},
	"(*net/http.Transport).RoundTrip":   nil,
	"(net/http.RoundTripper).RoundTrip": {"internal/upstream/httpc.go measured.RoundTrip", "internal/upstream/httpc.go readOnly.RoundTrip"},
	"value net/http.Request":            nil,
	"value net/http.Transport":          nil,
	"value net/http.Client":             {"internal/upstream/httpc.go NewHTTPClient", "internal/notify/notify.go Notifier.client"},
}

const up = "tide/internal/upstream/"

var senders = []string{
	"internal/upstream/httpc.go DoJSON",
	"internal/upstream/argocd/argocd.go Client.Logs",
	"internal/upstream/registry/registry.go Client.fetch",
	"internal/upstream/registry/registry.go Client.token",
	"internal/notify/notify.go Notifier.send",
}

// program is Tide without its tests, ready to be type-checked a package at a
// time; what each imports is read from the build cache.
type program struct {
	fset  *token.FileSet
	imp   types.Importer
	files map[string][]string // import path → files, relative to the root
}

const root = "../.."

var theProgram *program

// loaded loads it once: neither test changes it, and they do not run in parallel.
func loaded(t *testing.T) *program {
	t.Helper()
	if theProgram == nil {
		theProgram = loadProgram(t)
	}
	return theProgram
}

func loadProgram(t *testing.T) *program {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", "list", "-export", "-deps",
		"-json=ImportPath,Dir,Export,GoFiles,Module", "./internal/...", "./cmd/...")
	cmd.Dir = root
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	p := &program{fset: token.NewFileSet(), files: map[string][]string{}}
	exports := map[string]string{}
	for dec := json.NewDecoder(strings.NewReader(string(out))); ; {
		var l struct {
			ImportPath string   `json:"ImportPath"`
			Dir        string   `json:"Dir"`
			Export     string   `json:"Export"`
			GoFiles    []string `json:"GoFiles"`
			Module     *struct {
				Main bool `json:"Main"`
			} `json:"Module"`
		}
		if err := dec.Decode(&l); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		exports[l.ImportPath] = l.Export
		if l.Module == nil || !l.Module.Main {
			continue
		}
		dir, err := filepath.Rel(abs, l.Dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range l.GoFiles {
			p.files[l.ImportPath] = append(p.files[l.ImportPath], filepath.ToSlash(filepath.Join(dir, f)))
		}
	}
	p.imp = importer.ForCompiler(p.fset, "gc", func(path string) (io.ReadCloser, error) {
		if exports[path] == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(exports[path])
	})
	return p
}

// use is one mention of something in the gate: what, and "file function".
type use struct{ what, where string }

// check type-checks one package with some files replaced or added, and
// returns the compiler's complaints and every use of what the gate lists.
func (p *program) check(t *testing.T, path string, edits map[string]string) (complaints []string, uses []use) {
	t.Helper()
	names := slices.Clone(p.files[path])
	for f := range edits {
		if !slices.Contains(names, f) {
			names = append(names, f)
		}
	}
	files := make([]*ast.File, 0, len(names))
	for _, name := range names {
		var src any
		if s, ok := edits[name]; ok {
			src = s
		}
		f, err := parser.ParseFile(p.fset, filepath.Join(root, name), src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: p.imp, Error: func(err error) { complaints = append(complaints, err.Error()) }}
	_, _ = conf.Check(path, p.fset, files, info) // reported through Error
	for i, f := range files {
		for _, d := range f.Decls {
			where := names[i]
			if fn, ok := d.(*ast.FuncDecl); ok {
				where += " " + funcName(fn)
			}
			for _, what := range mentions(path, d, info) {
				if _, ok := gate[what]; ok {
					uses = append(uses, use{what, where})
				}
			}
		}
	}
	return complaints, uses
}

func funcName(fn *ast.FuncDecl) string {
	if fn.Recv == nil {
		return fn.Name.Name
	}
	on := fn.Recv.List[0].Type
	if p, ok := on.(*ast.StarExpr); ok {
		on = p.X
	}
	if id, ok := on.(*ast.Ident); ok {
		return id.Name + "." + fn.Name.Name
	}
	return "?." + fn.Name.Name
}

func mentions(path string, d ast.Decl, info *types.Info) []string {
	var out []string
	pointee := map[*ast.Ident]bool{}
	ast.Inspect(d, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.StarExpr:
			switch x := n.X.(type) {
			case *ast.Ident:
				pointee[x] = true
			case *ast.SelectorExpr:
				pointee[x.Sel] = true
			}
		case *ast.BasicLit:
			// The parameter spelled out, on its own or inside a query.
			if s, err := strconv.Unquote(n.Value); path == up+"argocd" && err == nil && strings.Contains(s, "refresh") {
				out = append(out, `"refresh"`)
			}
		case *ast.Ident:
			switch o := info.Uses[n].(type) {
			case *types.Func:
				out = append(out, o.FullName())
			case *types.TypeName:
				if o.Pkg() != nil {
					name := o.Pkg().Path() + "." + o.Name()
					out = append(out, name)
					if !pointee[n] {
						out = append(out, "value "+name)
					}
				}
			case *types.Var, *types.Const:
				if o.Pkg() != nil && o.Parent() == o.Pkg().Scope() {
					out = append(out, o.Pkg().Path()+"."+o.Name())
				}
			}
		}
		return true
	})
	return out
}

func outside(uses []use) []string {
	var out []string
	for _, u := range uses {
		if !slices.Contains(gate[u.what], u.where) {
			out = append(out, u.where+" uses "+u.what)
		}
	}
	return out
}

func TestNothingReachesAnUpstreamAroundWritable(t *testing.T) {
	p := loaded(t)
	seen := map[use]bool{}
	for path := range p.files {
		complaints, uses := p.check(t, path, nil)
		if len(complaints) > 0 {
			t.Fatalf("%s does not type-check, so nothing is known about it: %v", path, complaints)
		}
		for _, u := range uses {
			seen[u] = true
		}
		for _, o := range outside(uses) {
			t.Error(o)
		}
	}
	// A line nothing matches is a rename the list missed, and a gate left open.
	for what, places := range gate {
		for _, where := range places {
			if what == "(*net/http.Client).Do" || what == "net/http.NewRequestWithContext" {
				continue // one list for the two
			}
			if !seen[use{what, where}] {
				t.Errorf("%s no longer uses %s: drop the line, or fix the name", where, what)
			}
		}
	}
	for _, where := range senders {
		if !seen[use{"(*net/http.Client).Do", where}] {
			t.Errorf("%s no longer sends a request", where)
		}
	}
}

// Each way around the gate that somebody has thought of, written the way it
// would be, and what stops it: the compiler, or the list above.
func TestWaysAroundWritableAreStopped(t *testing.T) {
	const (
		executor = "tide/internal/executor"
		added    = "internal/executor/added.go"
	)
	// body goes into a function of the executor holding a read client.
	inExecutor := func(imports, body string) map[string]string {
		return map[string]string{added: "package executor\n\nimport (\n\t\"context\"\n\t\"tide/internal/catalog\"\n" + imports +
			")\n\nfunc added(ctx context.Context, c *catalog.Clients) {\n" + body + "\n}\n"}
	}
	edit := func(file, from, to string) map[string]string {
		b, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(b), from) != 1 {
			t.Fatalf("%s: %q is not there once; the case tests nothing", file, from)
		}
		return map[string]string{file: strings.Replace(string(b), from, to, 1)}
	}
	method := func(pkg, imports, src string) map[string]string {
		return map[string]string{"internal/upstream/" + pkg + "/added.go": "package " + pkg + "\n\nimport (\n\t\"context\"\n" + imports + ")\n\n" + src}
	}
	const (
		argo = "\t\"tide/internal/upstream/argocd\"\n"
		web  = "\t\"net/http\"\n"
		urls = "\t\"net/url\"\n"
	)
	for _, tc := range []struct {
		name, path string
		edits      map[string]string
		compiler   string // what it says, or
		list       string // what the list names
	}{
		{"write with a read client", executor,
			inExecutor("", `_ = c.ArgoCD.Sync(ctx, "cart-dev", "", false)`), "no field or method Sync", ""},
		{"writer made from a read client", executor,
			inExecutor(argo, `_ = argocd.NewWriter(c.ArgoCD).Sync(ctx, "cart-dev", "", false)`), "not enough arguments in call to argocd.NewWriter", ""},
		{"writer opened with an address", executor,
			inExecutor(argo, `_ = argocd.NewWriter("https://argocd.example.com", "t", false).Sync(ctx, "cart-dev", "", false)`), "", up + "argocd.NewWriter"},
		{"writer opened through a dot import", executor,
			inExecutor("\t. \"tide/internal/upstream/argocd\"\n", `_ = NewWriter("https://argocd.example.com", "t", false).Sync(ctx, "cart-dev", "", false)`), "", up + "argocd.NewWriter"},
		{"writer from a read client through a dot import", executor,
			inExecutor("\t. \"tide/internal/upstream/argocd\"\n", `_ = NewWriter(c.ArgoCD).Sync(ctx, "cart-dev", "", false)`), "not enough arguments in call to NewWriter", ""},
		{"writer opened through an alias and a method value", executor,
			inExecutor("\tk \"tide/internal/upstream/kargo\"\n", `open := k.NewWriter; _ = open("https://kargo.example.com", "t", false)`), "", up + "kargo.NewWriter"},
		{"upstream writer made up", executor,
			inExecutor("", `_ = &catalog.Writer{Clients: c}`), "", "value tide/internal/catalog.Writer"},
		{"upstream writer made up with new", executor,
			inExecutor("", `_ = new(catalog.Writer)`), "", "value tide/internal/catalog.Writer"},

		{"request by hand over the client's transport", executor,
			inExecutor(web, `_, _ = c.ArgoCD.HTTP.Do((&http.Request{Method: "POST"}).WithContext(ctx))`), "c.ArgoCD.HTTP undefined", ""},
		{"request by hand over the client's own field", executor,
			inExecutor(web, `_, _ = c.ArgoCD.http.Do((&http.Request{Method: "POST"}).WithContext(ctx))`), "c.ArgoCD.http undefined", ""},
		{"request by hand over another transport", executor,
			inExecutor(web, `r := &http.Request{Method: "POST"}; _, _ = new(http.Client).Do(r.WithContext(ctx))`), "", "(*net/http.Client).Do"},
		{"request value by hand", executor,
			inExecutor(web, `_ = (&http.Request{Method: "POST"}).WithContext(ctx)`), "", "value net/http.Request"},

		{"commit with a read client", executor,
			edit("internal/executor/scale.go", "w.Manifests(cfg).Push(", "x.client(cfg).Push("), "no field or method Push", ""},
		{"scale commit without its check", executor,
			edit("internal/executor/scale.go", "p, w, err := x.parts(ctx, it)", "p, err := it.ScalePayload()"), "undefined: w", ""},
		{"pipeline commit without its check", "tide/internal/server/api/v1",
			edit("internal/server/api/v1/kargogen.go", "w, err := a.Hub.Writable(ctx, target.upstream)", "_, err = a.Hub.Named(ctx, target.upstream)"), "undefined: w", ""},
		{"git writer opened elsewhere", executor,
			inExecutor("\t\"tide/internal/upstream/gitlab\"\n", `_, _ = gitlab.NewWriter("https://git.example.com", "acme/apps", "t", false).Push(ctx, "main", "m", nil, nil)`), "", up + "gitlab.NewWriter"},

		{"new Kargo call by name", up + "kargo",
			method("kargo", "", `func (c *Client) Abort(ctx context.Context) error { return c.call(ctx, "AbortPromotion", nil, nil) }`), "c.call undefined", ""},
		{"new Kargo write on the read client", up + "kargo",
			method("kargo", "", `func (c *Client) Abort(ctx context.Context) error { return c.post(ctx, "/x", nil, nil) }`), "c.post undefined", ""},
		{"new Kargo request spelled out", up + "kargo",
			method("kargo", "\t\"tide/internal/upstream\"\n", `func (c *Client) Abort(ctx context.Context) error { return upstream.DoJSON(ctx, c.http, "POST", c.baseURL, nil, nil, nil) }`), "", up[:len(up)-1] + ".DoJSON"},

		{"refresh under another name", up + "argocd",
			method("argocd", urls, `func (c *Client) HardRefresh(ctx context.Context) error { return c.get(ctx, "/x", url.Values{"refresh": {"hard"}}, nil) }`), "", `"refresh"`},
		{"refresh written into the path", up + "argocd",
			method("argocd", "", `func (c *Client) HardRefresh(ctx context.Context) error { return c.get(ctx, "/x?refresh=hard", nil, nil) }`), "", `"refresh"`},
		{"the pushed scale's refresh used elsewhere", executor,
			inExecutor("", `_ = c.ArgoCD.RefreshPushed(ctx, "cart-dev")`), "", "(*" + up + "argocd.Client).RefreshPushed"},
		{"another plain refresh", executor,
			inExecutor("", `_ = c.ArgoCD.Refresh(ctx, "cart-dev")`), "", "(*" + up + "argocd.Client).Refresh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			complaints, uses := loaded(t).check(t, tc.path, tc.edits)
			if tc.compiler != "" {
				if !strings.Contains(strings.Join(complaints, "\n"), tc.compiler) {
					t.Errorf("compiler said %q, want %q", complaints, tc.compiler)
				}
				return
			}
			if len(complaints) > 0 {
				t.Fatalf("does not compile (%v), so the list was not what stopped it", complaints)
			}
			got := outside(uses)
			if !slices.ContainsFunc(got, func(s string) bool { return strings.HasSuffix(s, " uses "+tc.list) }) {
				t.Errorf("the list reported %q, want %s", got, tc.list)
			}
		})
	}
}
