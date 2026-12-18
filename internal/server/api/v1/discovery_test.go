package v1

import (
	"testing"

	"tide/internal/settings"
)

// Pointing an environment at a CI token is using that token, so it needs
// the permission that manages tokens; keeping or dropping one does not.
func TestDiscoveryTakenOnlyWhenATokenIsNewlyUsed(t *testing.T) {
	env := func(name, token string) settings.Environment {
		return settings.Environment{Name: name, Discover: token}
	}
	prev := settings.Environments{Items: []settings.Environment{env("dev", "tok-a"), env("qa", "")}}
	for _, c := range []struct {
		name string
		next []settings.Environment
		want bool
	}{
		{"unchanged", []settings.Environment{env("dev", "tok-a"), env("qa", "")}, false},
		{"turned off", []settings.Environment{env("dev", ""), env("qa", "")}, false},
		{"turned on", []settings.Environment{env("dev", "tok-a"), env("qa", "tok-a")}, true},
		{"switched token", []settings.Environment{env("dev", "tok-b"), env("qa", "")}, true},
		{"renamed environment", []settings.Environment{env("dev2", "tok-a")}, true},
		{"padded but the same", []settings.Environment{env(" dev ", " tok-a ")}, false},
	} {
		if got := discoveryTaken(prev, settings.Environments{Items: c.next}); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
