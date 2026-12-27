// Package config loads and validates runtime configuration for the
// shard-manifest daemon. Parameters are accepted from CLI flags
// first; environment variables serve as fallbacks; hard-coded defaults
// apply when neither is present.
package config

import (
	"encoding/hex"
	"flag"
	"fmt"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lightwebinc/shard-common/frame"
)

// Scopes maps a human-readable scope name to the two-byte big-endian IPv6
// multicast prefix.
var Scopes = map[string]uint16{
	"link":   0xFF02,
	"site":   0xFF05,
	"org":    0xFF08,
	"global": 0xFF0E,
}

// roleHints maps role-hint names to their on-wire byte value.
var roleHints = map[string]uint8{
	"generic":        frame.RoleHintGeneric,
	"proxy":          frame.RoleHintProxy,
	"listener":       frame.RoleHintListener,
	"retry-endpoint": frame.RoleHintRetryEndpoint,
	"producer":       frame.RoleHintProducer,
	"manifest-only":  frame.RoleHintManifestOnly,
}

// EncodingForm selects between list and bitmap payloads.
type EncodingForm uint8

const (
	// EncodingAuto selects list ≤ thresholdListEntries entries, bitmap otherwise.
	EncodingAuto EncodingForm = iota
	// EncodingList forces list form.
	EncodingList
	// EncodingBitmap forces bitmap form.
	EncodingBitmap
)

// MaxWireDuration is the longest TTL or AnnounceInterval a BRC-139 manifest
// can carry: the header holds each as a 16-bit count of whole seconds, so
// 65535s (18h12m15s).
const MaxWireDuration = math.MaxUint16 * time.Second

// WireSeconds converts d to the 16-bit whole-second form the BRC-139
// manifest header carries for TTL and AnnounceInterval. A value the field
// cannot hold exactly is an error naming the field, never a silent change:
// a negative value; one above MaxWireDuration, which would wrap (65536s
// goes out as 0); or one with a fractional second, which would truncate
// (1.5s goes out as 1, and 500ms as 0, which consumers read as "use your
// default" for a TTL).
func WireSeconds(field string, d time.Duration) (uint16, error) {
	switch {
	case d < 0:
		return 0, fmt.Errorf("%s %v is negative", field, d)
	case d > MaxWireDuration:
		return 0, fmt.Errorf("%s %v exceeds the wire maximum of 65535s (%v): the manifest carries it as a 16-bit count of seconds",
			field, d, MaxWireDuration)
	case d%time.Second != 0:
		return 0, fmt.Errorf("%s %v is not a whole number of seconds: the manifest carries it in whole seconds", field, d)
	}
	return uint16(d / time.Second), nil
}

// thresholdListEntries is the joined-group count above which the auto encoder
// switches from list to bitmap form. Each list entry is 2 bytes; a bitmap
// covering 2^ShardBits indices is fixed at ceil(2^ShardBits/8) bytes. List
// form is more compact for sparse claims.
const thresholdListEntries = 32

// Config holds all runtime parameters for the manifest daemon.
type Config struct {
	// Identity and content
	ShardBits     uint8
	JoinedGroups  []uint16
	JoinAll       bool
	Encoding      EncodingForm
	RoleHint      uint8
	GenerationID  [16]byte
	Authoritative bool
	InstanceID    string // service.instance.id (defaults to hostname)

	// Network
	Iface string
	Port  int
	// EgressHopLimit is IPV6_MULTICAST_HOPS on every manifest socket: 1 is
	// one segment, raise it to cross routers; 0 leaves the kernel default
	// (1). Same name and meaning as shard-proxy -egress-hoplimit.
	EgressHopLimit int
	ManifestScope  string // comma list: link,site,org,global
	MCGroupID      uint16

	// Cadence
	AnnounceInterval time.Duration
	TTL              time.Duration

	// SSM. SourceMode declares the data-plane addressing model the
	// manifest advertises (asm|ssm). Publishers is the operator-curated
	// list of data-plane publisher addresses (IPv6 literals or DNS names)
	// whose resolved AAAA records become the SourcesValid payload union.
	// PublishersRefresh sets the DNS re-resolve interval.
	SourceMode        string
	Publishers        []string
	PublishersRefresh time.Duration

	// ControlGroupCompat selects which multicast prefix the control-plane
	// group (BRC-129 index 0xFFFD, shared with the BRC-126 beacon) is
	// derived from: "asm-only" | "both" | "derived". All three
	// resolve to the same FF0X::B group at site and global scope; see
	// config/controlgroup.go.
	ControlGroupCompat string

	// PilotOnly sets Flags.PilotOnly on emitted manifests, marking this
	// announcer as a pilot/assignment broadcast: groups payload describes
	// desired fleet state, not the announcer's own joins. Implies
	// Authoritative=true (enforced at config load).
	PilotOnly bool

	// Successor describes an in-flight generation transition (BRC-139
	// §Successor block). When set, every emitted manifest carries the
	// block in its payload, until the operator removes the
	// -successor-* flags after TransitionEpoch.
	Successor *SuccessorConfig

	// Domains carries the BRC-148 per-plane descriptors announced in the
	// manifest's Domains section (repeatable -domain flag / DOMAINS env).
	// Per-domain successors are carried in each entry's succ* tokens.
	Domains []DomainConfig

	// Observability
	MetricsAddr   string
	OTLPEndpoint  string
	OTLPInterval  time.Duration
	LogFormat     string  // "text" | "json" (default json for this daemon)
	LogLevel      string  // debug|info|warn|error
	TraceSampling float64 // 0..1 head sampling ratio; 0 disables tracing

	// Misc
	Debug bool
}

// SuccessorConfig captures the operator-supplied successor parameters.
type SuccessorConfig struct {
	GenerationID    [16]byte
	ShardBits       uint8
	SourceModeSSM   bool
	TransitionEpoch uint32 // Unix seconds, > now + 2 × AnnounceInterval
}

// DomainConfig captures one operator-supplied BRC-148 plane descriptor,
// parsed from
// `id:bits=N[:ssm][:active][:slotspan=S][:generation=HEX32][:succbits=N:succepoch=T[:succgen=HEX32][:succssm]]`.
type DomainConfig struct {
	ID           uint8
	ShardBits    uint8
	SlotSpan     uint8
	SSM          bool
	Active       bool
	GenerationID [16]byte
	// Successor, when non-nil, announces an in-flight generation transition
	// for this plane (BRC-148 per-domain Successor). Requires the announcer
	// to be Authoritative; SuccBits must be within ±1 of ShardBits (both
	// enforced by frame.EncodeShardManifest at send time).
	Successor *DomainSuccessorConfig
}

// DomainSuccessorConfig is one plane's in-flight generation transition.
type DomainSuccessorConfig struct {
	ShardBits       uint8
	SSM             bool
	TransitionEpoch uint32
	GenerationID    [16]byte
}

// ensureSuccessor lazily allocates the per-domain successor block.
func (d *DomainConfig) ensureSuccessor() *DomainSuccessorConfig {
	if d.Successor == nil {
		d.Successor = &DomainSuccessorConfig{}
	}
	return d.Successor
}

// multiFlag collects a repeatable string flag.
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// parseDomainSpec parses one -domain entry.
func parseDomainSpec(spec string) (DomainConfig, error) {
	var d DomainConfig
	parts := strings.Split(spec, ":")
	if len(parts) < 2 {
		return d, fmt.Errorf("-domain %q: want id:bits=N[:ssm][:active][:slotspan=S][:generation=HEX]", spec)
	}
	id, err := strconv.ParseUint(strings.TrimSpace(parts[0]), 0, 8)
	if err != nil || id > 0x0E {
		return d, fmt.Errorf("-domain %q: DomainID must be 0x00-0x0E", spec)
	}
	d.ID = uint8(id)

	for _, p := range parts[1:] {
		p = strings.TrimSpace(p)
		switch {
		case strings.HasPrefix(p, "bits="):
			v, err := strconv.ParseUint(p[len("bits="):], 0, 8)
			if err != nil || v < 1 || v > 15 {
				return d, fmt.Errorf("-domain %q: bits must be 1-15", spec)
			}
			d.ShardBits = uint8(v)
		case strings.HasPrefix(p, "slotspan="):
			v, err := strconv.ParseUint(p[len("slotspan="):], 0, 8)
			if err != nil || v < 1 || v > 15 {
				return d, fmt.Errorf("-domain %q: slotspan must be 1-15", spec)
			}
			d.SlotSpan = uint8(v)
		case strings.HasPrefix(p, "generation="):
			b, err := hex.DecodeString(p[len("generation="):])
			if err != nil || len(b) != 16 {
				return d, fmt.Errorf("-domain %q: generation must be 32 hex chars", spec)
			}
			copy(d.GenerationID[:], b)
		case p == "ssm":
			d.SSM = true
		case p == "active":
			d.Active = true
		case strings.HasPrefix(p, "succbits="):
			v, err := strconv.ParseUint(p[len("succbits="):], 0, 8)
			if err != nil || v < 1 || v > 15 {
				return d, fmt.Errorf("-domain %q: succbits must be 1-15", spec)
			}
			d.ensureSuccessor().ShardBits = uint8(v)
		case strings.HasPrefix(p, "succepoch="):
			v, err := strconv.ParseUint(p[len("succepoch="):], 0, 32)
			if err != nil {
				return d, fmt.Errorf("-domain %q: succepoch must be a Unix-seconds uint32", spec)
			}
			d.ensureSuccessor().TransitionEpoch = uint32(v)
		case strings.HasPrefix(p, "succgen="):
			b, err := hex.DecodeString(p[len("succgen="):])
			if err != nil || len(b) != 16 {
				return d, fmt.Errorf("-domain %q: succgen must be 32 hex chars", spec)
			}
			copy(d.ensureSuccessor().GenerationID[:], b)
		case p == "succssm":
			d.ensureSuccessor().SSM = true
		default:
			return d, fmt.Errorf("-domain %q: unknown token %q", spec, p)
		}
	}
	if d.ShardBits == 0 {
		return d, fmt.Errorf("-domain %q: bits= is required", spec)
	}
	if d.Successor != nil {
		if d.Successor.ShardBits == 0 {
			return d, fmt.Errorf("-domain %q: succbits= required with a successor", spec)
		}
		if d.Successor.TransitionEpoch == 0 {
			return d, fmt.Errorf("-domain %q: succepoch= required with a successor", spec)
		}
	}
	if d.SlotSpan == 0 {
		d.SlotSpan = 1
		if d.ShardBits > 12 {
			d.SlotSpan = 1 << (d.ShardBits - 12)
		}
	}
	return d, nil
}

// ScopePrefixes returns the any-source scope prefix bytes (e.g. 0xFF05)
// parsed from ManifestScope. Order is preserved.
//
// This is the raw scope-table lookup and is NOT the send destination: that is
// derived from -source-mode as well, per BRC-126/BRC-129. Use [Config.ControlGroupDestPrefixes] for that.
func (c *Config) ScopePrefixes() ([]uint16, error) {
	names, err := c.scopeNames()
	if err != nil {
		return nil, err
	}
	out := make([]uint16, 0, len(names))
	for _, p := range names {
		v, ok := Scopes[p]
		if !ok {
			return nil, fmt.Errorf("invalid manifest-scope %q (allowed: link,site,org,global)", p)
		}
		out = append(out, v)
	}
	return out, nil
}

// Load parses CLI flags and environment variables and returns a validated
// Config.
func Load() (*Config, error) {
	c := &Config{}

	fs := flag.NewFlagSet("shard-manifest", flag.ContinueOnError)

	var (
		shardBits          = fs.Uint("shard-bits", envUint("SHARD_BITS", 2), "shard bits (0..12)")
		joinedGroups       = fs.String("joined-groups", os.Getenv("JOINED_GROUPS"), "comma list of group indices (decimal or 0x hex), or 'all'")
		encodingFlag       = fs.String("bitmap", envOrDefault("BITMAP", "auto"), "joined-groups encoding: auto|list|bitmap")
		roleHint           = fs.String("role-hint", envOrDefault("ROLE_HINT", "generic"), "generic|proxy|listener|retry-endpoint|producer|manifest-only")
		genID              = fs.String("generation-id", os.Getenv("GENERATION_ID"), "16-byte hex (with or without dashes); empty = zero UUID")
		authoritative      = fs.Bool("authoritative", envBool("AUTHORITATIVE", false), "set Flags.Authoritative")
		instanceID         = fs.String("instance-id", os.Getenv("INSTANCE_ID"), "service.instance.id (defaults to hostname)")
		iface              = fs.String("iface", os.Getenv("IFACE"), "outgoing multicast interface (defaults to first non-loopback)")
		port               = fs.Int("port", envInt("PORT", 9001), "destination UDP port")
		hopLimit           = fs.Int("egress-hoplimit", envInt("EGRESS_HOPLIMIT", 1), "IPv6 multicast hop limit for manifests (IPV6_MULTICAST_HOPS); raise above 1 for routed/tunneled mesh fabrics")
		manifestScope      = fs.String("manifest-scope", envOrDefault("MANIFEST_SCOPE", "site"), "comma list of scopes: link,site,org,global")
		controlGroupCompat = fs.String("control-group-compat", envOrDefault("CONTROL_GROUP_COMPAT", ControlGroupASMOnly),
			"prefix for the BRC-129 0xFFFD control group this announcer sends to: "+
				"'asm-only' (default) = the scope-table FF0X form; "+
				"'both' = scope-table and -source-mode-derived prefixes, deduplicated; "+
				"'derived' = BRC-126/129 derivation from -source-mode and scope. "+
				"All three yield FF05::B:FFFD at site and FF0E::B:FFFD at global")
		mcGroupID           = fs.String("mc-group-id", envOrDefault("MC_GROUP_ID", "0x000B"), "IANA multicast group-id (16 bits)")
		announceInterval    = fs.Duration("announce-interval", envDuration("ANNOUNCE_INTERVAL", 300*time.Second), "send period, whole seconds from 1s to 65535s (18h12m15s); also sent on the wire, where consumers derive their default TTL (3x) and adoption hysteresis (2x) from it")
		ttl                 = fs.Duration("ttl", envDuration("TTL", 0), "manifest TTL on the wire, whole seconds from 0s to 65535s (18h12m15s); 0 = consumer default (3x announce interval); a longer or fractional value is a startup error")
		metricsAddr         = fs.String("metrics-addr", envOrDefault("METRICS_ADDR", "[::]:9091"), "metrics/health HTTP listener address")
		otlpEndpoint        = fs.String("otlp-endpoint", os.Getenv("OTLP_ENDPOINT"), "OTLP gRPC endpoint (empty = disabled)")
		otlpInterval        = fs.Duration("otlp-interval", envDuration("OTLP_INTERVAL", 15*time.Second), "OTLP push interval")
		debug               = fs.Bool("debug", envBool("DEBUG", false), "verbose logging; deprecated alias for -log-level=debug")
		logFormat           = fs.String("log-format", envOrDefault("LOG_FORMAT", "json"), "log output format: text|json (default json)")
		logLevel            = fs.String("log-level", envOrDefault("LOG_LEVEL", "info"), "log level: debug|info|warn|error")
		traceSampling       = fs.Float64("trace-sampling", envFloat("TRACE_SAMPLING", 0), "trace head sampling ratio 0..1 (0 = off; exports via -otlp-endpoint)")
		sourceMode          = fs.String("source-mode", envOrDefault("SOURCE_MODE", "asm"), "data-plane addressing model: asm|ssm")
		publishers          = fs.String("publishers", os.Getenv("PUBLISHERS"), "comma list of data-plane publisher IPv6 addresses or DNS names (SSM Sources payload)")
		publishersRefresh   = fs.Duration("publishers-refresh", envDuration("PUBLISHERS_REFRESH", 30*time.Second), "DNS re-resolve interval for -publishers entries")
		pilotOnly           = fs.Bool("pilot-only", envBool("PILOT_ONLY", false), "set Flags.PilotOnly; manifest describes desired fleet state, not own joins (implies -authoritative=true)")
		successorGenID      = fs.String("successor-generation-id", os.Getenv("SUCCESSOR_GENERATION_ID"), "incoming generation 16-byte hex; empty = no Successor block")
		successorShardBits  = fs.Uint("successor-shard-bits", envUint("SUCCESSOR_SHARD_BITS", 0), "incoming generation ShardBits (must be within ±1 of -shard-bits; equal is allowed, a generation may turn over without changing width)")
		successorSourceMode = fs.String("successor-source-mode", envOrDefault("SUCCESSOR_SOURCE_MODE", ""), "incoming generation addressing model: asm|ssm (empty = inherit -source-mode)")
		successorEpoch      = fs.Int("successor-transition-epoch", envInt("SUCCESSOR_TRANSITION_EPOCH", 0), "Unix seconds at which the successor becomes the sole active generation")
	)
	var domainSpecs multiFlag
	for _, e := range strings.Split(os.Getenv("DOMAINS"), ",") {
		if e = strings.TrimSpace(e); e != "" {
			domainSpecs = append(domainSpecs, e)
		}
	}
	fs.Var(&domainSpecs, "domain",
		"BRC-148 plane descriptor `id:bits=N[:ssm][:active][:slotspan=S][:generation=HEX32][:succbits=N:succepoch=T[:succgen=HEX32][:succssm]]` (repeatable; env DOMAINS comma-separated)")
	var ()

	if err := fs.Parse(os.Args[1:]); err != nil {
		return nil, err
	}

	if *shardBits > frame.MaxShardBits {
		return nil, fmt.Errorf("shard-bits %d exceeds maximum %d", *shardBits, frame.MaxShardBits)
	}
	c.ShardBits = uint8(*shardBits)

	groups, joinAll, err := parseJoinedGroups(*joinedGroups, c.ShardBits)
	if err != nil {
		return nil, err
	}
	c.JoinedGroups = groups
	c.JoinAll = joinAll

	switch strings.ToLower(*encodingFlag) {
	case "auto", "":
		c.Encoding = EncodingAuto
	case "list":
		c.Encoding = EncodingList
	case "bitmap":
		c.Encoding = EncodingBitmap
	default:
		return nil, fmt.Errorf("invalid bitmap %q (auto|list|bitmap)", *encodingFlag)
	}

	r, ok := roleHints[strings.ToLower(*roleHint)]
	if !ok {
		return nil, fmt.Errorf("invalid role-hint %q", *roleHint)
	}
	c.RoleHint = r

	gen, err := parseGenerationID(*genID)
	if err != nil {
		return nil, err
	}
	c.GenerationID = gen

	c.Authoritative = *authoritative

	if *instanceID == "" {
		host, err := os.Hostname()
		if err != nil {
			host = "unknown"
		}
		c.InstanceID = host
	} else {
		c.InstanceID = *instanceID
	}

	c.Iface = *iface
	if *port < 1 || *port > 65535 {
		return nil, fmt.Errorf("port %d out of range", *port)
	}
	c.Port = *port
	if *hopLimit < 0 || *hopLimit > 255 {
		return nil, fmt.Errorf("egress-hoplimit %d out of range [0, 255]", *hopLimit)
	}
	c.EgressHopLimit = *hopLimit
	c.ManifestScope = *manifestScope
	if _, err := c.ScopePrefixes(); err != nil {
		return nil, err
	}

	groupID, err := parseUint16(*mcGroupID)
	if err != nil {
		return nil, fmt.Errorf("mc-group-id: %w", err)
	}
	c.MCGroupID = groupID

	if *announceInterval <= 0 {
		return nil, fmt.Errorf("announce-interval must be > 0")
	}
	if _, err := WireSeconds("announce-interval", *announceInterval); err != nil {
		return nil, err
	}
	c.AnnounceInterval = *announceInterval
	if _, err := WireSeconds("ttl", *ttl); err != nil {
		return nil, err
	}
	c.TTL = *ttl

	c.MetricsAddr = *metricsAddr
	c.OTLPEndpoint = *otlpEndpoint
	c.OTLPInterval = *otlpInterval
	c.LogFormat = *logFormat
	c.LogLevel = *logLevel
	c.TraceSampling = *traceSampling
	c.Debug = *debug

	switch strings.ToLower(*sourceMode) {
	case "asm":
		c.SourceMode = "asm"
	case "ssm":
		c.SourceMode = "ssm"
	default:
		return nil, fmt.Errorf("invalid source-mode %q (asm|ssm)", *sourceMode)
	}

	// Control-plane group prefix (BRC-126 §Beacon Scopes / BRC-129 §Source
	// Mode and Address Range). See config/controlgroup.go.
	c.ControlGroupCompat = strings.ToLower(strings.TrimSpace(*controlGroupCompat))
	switch c.ControlGroupCompat {
	case ControlGroupASMOnly, ControlGroupBoth, ControlGroupDerived:
	default:
		return nil, fmt.Errorf("invalid -control-group-compat %q (%s)",
			c.ControlGroupCompat, strings.Join(ControlGroupCompatValues, "|"))
	}
	// Fail closed at load: a manifest sent to the wrong group is silence,
	// not an error, at every consumer.
	if _, err := c.ControlGroupDestPrefixes(); err != nil {
		return nil, fmt.Errorf("manifest group: %w", err)
	}
	if *publishers != "" {
		parts := strings.Split(*publishers, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" {
				out = append(out, p)
			}
		}
		c.Publishers = out
	}
	if *publishersRefresh <= 0 {
		return nil, fmt.Errorf("publishers-refresh must be > 0")
	}
	c.PublishersRefresh = *publishersRefresh
	if c.SourceMode == "ssm" && len(c.Publishers) == 0 {
		return nil, fmt.Errorf("source-mode=ssm requires -publishers to be non-empty")
	}

	c.PilotOnly = *pilotOnly
	if c.PilotOnly && !c.Authoritative {
		// BRC-139 §Flags: PilotOnly=1 implies Authoritative=1. Promote
		// rather than fail; the operator clearly intended pilot mode.
		c.Authoritative = true
	}

	// Successor block: -successor-generation-id is the trigger.
	if *successorGenID != "" {
		sc, err := parseSuccessor(*successorGenID, uint8(*successorShardBits), *successorSourceMode,
			*successorEpoch, c.ShardBits, c.SourceMode, c.AnnounceInterval)
		if err != nil {
			return nil, err
		}
		c.Successor = sc
	} else if *successorShardBits != 0 || *successorEpoch != 0 || *successorSourceMode != "" {
		return nil, fmt.Errorf("-successor-* flags set without -successor-generation-id")
	}

	// BRC-148 Domains descriptors (repeatable -domain / DOMAINS env). The
	// wire-level constraints (uniqueness, slot overlap, domain-0 agreement)
	// are enforced by frame.EncodeShardManifest at send time.
	for _, spec := range domainSpecs {
		d, err := parseDomainSpec(spec)
		if err != nil {
			return nil, err
		}
		c.Domains = append(c.Domains, d)
	}

	return c, nil
}

// parseSuccessor validates the operator-supplied successor flags and
// returns a SuccessorConfig. Enforces:
//   - generation-id and transition-epoch required
//   - ShardBits within ±1 of the active value
//   - TransitionEpoch ≥ now + 2 × AnnounceInterval (BRC-139 pilot floor)
func parseSuccessor(genIDHex string, shardBits uint8, sourceMode string, epoch int,
	activeShardBits uint8, activeSourceMode string, announceInterval time.Duration) (*SuccessorConfig, error) {
	if epoch == 0 {
		return nil, fmt.Errorf("-successor-transition-epoch is required when -successor-generation-id is set")
	}

	gen, err := parseGenerationID(genIDHex)
	if err != nil {
		return nil, fmt.Errorf("successor-generation-id: %w", err)
	}
	if shardBits > frame.MaxShardBits {
		return nil, fmt.Errorf("successor-shard-bits %d exceeds maximum %d", shardBits, frame.MaxShardBits)
	}
	diff := int(shardBits) - int(activeShardBits)
	if diff < -1 || diff > 1 {
		return nil, fmt.Errorf("|successor-shard-bits - shard-bits| > 1 (%d vs %d)", shardBits, activeShardBits)
	}

	// Resolve successor source-mode (default: inherit active).
	mode := strings.ToLower(sourceMode)
	if mode == "" {
		mode = activeSourceMode
	}
	var ssm bool
	switch mode {
	case "asm":
		ssm = false
	case "ssm":
		ssm = true
	default:
		return nil, fmt.Errorf("invalid successor-source-mode %q (asm|ssm)", sourceMode)
	}

	// Enforce pilot-side floor: TransitionEpoch ≥ now + 2 × AnnounceInterval.
	now := time.Now().Unix()
	floor := now + int64(2*announceInterval.Seconds())
	if int64(epoch) < floor {
		return nil, fmt.Errorf("successor-transition-epoch %d is below pilot floor (now + 2 × AnnounceInterval = %d)", epoch, floor)
	}

	return &SuccessorConfig{
		GenerationID:    gen,
		ShardBits:       shardBits,
		SourceModeSSM:   ssm,
		TransitionEpoch: uint32(epoch),
	}, nil
}

// ResolveIface returns the outgoing multicast *net.Interface based on
// c.Iface. When unset, the first non-loopback interface with a global IPv6
// address is selected.
func (c *Config) ResolveIface() (*net.Interface, error) {
	if c.Iface != "" {
		return net.InterfaceByName(c.Iface)
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if ipn.IP.To4() != nil {
				continue
			}
			if ipn.IP.IsGlobalUnicast() {
				ifcCopy := ifc
				return &ifcCopy, nil
			}
		}
	}
	return nil, fmt.Errorf("no non-loopback interface with a global IPv6 address found; set -iface")
}

// PrimaryIPv6 returns the first global-unicast IPv6 address on the resolved
// interface (used for the SrcIPv6 field of the manifest).
func (c *Config) PrimaryIPv6(ifc *net.Interface) (net.IP, error) {
	addrs, err := ifc.Addrs()
	if err != nil {
		return nil, err
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if ipn.IP.To4() != nil {
			continue
		}
		if ipn.IP.IsGlobalUnicast() {
			return ipn.IP.To16(), nil
		}
	}
	return net.IPv6unspecified, nil
}

// EncodingFormForGroups returns the form to use given the configured policy
// and current join count. groupCount is len(JoinedGroups) when JoinAll is
// false, or 1<<ShardBits when JoinAll is true.
func (c *Config) EncodingFormForGroups(groupCount int) EncodingForm {
	switch c.Encoding {
	case EncodingList:
		return EncodingList
	case EncodingBitmap:
		return EncodingBitmap
	default:
		if groupCount <= thresholdListEntries {
			return EncodingList
		}
		return EncodingBitmap
	}
}

// --- helpers ---

func parseJoinedGroups(s string, shardBits uint8) ([]uint16, bool, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false, nil
	}
	if strings.EqualFold(s, "all") {
		return nil, true, nil
	}
	parts := strings.Split(s, ",")
	limit := uint32(1) << shardBits
	if shardBits == 0 {
		limit = 1
	}
	seen := make(map[uint16]struct{}, len(parts))
	out := make([]uint16, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		v, err := parseUint16(p)
		if err != nil {
			return nil, false, fmt.Errorf("joined-groups %q: %w", p, err)
		}
		if uint32(v) >= limit {
			return nil, false, fmt.Errorf("joined-groups: index %d ≥ 2^shard_bits (%d)", v, limit)
		}
		if _, dup := seen[v]; dup {
			return nil, false, fmt.Errorf("joined-groups: duplicate index %d", v)
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	// sort ascending (small slice; insertion sort)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out, false, nil
}

func parseGenerationID(s string) ([16]byte, error) {
	var out [16]byte
	s = strings.ReplaceAll(s, "-", "")
	if s == "" {
		return out, nil
	}
	if len(s) != 32 {
		return out, fmt.Errorf("generation-id must be 16 bytes (32 hex chars), got %d chars", len(s))
	}
	dec, err := hex.DecodeString(s)
	if err != nil {
		return out, fmt.Errorf("generation-id hex: %w", err)
	}
	copy(out[:], dec)
	return out, nil
}

func parseUint16(s string) (uint16, error) {
	s = strings.TrimSpace(s)
	base := 10
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		base = 16
		s = s[2:]
	}
	v, err := strconv.ParseUint(s, base, 16)
	if err != nil {
		return 0, err
	}
	return uint16(v), nil
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envUint(key string, def uint) uint {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseUint(v, 10, 32); err == nil {
			return uint(n)
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
