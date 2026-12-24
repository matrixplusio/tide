package settings

import (
	"reflect"
	"testing"
)

// Clearing an upstream's Kargo address makes it read-only. A blank token
// means "keep the stored one" to Save, so without dropUnused the old token
// would stay stored after its address was gone.
func TestClearingKargoForgetsItsToken(t *testing.T) {
	prev := &Upstreams{Items: []Upstream{
		{Name: "acme", KargoURL: "https://kargo.example.com", KargoToken: "old", KargoExpires: "2027-01-01", ArgoCDURL: "https://argocd.example.com", ArgoCDToken: "a"},
		{Name: "globex", KargoURL: "https://kargo.example.org", KargoToken: "kept", ArgoCDURL: "https://argocd.example.org", ArgoCDToken: "b"},
	}}
	next := &Upstreams{Items: []Upstream{
		{Name: "acme", KargoToken: Masked, KargoExpires: "2027-01-01", ArgoCDURL: "https://argocd.example.com", ArgoCDToken: Masked},
		{Name: "globex", KargoURL: "https://kargo.example.org", KargoToken: Masked, ArgoCDURL: "https://argocd.example.org", ArgoCDToken: Masked},
	}}
	// The order Save applies them in.
	keepSecrets(reflect.ValueOf(next), reflect.ValueOf(prev))
	next.dropUnused()

	if a := next.Items[0]; a.HasKargo() || a.KargoToken != "" || a.KargoExpires != "" || a.ArgoCDToken != "a" {
		t.Errorf("acme: %+v, want no Kargo token or date and the Argo CD token kept", a)
	}
	if g := next.Items[1]; !g.HasKargo() || g.KargoToken != "kept" {
		t.Errorf("globex: %+v, want its Kargo untouched", g)
	}
}
