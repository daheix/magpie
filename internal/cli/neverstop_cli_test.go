package cli

import (
	"strings"
	"testing"
)

// magpie provider set alwaysfree=yes marks a provider that serves forever
// with no allowance to run out of (NVIDIA NIM, kado); show says so,
// alwaysfree=no takes it back, and any other value is refused and leaves
// the saved one alone.
func TestProviderSetAlwaysFree(t *testing.T) {
	groupsHome(t)
	if _, err := printed(t, func() error { return providerCmd([]string{"provider", "set", "a", "alwaysfree=yes"}) }); err != nil {
		t.Fatal(err)
	}
	if p := mustFind(t, "a"); !p.AlwaysFree {
		t.Fatalf("alwaysfree=yes: %+v", p)
	}
	out, err := printed(t, func() error { return providerCmd([]string{"provider", "a"}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "no allowance to run out of") {
		t.Fatalf("show doesn't say it never runs out:\n%s", out)
	}
	for _, v := range []string{"maybe", "--help"} {
		err := providerCmd([]string{"provider", "set", "a", "alwaysfree=" + v})
		if err == nil || !strings.Contains(err.Error(), "alwaysfree=yes|no") {
			t.Errorf("alwaysfree=%q: %v", v, err)
		}
		if !mustFind(t, "a").AlwaysFree {
			t.Errorf("a refused alwaysfree=%q turned it off", v)
		}
	}
	if _, err := printed(t, func() error { return providerCmd([]string{"provider", "set", "a", "alwaysfree=no"}) }); err != nil {
		t.Fatal(err)
	}
	if mustFind(t, "a").AlwaysFree {
		t.Fatal("alwaysfree=no left it on")
	}
}

// magpie group set neverstop=yes runs a group under the never-stop loop
// rules; show says so, neverstop=no takes it back, and any other value is
// refused.
func TestGroupSetNeverStop(t *testing.T) {
	groupsHome(t)
	g, err := addGroup("ns", []string{"models=a/m", "neverstop=yes"})
	if err != nil {
		t.Fatal(err)
	}
	if !g.NeverStop {
		t.Fatalf("neverstop=yes: %+v", g)
	}
	out, err := stdoutOf(t, func() error { return groupCmd([]string{"group", "ns"}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "failures never end the request") {
		t.Fatalf("show doesn't say it never stops:\n%s", out)
	}
	if err := groupCmd([]string{"group", "set", "ns", "neverstop=maybe"}); err == nil || !strings.Contains(err.Error(), "neverstop=yes|no") {
		t.Fatalf("neverstop=maybe: %v", err)
	}
	g, err = setGroup("ns", []string{"neverstop=no"})
	if err != nil {
		t.Fatal(err)
	}
	if g.NeverStop {
		t.Fatal("neverstop=no left it on")
	}
}
