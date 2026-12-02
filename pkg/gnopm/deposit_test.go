package gnopm

import (
	"flag"
	"strings"
	"testing"
)

// TestDepositForCoversReleasesV0 is the measured case that parked a realm for
// good. The old rule sized every package at 4x its source lock, which gave
// gno.land/r/<addr>/releases/v0 (about 24 KB uploaded) a 10 GNOT ceiling,
// while its init() leaves 148421 bytes and needs 14842100ugnot on onyx-1
// (reproduced in gnolang/gno-fixes#548, TestEnableReleasesV0). The existing
// test only asked for the SOURCE lock, which 10 GNOT does cover, so it could
// not see that a realm's state is not proportional to its source.
func TestDepositForCoversReleasesV0(t *testing.T) {
	const needed = 14_842_100
	for _, bytes := range []int{22_500, 24_000, 24_999} {
		got := DepositFor("gno.land/r/g1magld5ptgzaktqcexxq0pgq5lmdf0kz6re8hlv/releases/v0", bytes)
		if got < needed {
			t.Errorf("DepositFor(realm, %d) = %d, below the %d releases/v0 needs", bytes, got, needed)
		}
	}
}

func TestDepositForRealmAndPure(t *testing.T) {
	cases := []struct {
		path  string
		bytes int
		want  int64
	}{
		{"gno.land/p/moul/x", 1, 5_000_000},
		{"gno.land/p/moul/x", 24_000, 10_000_000},
		{"gno.land/r/moul/x", 1, 50_000_000},
		{"gno.land/r/moul/x", 24_000, 50_000_000},
		{"gno.land/r/moul/x", 100_000, 201_000_000},
	}
	for _, c := range cases {
		if got := DepositFor(c.path, c.bytes); got != c.want {
			t.Errorf("DepositFor(%s, %d) = %d, want %d", c.path, c.bytes, got, c.want)
		}
	}
}

func TestMaxDepositFlag(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	d := &depositFlag{}
	fs.Var(d, "max-deposit", "")
	err := fs.Parse([]string{
		"-max-deposit", "30gnot",
		"-max-deposit", "gno.land/r/moul/a=20000000ugnot",
		"-max-deposit", "gno.land/r/g1x/b=7000000",
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		module, upload string
		want           int64
	}{
		{"gno.land/r/moul/a", "gno.land/r/moul/a", 20_000_000},
		// An override may name the canonical path of a package that moved.
		{"gno.land/r/moul/a", "gno.land/r/g1x/a", 20_000_000},
		// Or the upload path.
		{"gno.land/r/moul/b", "gno.land/r/g1x/b", 7_000_000},
		{"gno.land/p/moul/c", "gno.land/p/moul/c", 30_000_000},
	}
	for _, c := range cases {
		if got := d.For(c.module, c.upload, 1); got != c.want {
			t.Errorf("For(%s, %s) = %d, want %d", c.module, c.upload, got, c.want)
		}
	}
	var none *depositFlag
	if got := none.For("gno.land/r/x", "gno.land/r/x", 1); got != 50_000_000 {
		t.Errorf("no flag: %d, want the size rule", got)
	}
	for _, bad := range []string{"", "0", "-5gnot", "ten", "=5gnot", "1.5gnot"} {
		if err := (&depositFlag{}).Set(bad); err == nil {
			t.Errorf("Set(%q) accepted", bad)
		}
	}
	unused := d.unused([]plan{{pkg: Package{Module: "gno.land/r/moul/a"}, upload: "gno.land/r/moul/a"}})
	if len(unused) != 1 || unused[0] != "gno.land/r/g1x/b" {
		t.Errorf("unused = %v, want the b override", unused)
	}
}

// TestReparkDecision: a re-park replaces the parked blob, so it must only ever
// fire on this signer's own parked submission whose stamped ceiling is below
// what this run offers. Anything else, including an unreadable ceiling, is
// left alone, because an approver may be about to enable what is there.
func TestReparkDecision(t *testing.T) {
	const me = "g1magld5ptgzaktqcexxq0pgq5lmdf0kz6re8hlv"
	parked := func(creator, dep string) packageMeta {
		return packageMeta{Status: "inert", Creator: creator, MaxDeposit: dep, Pending: true}
	}
	cases := []struct {
		name    string
		m       packageMeta
		creator string
		want    int64
		ok      bool
		why     string
	}{
		{"releases/v0 on onyx", parked(me, "10000000ugnot"), me, 50_000_000, true, "re-parked at 50000000ugnot"},
		{"already enough", parked(me, "50000000ugnot"), me, 50_000_000, false, "already covers"},
		{"someone else's", parked("g1other", "1ugnot"), me, 50_000_000, false, "only that key"},
		{"live", packageMeta{Status: "live", Creator: me, MaxDeposit: "1ugnot"}, me, 50_000_000, false, "not parked"},
		{"live with a pending redeploy", packageMeta{Status: "live", Creator: me, Pending: true}, me, 50_000_000, false, "not parked"},
		{"unknown signer", parked(me, "1ugnot"), "", 50_000_000, false, "unknown"},
		{"unreadable", parked(me, "100foo"), me, 50_000_000, false, "unreadable"},
	}
	for _, c := range cases {
		ok, why := reparkDecision(c.m, c.creator, c.want)
		if ok != c.ok || !strings.Contains(why, c.why) {
			t.Errorf("%s: got (%v, %q), want (%v, ...%q...)", c.name, ok, why, c.ok, c.why)
		}
	}
}

// TestReparkPublishes: a re-park plan is an addpkg like any other, sent with
// its own ceiling, and a blocked one is not.
func TestReparkPublishes(t *testing.T) {
	pl := plan{state: StateParked, upload: "gno.land/r/moul/x", deposit: 77_000_000}
	if publishes(pl) {
		t.Error("a parked package publishes without -repark")
	}
	pl.repark = true
	if !publishes(pl) {
		t.Error("a re-park plan does not publish")
	}
	if pl.depositCeiling() != 77_000_000 {
		t.Errorf("ceiling %d, want the planned one", pl.depositCeiling())
	}
	pl.missing = []depBlock{{"gno.land/p/x", "absent"}}
	if publishes(pl) {
		t.Error("a blocked re-park publishes")
	}
}
