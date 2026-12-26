package config

import (
	"fmt"
	"strings"

	"github.com/lightwebinc/shard-common/shard"
)

// Control-plane group derivation (BRC-126 §Beacon Scopes, BRC-129
// §Source Mode and Address Range).
//
// The control-plane groups sit in the FF0X::B block at index 0xFFFD, which
// the BRC-126 ADVERT beacon and the BRC-139 shard manifest share:
// FF05::B:FFFD at site scope, FF0E::B:FFFD at global scope. Under
// -source-mode=ssm the group address is the same and receivers join it as
// (S,G) with the configured sources. [shard.Prefix] returns the same prefix
// as the any-source scope table at site and global scope.
//
// -control-group-compat therefore resolves to one group in every mode:
// "asm-only", "both" and "derived" all yield the same single prefix. The
// flag is kept so existing configs still parse. Under "derived" with
// -source-mode=ssm, a scope with no SSM control group (link, org) is a
// config error.
const (
	// ControlGroupASMOnly always derives the any-source FF0X prefix from
	// the scope table, ignoring -source-mode. The default for this sender.
	ControlGroupASMOnly = "asm-only"

	// ControlGroupBoth derives both prefixes (the scope-table prefix and the
	// derived one) and deduplicates them; at site and global scope they
	// are the same FF0X::B group.
	ControlGroupBoth = "both"

	// ControlGroupDerived derives the prefix from (-source-mode, scope)
	// per BRC-126/BRC-129.
	ControlGroupDerived = "derived"
)

// ControlGroupCompatValues lists the accepted -control-group-compat values
// for flag help and validation.
var ControlGroupCompatValues = []string{ControlGroupASMOnly, ControlGroupBoth, ControlGroupDerived}

// ControlGroupPrefixes returns the upper-16-bit multicast prefixes the
// control-plane groups (index 0xFFFD) are derived from for one scope name,
// in the order they should be sent to: the scope-table prefix
// first, the derived prefix second, deduplicated when they coincide (at site
// and global scope they always do).
//
// The SSM prefix comes from [shard.Prefix], the same helper the data plane
// uses; the scope table below is only consulted for the any-source form.
//
// BRC-129 defines SSM control groups at site and global scope only (FF05::B
// and FF0E::B); "link" and "org" have no SSM control group. Under "derived"
// asking for one at such a scope is a config error. Under
// "both" it yields the scope-table prefix. Under ASM all four scope names
// yield the scope-table prefix.
func ControlGroupPrefixes(compat, sourceMode, scopeName string) ([]uint16, error) {
	asm, ok := Scopes[scopeName]
	if !ok {
		return nil, fmt.Errorf("invalid manifest-scope %q (allowed: link,site,org,global)", scopeName)
	}

	switch compat {
	case ControlGroupASMOnly:
		// Never consults -source-mode.
		return []uint16{asm}, nil
	case ControlGroupBoth, ControlGroupDerived:
	default:
		return nil, fmt.Errorf("invalid -control-group-compat %q (%s)",
			compat, strings.Join(ControlGroupCompatValues, "|"))
	}

	derived := asm
	if strings.EqualFold(sourceMode, "ssm") {
		sc, err := shard.ParseScope(scopeName)
		switch {
		case err != nil && compat == ControlGroupDerived:
			// BRC-129 has no SSM control group at this scope.
			return nil, fmt.Errorf("-control-group-compat=derived with -source-mode=ssm needs a manifest scope BRC-129 "+
				"defines an SSM control group for (site|global), got %q", scopeName)
		case err != nil:
			// "both": only the scope-table form exists at this scope; the
			// resolved group list is logged at startup.
		default:
			p, perr := shard.Prefix(shard.SourceModeSSM, sc)
			if perr != nil {
				return nil, perr
			}
			derived = p
		}
	}

	if compat == ControlGroupDerived || derived == asm {
		return []uint16{derived}, nil
	}
	return []uint16{asm, derived}, nil
}

// ControlGroupDestPrefixes resolves the prefixes this announcer sends to,
// from -control-group-compat, -source-mode and the -manifest-scope list.
// Order is scope-major (the order the operator listed them) and, within a
// scope, scope-table prefix first.
//
// This supersedes [Config.ScopePrefixes] as the destination derivation:
// ScopePrefixes is the raw any-source scope-table lookup and stays that way
// (it is what "asm-only" uses), while this is what the sender uses.
func (c *Config) ControlGroupDestPrefixes() ([]uint16, error) {
	names, err := c.scopeNames()
	if err != nil {
		return nil, err
	}
	out := make([]uint16, 0, 2*len(names))
	seen := make(map[uint16]struct{}, 2*len(names))
	for _, name := range names {
		ps, err := ControlGroupPrefixes(c.ControlGroupCompat, c.SourceMode, name)
		if err != nil {
			return nil, err
		}
		for _, p := range ps {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out, nil
}

// scopeNames splits -manifest-scope into its individual scope names,
// preserving order.
func (c *Config) scopeNames() ([]string, error) {
	parts := strings.Split(c.ManifestScope, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("manifest-scope is empty")
	}
	return out, nil
}
