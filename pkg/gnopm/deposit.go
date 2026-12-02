package gnopm

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// The storage-deposit ceiling a publish offers, and what to do about a parked
// package whose ceiling turned out too low.
//
// Under the inert submission policy the ceiling is decided once, at submit, and
// the chain stamps it into the parked gnomod.toml ([addpkg] max_deposit). The
// approver's MsgEnablePackage runs init() and charges the storage against that
// stamped number, so a ceiling below what init() writes is a package that can
// never go live, however many times it is approved. The only way out is a new
// submission with a higher ceiling, which is what -repark sends.

// depositFlag is -max-deposit: one ceiling for every package, or a ceiling for
// one package as path=amount. Repeatable, so both forms can be mixed; a
// per-package value wins over the global one.
type depositFlag struct {
	all    int64
	byPath map[string]int64
	raw    []string
}

func (d *depositFlag) String() string {
	if d == nil {
		return ""
	}
	return strings.Join(d.raw, ",")
}

func (d *depositFlag) Set(v string) error {
	path, amount, per := strings.Cut(v, "=")
	if !per {
		amount, path = v, ""
	}
	n, err := parseUgnot(amount)
	if err != nil {
		return err
	}
	if per {
		path = strings.TrimSpace(path)
		if path == "" {
			return fmt.Errorf("-max-deposit %q: empty package path before =", v)
		}
		if d.byPath == nil {
			d.byPath = map[string]int64{}
		}
		d.byPath[path] = n
	} else {
		d.all = n
	}
	d.raw = append(d.raw, v)
	return nil
}

// For is the ceiling for one package. module is the path the tree carries and
// upload the one it goes to on this chain; an override may name either, since
// the reader of a -path address run knows both.
func (d *depositFlag) For(module, upload string, bytes int) int64 {
	if d != nil {
		if n, ok := d.byPath[upload]; ok {
			return n
		}
		if n, ok := d.byPath[module]; ok {
			return n
		}
		if d.all > 0 {
			return d.all
		}
	}
	return DepositFor(upload, bytes)
}

// unused names overrides that matched no package in the plan, which is a typo
// until proven otherwise: a silent override is a ceiling nobody gets.
func (d *depositFlag) unused(plans []plan) []string {
	if d == nil {
		return nil
	}
	seen := map[string]bool{}
	for _, pl := range plans {
		seen[pl.pkg.Module], seen[pl.upload] = true, true
	}
	var out []string
	for p := range d.byPath {
		if !seen[p] {
			out = append(out, p)
		}
	}
	return out
}

// parseUgnot reads an amount as gnokey writes one, "15000000ugnot", plus the
// two forms a person types: a bare number of ugnot, and "15gnot".
func parseUgnot(s string) (int64, error) {
	s = strings.TrimSpace(s)
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "ugnot"):
		s = strings.TrimSuffix(s, "ugnot")
	case strings.HasSuffix(s, "gnot"):
		s, mult = strings.TrimSuffix(s, "gnot"), 1_000_000
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("deposit %q: want a positive amount such as 15000000ugnot or 15gnot", s)
	}
	return n * mult, nil
}

// packageMeta is the part of vm/qpkgmeta_json a re-park decision reads. The
// query reports a parked package's stamped creator and ceiling, which no other
// query can see: vm/qfile answers "not found" for a parked path.
type packageMeta struct {
	Path       string `json:"path"`
	Status     string `json:"status"`
	Creator    string `json:"creator"`
	MaxDeposit string `json:"max_deposit"`
	Pending    bool   `json:"pending"`
}

// packageMetaOf asks the chain for one path's metadata. ok is false where the
// chain does not serve the query at all, which is an answer, not an error.
func packageMetaOf(c *Chain, path string) (packageMeta, bool, error) {
	raw, err := c.ABCIQuery("vm/qpkgmeta_json", path)
	if err != nil {
		if answered(err) {
			return packageMeta{}, false, nil
		}
		return packageMeta{}, false, fmt.Errorf("asking %s about %s: %w", c.RPC, path, err)
	}
	var m packageMeta
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return packageMeta{}, false, fmt.Errorf("vm/qpkgmeta_json for %s: %w", path, err)
	}
	return m, true, nil
}

// reparkDecision says whether a parked package should be submitted again, and
// why not when it should not. want is the ceiling this run would offer.
//
// The keeper rule this leans on, gno.land/pkg/sdk/vm/keeper.go at
// v1.8.1-rc.1, AddPackage's inert branch:
//
//	if prior := gnostore.GetInertPackage(pkgPath); prior != nil {
//		...
//		if priorGm.AddPkg.Creator != creator.String() {
//			return ErrPkgAlreadyExists(...)
//		}
//	}
//	...
//	declared := params.DefaultDeposit
//	if !maxDeposit.IsZero() { ... declared = maxDeposit.String() }
//	stampGnomod(gm, memPkg, pkgPath, creator, ctx.BlockHeight(), declared)
//	...
//	gnostore.AddInertPackage(memPkg)
//
// "Same-submitter replacement stays allowed: it is the retry path after an
// enable fails". AddInertPackage is an unconditional Set, so a second
// submission from the same key replaces the parked bytes and their stamped
// ceiling, with no withdraw first. Another key is refused. A live package is
// never touched: this only ever looks at a path whose status is "inert".
func reparkDecision(m packageMeta, creator string, want int64) (bool, string) {
	switch {
	case m.Status != "inert":
		return false, "not parked on this chain (" + m.Status + ")"
	case creator == "":
		return false, "the signer's address is unknown, so whose submission this is cannot be checked"
	case m.Creator != creator:
		return false, "parked by " + m.Creator + "; only that key may replace it"
	}
	have, err := parseUgnot(m.MaxDeposit)
	if err != nil {
		// Unreadable is not "too low": guessing here re-sends a package an
		// approver may be about to enable.
		return false, fmt.Sprintf("parked ceiling %q is unreadable", m.MaxDeposit)
	}
	if have >= want {
		return false, fmt.Sprintf("parked ceiling %dugnot already covers the %dugnot this run offers", have, want)
	}
	return true, fmt.Sprintf("parked ceiling %dugnot, re-parked at %dugnot", have, want)
}
