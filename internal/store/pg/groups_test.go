package pg_test

import (
	"context"
	"slices"
	"testing"

	"tide/internal/access"
	"tide/internal/store/pg"
	"tide/internal/testdb"
)

// A group:<name> binding matches Tide members and an IdP group of the same
// name alike. The group page listed only the first, so a group held entirely
// through SSO showed "no members" while everyone in it had its grants.
func TestGroupPageShowsEveryoneTheGroupGrantsTo(t *testing.T) {
	s, _ := testdb.Setup(t)
	ctx := context.Background()
	const name = "release-approvers"
	sso := func(sub string, groups []string) int64 {
		t.Helper()
		id, _, err := s.Accounts.UpsertSSOUser(ctx, sub, sub, "", groups)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	alice := sso("oidc|alice", []string{name, "ops"}) // IdP only
	carol := sso("oidc|carol", []string{name})        // IdP and Tide
	sso("oidc|dave", []string{"ops"})                 // another group
	sso("oidc|erin", nil)                             // token without groups: idp_groups is JSON null
	frank := sso("oidc|frank", []string{name})        // disabled: still listed, the page marks it
	// Authorization compares group names exactly; a page that matched
	// regardless of case would list someone who has none of the grants.
	sso("oidc|grace", []string{"Release-Approvers"})
	bob, err := s.Accounts.CreateLocalUser(ctx, "bob", "bob", "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Access.CreateGroup(ctx, name, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Access.CreateGroup(ctx, "empty", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Access.AddMembers(ctx, name, []int64{bob, carol}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Accounts.SetDisabled(ctx, frank, true); err != nil {
		t.Fatal(err)
	}

	groups, err := s.Access.ListGroups(ctx)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string][3]int{}
	for _, g := range groups {
		counts[g.Name] = [3]int{g.MemberCount, g.LocalCount, g.SSOCount}
	}
	// alice, bob, carol, frank; carol counted once.
	if got, want := counts[name], [3]int{4, 2, 3}; got != want {
		t.Errorf("%s counts (all, local, sso) = %v, want %v", name, got, want)
	}
	if got := counts["empty"]; got != [3]int{} {
		t.Errorf("empty group counts = %v, want zeros", got)
	}

	members, err := s.Access.GroupMembers(ctx, s.Accounts, name)
	if err != nil {
		t.Fatal(err)
	}
	ids := []int64{}
	for _, u := range members {
		ids = append(ids, u.ID)
	}
	slices.Sort(ids)
	want := []int64{alice, carol, frank, bob}
	slices.Sort(want)
	if !slices.Equal(ids, want) {
		t.Errorf("members %v, want %v", ids, want)
	}

	// The page and authorization must agree on every user, not just on these
	// fixtures: whoever access.Subject puts in the group is listed, and
	// nobody else is.
	all, _, err := s.Accounts.ListUsers(ctx, pg.UserFilter{}, 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range all {
		grants := slices.Contains(access.Subject(&u).Groups, name)
		listed := slices.Contains(ids, u.ID)
		if grants != listed {
			t.Errorf("%s: authorization says in group %v, group page says %v", u.Sub, grants, listed)
		}
	}
}
