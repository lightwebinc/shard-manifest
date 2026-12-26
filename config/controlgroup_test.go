package config

import (
	"net"
	"testing"

	"github.com/lightwebinc/shard-common/shard"
)

func groupAddr(prefix uint16) net.IP {
	return shard.GroupAddr(prefix, shard.DefaultGroupID, shard.GroupBeacon)
}

// BRC-126 §Beacon Scopes and BRC-129 §Source Mode and Address Range put the
// 0xFFFD control group on FF0X::B under SSM: FF05::B:FFFD at site scope,
// FF0E::B:FFFD at global scope, joined as (S,G) by consumers.
func TestControlGroupPrefixes_SSMUsesFF0XB(t *testing.T) {
	for _, tc := range []struct {
		scope string
		want  uint16
		addr  string
	}{
		{"site", 0xFF05, "ff05::b:fffd"},
		{"global", 0xFF0E, "ff0e::b:fffd"},
	} {
		got, err := ControlGroupPrefixes(ControlGroupDerived, "ssm", tc.scope)
		if err != nil {
			t.Fatalf("scope %s: %v", tc.scope, err)
		}
		if len(got) != 1 || got[0] != tc.want {
			t.Fatalf("scope %s under ssm: prefixes = %#04x, want [%#04x]", tc.scope, got, tc.want)
		}
		if ip := groupAddr(got[0]); !ip.Equal(net.ParseIP(tc.addr)) {
			t.Errorf("scope %s under ssm: group = %s, want %s", tc.scope, ip, tc.addr)
		}
	}
}

// The same derivation through the Config the sender actually reads.
func TestControlGroupDestPrefixes_SSMSiteIsFF05(t *testing.T) {
	c := &Config{ManifestScope: "site", SourceMode: "ssm", ControlGroupCompat: ControlGroupDerived}
	got, err := c.ControlGroupDestPrefixes()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != 0xFF05 {
		t.Fatalf("derived dest prefixes = %#04x, want [0xFF05]", got)
	}
	// ScopePrefixes stays the raw any-source scope-table lookup.
	raw, err := c.ScopePrefixes()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 1 || raw[0] != 0xFF05 {
		t.Fatalf("ScopePrefixes = %#04x, want [0xff05]", raw)
	}
}

// ASM is unchanged in every compat mode.
func TestControlGroupPrefixes_ASMUnchanged(t *testing.T) {
	for scope, want := range Scopes {
		for _, compat := range ControlGroupCompatValues {
			got, err := ControlGroupPrefixes(compat, "asm", scope)
			if err != nil {
				t.Fatalf("compat %s scope %s: %v", compat, scope, err)
			}
			if len(got) != 1 || got[0] != want {
				t.Errorf("compat %s scope %s under asm: prefixes = %#04x, want [%#04x]",
					compat, scope, got, want)
			}
		}
	}
}

// The default, "asm-only", never consults -source-mode.
func TestControlGroupDestPrefixes_DefaultIsASMOnly(t *testing.T) {
	c := &Config{ManifestScope: "site", SourceMode: "ssm", ControlGroupCompat: ControlGroupASMOnly}
	got, err := c.ControlGroupDestPrefixes()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != 0xFF05 {
		t.Fatalf("asm-only under ssm: prefixes = %#04x, want [0xff05]", got)
	}
}

// "both" deduplicates: the scope-table and derived prefixes are the same
// FF0X::B prefix, so it yields one group.
func TestControlGroupDestPrefixes_BothIsOneGroup(t *testing.T) {
	c := &Config{ManifestScope: "site", SourceMode: "ssm", ControlGroupCompat: ControlGroupBoth}
	got, err := c.ControlGroupDestPrefixes()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != 0xFF05 {
		t.Fatalf("both under ssm: prefixes = %#04x, want [0xff05]", got)
	}
}

// A multi-scope -manifest-scope keeps operator order and never repeats a
// prefix.
func TestControlGroupDestPrefixes_MultiScopeOrderAndDedup(t *testing.T) {
	c := &Config{ManifestScope: "site,global", SourceMode: "ssm", ControlGroupCompat: ControlGroupBoth}
	got, err := c.ControlGroupDestPrefixes()
	if err != nil {
		t.Fatal(err)
	}
	want := []uint16{0xFF05, 0xFF0E}
	if len(got) != len(want) {
		t.Fatalf("prefixes = %#04x, want %#04x", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("prefixes = %#04x, want %#04x", got, want)
		}
	}

	// Duplicated scope names collapse rather than double-sending.
	c = &Config{ManifestScope: "site,site", SourceMode: "ssm", ControlGroupCompat: ControlGroupBoth}
	got, err = c.ControlGroupDestPrefixes()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("prefixes = %#04x, want 1 after dedup", got)
	}
}

// BRC-129 tables an SSM control group at site and global only, so an org or
// link manifest scope has none. "derived" fails at load with a message
// naming the fix.
func TestControlGroupDestPrefixes_DerivedRejectsScopesWithNoSSMGroup(t *testing.T) {
	for _, scope := range []string{"link", "org", "site,org"} {
		c := &Config{ManifestScope: scope, SourceMode: "ssm", ControlGroupCompat: ControlGroupDerived}
		if _, err := c.ControlGroupDestPrefixes(); err == nil {
			t.Errorf("derived scope %s under ssm: want error, got none", scope)
		}
		// asm-only and both accept it.
		for _, compat := range []string{ControlGroupASMOnly, ControlGroupBoth} {
			c := &Config{ManifestScope: scope, SourceMode: "ssm", ControlGroupCompat: compat}
			if _, err := c.ControlGroupDestPrefixes(); err != nil {
				t.Errorf("compat %s scope %s under ssm: %v", compat, scope, err)
			}
		}
	}
}

// "both" with site,org yields FF05 and FF08 once each.
func TestControlGroupDestPrefixes_BothPerScope(t *testing.T) {
	c := &Config{ManifestScope: "site,org", SourceMode: "ssm", ControlGroupCompat: ControlGroupBoth}
	got, err := c.ControlGroupDestPrefixes()
	if err != nil {
		t.Fatal(err)
	}
	want := []uint16{0xFF05, 0xFF08}
	if len(got) != len(want) {
		t.Fatalf("prefixes = %#04x, want %#04x", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("prefixes = %#04x, want %#04x", got, want)
		}
	}
}

func TestControlGroupPrefixes_Invalid(t *testing.T) {
	if _, err := ControlGroupPrefixes("sometimes", "ssm", "site"); err == nil {
		t.Error("unknown compat mode: want error, got none")
	}
	if _, err := ControlGroupPrefixes(ControlGroupDerived, "ssm", "nonsense"); err == nil {
		t.Error("unknown scope: want error, got none")
	}
	c := &Config{ManifestScope: "", SourceMode: "asm", ControlGroupCompat: ControlGroupASMOnly}
	if _, err := c.ControlGroupDestPrefixes(); err == nil {
		t.Error("empty manifest-scope: want error, got none")
	}
}

// The derived prefix must come from the shared helper the data plane uses,
// not a second table.
func TestControlGroupPrefixes_MatchesSharedHelper(t *testing.T) {
	for scopeName, scope := range map[string]shard.Scope{
		"site":   shard.ScopeSite,
		"global": shard.ScopeGlobal,
	} {
		want, err := shard.Prefix(shard.SourceModeSSM, scope)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ControlGroupPrefixes(ControlGroupDerived, "ssm", scopeName)
		if err != nil {
			t.Fatal(err)
		}
		if got[0] != want {
			t.Errorf("scope %s: derived %#04x, shard.Prefix says %#04x", scopeName, got[0], want)
		}
	}
}
