package settings

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"tide/internal/audit"
	"tide/internal/crypto"
	"tide/internal/store/pg"
	"tide/internal/testdb"
	"tide/internal/validate"
)

// A secret that says nothing about what it is bound to is kept wherever the
// rest of the form points it, so a new one has to say so, or be listed here.
func TestEverySecretIsBoundToWhereItGoes(t *testing.T) {
	unbound := map[string]bool{
		"Channel.URL": true, // is itself the address
	}
	seen := 0
	var check func(typ reflect.Type)
	check = func(typ reflect.Type) {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if f.Type.Kind() == reflect.Slice && f.Type.Elem().Kind() == reflect.Struct && f.Type.Elem() != typ {
				check(f.Type.Elem())
			}
			if f.Tag.Get("secret") != "true" {
				continue
			}
			seen++
			name, bound := typ.Name()+"."+f.Name, f.Tag.Get("boundTo")
			if (bound == "") != unbound[name] {
				t.Errorf("%s: boundTo %q", name, bound)
			}
			for b := range strings.SplitSeq(bound, ",") {
				to, ok := typ.FieldByName(b)
				if bound != "" && (!ok || to.Type.Kind() != reflect.String && to.Type.Kind() != reflect.Bool) {
					t.Errorf("%s: bound to %q, which is no address or flag beside it", name, b)
				}
				// Filled in from top to bottom: one masked as well has to
				// have its value back by the time it is compared.
				if to.Tag.Get("secret") == "true" && to.Index[0] > i {
					t.Errorf("%s: %s has to come before it", name, b)
				}
			}
		}
	}
	for _, v := range []any{OIDC{}, Upstreams{}, PipelineRepo{}, AppsRepo{}, Notify{}} {
		check(reflect.TypeOf(v))
	}
	if seen != 8 {
		t.Errorf("%d secrets found, want 8: is a section missing from the list above?", seen)
	}
}

// Save is the last to decide, whoever calls it and whatever was checked before.
func TestSaveRefusesAMaskItMayNotKeep(t *testing.T) {
	s, _ := testdb.Setup(t)
	box, err := crypto.New("ZGV2LW9ubHktZW5jcnlwdGlvbi1rZXktMzItYnl0ZXM=")
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{PG: s, Box: box}
	ctx := context.Background()
	save := func(section string, v any) error {
		return s.Tx(ctx, func(tx *pg.Store) error {
			return store.Save(ctx, tx, audit.Actor{Sub: "test", Name: "test"}, section, v)
		})
	}
	refused := func(t *testing.T, err error, field string) {
		t.Helper()
		var fields validate.Errors
		if !errors.As(err, &fields) || len(fields) != 1 || fields[0].Field != field {
			t.Errorf("got %v, want only %s refused", err, field)
		}
	}
	up := func(url, token string) *Upstreams {
		return &Upstreams{Items: []Upstream{{Name: "acme", ArgoCDURL: url, ArgoCDToken: token}}}
	}
	const home, away = "https://argocd.example.com", "https://argocd.example.org"

	t.Run("nothing stored yet", func(t *testing.T) {
		refused(t, save(SectionUpstreams, up(home, Masked)), "items.0.argocdToken")
		if err := store.Load(ctx, SectionUpstreams, &Upstreams{}); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("the mask was stored: %v", err)
		}
	})
	if err := save(SectionUpstreams, up(home, "t0ken")); err != nil {
		t.Fatal(err)
	}
	t.Run("new address", func(t *testing.T) {
		refused(t, save(SectionUpstreams, up(away, Masked)), "items.0.argocdToken")
	})
	t.Run("new bot", func(t *testing.T) {
		refused(t, save(SectionNotify, &Notify{Channels: []Channel{{Name: "tg", Kind: "telegram", Secret: Masked, ChatID: "-100123"}}}), "channels.0.secret")
	})
	var got Upstreams
	if err := store.Load(ctx, SectionUpstreams, &got); err != nil {
		t.Fatal(err)
	}
	if u := got.Items[0]; u.ArgoCDURL != home || u.ArgoCDToken != "t0ken" {
		t.Errorf("stored %+v, want it untouched", u)
	}
	t.Run("new address, blank", func(t *testing.T) {
		if err := save(SectionUpstreams, up(away, "")); err != nil {
			t.Fatal(err)
		}
		var got Upstreams
		if err := store.Load(ctx, SectionUpstreams, &got); err != nil {
			t.Fatal(err)
		}
		if got.Items[0].ArgoCDToken != "" {
			t.Error("the token followed to the new address")
		}
	})
}
