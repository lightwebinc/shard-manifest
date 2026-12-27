// Package sender implements the BRC-139 ShardManifest sender loop. It
// builds and emits ShardManifest datagrams to one or more beacon multicast
// groups on a configurable cadence.
package sender

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lightwebinc/shard-common/bootstrap"
	"github.com/lightwebinc/shard-common/frame"
	"github.com/lightwebinc/shard-common/shard"

	"github.com/lightwebinc/shard-manifest/config"
	"github.com/lightwebinc/shard-manifest/metrics"
)

// Sender drives the periodic emission of ShardManifest datagrams.
type Sender struct {
	cfg        *config.Config
	rec        *metrics.Recorder
	log        *slog.Logger
	iface      *net.Interface
	srcIPv6    net.IP
	instanceID uint32
	dests      []*net.UDPAddr

	// publishers resolves the SSM data-plane publisher source set
	// (Flags.SourcesValid payload). nil when cfg.SourceMode is "asm"
	// or cfg.Publishers is empty.
	publishers *bootstrap.Resolver

	mu      sync.RWMutex
	sources [][16]byte // cached, sorted, deduped; refreshed by publishers.OnChange

	sent atomic.Uint64 // manifest datagrams written successfully

	// dial opens the UDP socket for one destination; a field so tests can
	// make a dial fail and then succeed.
	dial func(*net.UDPAddr) (*net.UDPConn, error)

	perMu   sync.Mutex
	perDest map[string]uint64 // datagrams written, by destination
}

// DestStatus is one configured destination and how many manifest datagrams
// were written to it. Sent is 0 for a destination never dialed or whose
// every write failed.
type DestStatus struct {
	Dest string
	Sent uint64
}

// Destinations reports every configured destination, in configured order,
// with its written-datagram count.
func (s *Sender) Destinations() []DestStatus {
	s.perMu.Lock()
	defer s.perMu.Unlock()
	out := make([]DestStatus, 0, len(s.dests))
	for _, d := range s.dests {
		out = append(out, DestStatus{Dest: d.String(), Sent: s.perDest[d.String()]})
	}
	return out
}

// New builds a Sender. ResolveIface and PrimaryIPv6 are called eagerly.
func New(cfg *config.Config, rec *metrics.Recorder, instanceID uint32) (*Sender, error) {
	ifc, err := cfg.ResolveIface()
	if err != nil {
		return nil, fmt.Errorf("resolve iface: %w", err)
	}
	src, err := cfg.PrimaryIPv6(ifc)
	if err != nil {
		return nil, fmt.Errorf("primary ipv6: %w", err)
	}
	dests, err := buildDests(cfg)
	if err != nil {
		return nil, err
	}
	s := &Sender{
		cfg:        cfg,
		rec:        rec,
		log:        slog.Default().With("component", "sender"),
		iface:      ifc,
		srcIPv6:    src,
		instanceID: instanceID,
		dests:      dests,
		dial: func(d *net.UDPAddr) (*net.UDPConn, error) {
			return net.DialUDP("udp6", nil, d)
		},
		perDest: make(map[string]uint64),
	}
	if len(cfg.Publishers) > 0 {
		s.publishers = &bootstrap.Resolver{
			Entries:  cfg.Publishers,
			Refresh:  cfg.PublishersRefresh,
			OnChange: s.onPublishersChange,
		}
	}
	return s, nil
}

// buildDests resolves the multicast destinations this announcer sends each
// manifest to.
//
// BRC-126 §Beacon Scopes / BRC-129 §Source Mode and Address Range: the
// 0xFFFD control group sits in the FF0X::B block (FF05::B:FFFD site,
// FF0E::B:FFFD global), joined as (S,G) by consumers under SSM.
// -control-group-compat selects the derivation; see config/controlgroup.go.
func buildDests(cfg *config.Config) ([]*net.UDPAddr, error) {
	prefixes, err := cfg.ControlGroupDestPrefixes()
	if err != nil {
		return nil, err
	}
	dests := make([]*net.UDPAddr, 0, len(prefixes))
	for _, prefix := range prefixes {
		ip := shard.GroupAddr(prefix, cfg.MCGroupID, shard.GroupBeacon)
		dests = append(dests, &net.UDPAddr{IP: ip, Port: cfg.Port})
	}
	return dests, nil
}

// onPublishersChange caches the current resolved set as [][16]byte so
// buildManifest doesn't re-resolve on every emission.
func (s *Sender) onPublishersChange(_, _ []netip.Addr) {
	if s.publishers == nil {
		return
	}
	cur := s.publishers.Current()
	cached := make([][16]byte, len(cur))
	for i, a := range cur {
		cached[i] = a.As16()
	}
	s.mu.Lock()
	s.sources = cached
	s.mu.Unlock()
	if s.rec != nil {
		s.rec.SetPublisherCount(len(cached))
	}
}

// currentSources returns the cached source set; safe for concurrent reads.
func (s *Sender) currentSources() [][16]byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.sources) == 0 {
		return nil
	}
	out := make([][16]byte, len(s.sources))
	copy(out, s.sources)
	return out
}

// Iface returns the resolved egress interface (informational).
func (s *Sender) Iface() *net.Interface { return s.iface }

// SrcIPv6 returns the resolved primary IPv6 address (informational).
func (s *Sender) SrcIPv6() net.IP { return s.srcIPv6 }

// Run executes the sender loop. It sends one manifest immediately, then
// re-sends at AnnounceInterval (with ±10% jitter) until ctx is cancelled.
// On context cancellation a final manifest with the Shutdown flag is emitted.
func (s *Sender) Run(ctx context.Context) error {
	if s.publishers != nil {
		if err := s.publishers.Start(ctx); err != nil {
			return fmt.Errorf("publishers resolver: %w", err)
		}
	}
	socks, pending, err := s.openSockets()
	if err != nil {
		return err
	}
	defer func() {
		for _, sk := range socks {
			_ = sk.conn.Close()
		}
	}()

	// The destination list is logged in full, not just counted: "which
	// group am I announcing to" is a question an operator answers from the
	// logs, because landing on the wrong
	// one produces no error at either end. It lists the destinations that
	// were opened; one that failed to dial was logged above and is retried
	// on each tick.
	dests := make([]string, 0, len(socks))
	for _, sk := range socks {
		dests = append(dests, sk.dest.String())
	}
	s.log.Info("sender started",
		"interval", s.cfg.AnnounceInterval,
		"ttl", s.cfg.TTL,
		"shard_bits", s.cfg.ShardBits,
		"groups", dests,
		"control_group_compat", s.cfg.ControlGroupCompat,
		"source_mode", s.cfg.SourceMode,
		"iface", s.iface.Name,
		"src", s.srcIPv6.String(),
	)

	// Send immediately.
	s.sendOnce(socks, false)

	// Use a timer (instead of a fixed ticker) so we can introduce jitter.
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	for {
		next := jitter(s.cfg.AnnounceInterval, 0.10, rng)
		t := time.NewTimer(next)
		select {
		case <-ctx.Done():
			t.Stop()
			s.sendOnce(socks, true) // shutdown manifest
			return nil
		case <-t.C:
			if len(pending) > 0 {
				socks, pending = s.dialAll(pending, socks)
			}
			s.sendOnce(socks, false)
		}
	}
}

// Sent returns how many manifest datagrams were written successfully, over
// every destination.
func (s *Sender) Sent() uint64 { return s.sent.Load() }

// sendOnce builds one manifest and writes it to every destination socket.
// shutdown sets Flags.Shutdown.
func (s *Sender) sendOnce(socks []socket, shutdown bool) {
	m, err := s.buildManifest(shutdown)
	if err != nil {
		s.log.Error("build manifest", "err", err)
		s.rec.SendError("build")
		return
	}
	buf := make([]byte, frame.ShardManifestSize(m))
	n, err := frame.EncodeShardManifest(m, buf)
	if err != nil {
		s.log.Error("encode manifest", "err", err)
		s.rec.SendError("encode")
		return
	}

	if shutdown {
		s.log.Info("emitting shutdown manifest")
	}

	for _, sk := range socks {
		// The socket is connected to sk.dest, so Write: Go refuses WriteTo
		// on a connected socket (net.ErrWriteToConnected).
		if _, werr := sk.conn.Write(buf[:n]); werr != nil {
			s.log.Warn("send error", "dest", sk.dest.String(), "err", werr)
			s.rec.SendError("write")
			continue
		}
		s.sent.Add(1)
		s.perMu.Lock()
		s.perDest[sk.dest.String()]++
		s.perMu.Unlock()
		s.rec.SendOK(n)
	}

	// Update gauges.
	s.rec.SetShardBits(s.cfg.ShardBits)
	s.rec.SetJoinedGroups(joinCount(s.cfg))
}

// buildManifest constructs an in-memory ShardManifest from the daemon config.
func (s *Sender) buildManifest(shutdown bool) (*frame.ShardManifest, error) {
	// config.Load already refuses values the 16-bit fields cannot carry; the
	// same check here keeps a Config built in code from wrapping on the wire.
	ttl, err := config.WireSeconds("ttl", s.cfg.TTL)
	if err != nil {
		return nil, err
	}
	interval, err := config.WireSeconds("announce-interval", s.cfg.AnnounceInterval)
	if err != nil {
		return nil, err
	}
	m := &frame.ShardManifest{
		InstanceID:       s.instanceID,
		Epoch:            uint32(time.Now().Unix()), //nolint:gosec // wraps in 2106
		TTL:              ttl,
		AnnounceInterval: interval,
		ShardBits:        s.cfg.ShardBits,
		RoleHint:         s.cfg.RoleHint,
		GenerationID:     s.cfg.GenerationID,
	}
	src := s.srcIPv6.To16()
	if src != nil {
		copy(m.SrcIPv6[:], src)
	}

	if s.cfg.Authoritative {
		m.Flags |= frame.ShardManifestFlagAuthoritative
	}
	if shutdown {
		m.Flags |= frame.ShardManifestFlagShutdown
	}
	if s.cfg.SourceMode == "ssm" {
		m.Flags |= frame.ShardManifestFlagSourceModeSSM
	}
	if s.cfg.PilotOnly {
		m.Flags |= frame.ShardManifestFlagPilotOnly
	}
	if srcs := s.currentSources(); len(srcs) > 0 {
		m.Flags |= frame.ShardManifestFlagSourcesValid
		m.Sources = srcs
	}
	if s.cfg.Successor != nil {
		m.Flags |= frame.ShardManifestFlagSuccessorValid
		var sf byte
		if s.cfg.Successor.SourceModeSSM {
			sf |= frame.SuccessorFlagSourceModeSSM
		}
		m.Successor = &frame.SuccessorBlock{
			GenerationID:    s.cfg.Successor.GenerationID,
			ShardBits:       s.cfg.Successor.ShardBits,
			Flags:           sf,
			TransitionEpoch: s.cfg.Successor.TransitionEpoch,
		}
	}

	// BRC-148 Domains section: one descriptor per configured plane.
	if len(s.cfg.Domains) > 0 {
		m.Flags |= frame.ShardManifestFlagDomainsValid
		for _, d := range s.cfg.Domains {
			dd := frame.DomainDescriptor{
				DomainID:     d.ID,
				ShardBits:    d.ShardBits,
				SlotSpan:     d.SlotSpan,
				GenerationID: d.GenerationID,
			}
			if d.SSM {
				dd.Flags |= frame.DomainFlagSourceModeSSM
			}
			if d.Active {
				dd.Flags |= frame.DomainFlagActive
			}
			if d.Successor != nil {
				dd.Flags |= frame.DomainFlagSuccessorValid
				var sf byte
				if d.Successor.SSM {
					sf |= frame.SuccessorFlagSourceModeSSM
				}
				dd.Successor = &frame.SuccessorBlock{
					GenerationID:    d.Successor.GenerationID,
					ShardBits:       d.Successor.ShardBits,
					Flags:           sf,
					TransitionEpoch: d.Successor.TransitionEpoch,
				}
			}
			m.Domains = append(m.Domains, dd)
		}
	}

	groups, hasClaim := resolveGroups(s.cfg)
	if hasClaim {
		m.Flags |= frame.ShardManifestFlagGroupsValid
		count := len(groups)
		switch s.cfg.EncodingFormForGroups(count) {
		case config.EncodingBitmap:
			bmBytes := bitmapBytes(s.cfg.ShardBits)
			bm := make([]byte, bmBytes)
			for _, g := range groups {
				idx := int(g)
				if idx/8 < len(bm) {
					bm[idx/8] |= 1 << (idx % 8)
				}
			}
			m.Bitmap = bm
		default: // list (or auto-list)
			m.Groups = groups
		}
	}
	return m, nil
}

// socket is one destination and the UDP socket connected to it. Keeping the
// two together means a destination skipped at dial time cannot shift which
// address a later socket's errors are reported against.
type socket struct {
	dest *net.UDPAddr
	conn *net.UDPConn
}

// openSockets connects one UDP socket per destination. A destination that
// cannot be dialed is logged, counted as a "dial" send error, and returned
// in pending so later ticks retry it. It fails only when none could be dialed.
func (s *Sender) openSockets() (socks []socket, pending []*net.UDPAddr, err error) {
	socks, pending = s.dialAll(s.dests, make([]socket, 0, len(s.dests)))
	if len(socks) == 0 {
		return nil, nil, errors.New("no destinations could be dialed")
	}
	return socks, pending, nil
}

// setHopLimit sets IPV6_MULTICAST_HOPS on a manifest socket.
func setHopLimit(conn *net.UDPConn, n int) error {
	rc, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Control(func(fd uintptr) {
		serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IPV6, syscall.IPV6_MULTICAST_HOPS, n)
	}); err != nil {
		return err
	}
	return serr
}

// dialAll dials each destination, forcing the multicast egress interface via
// IPV6_MULTICAST_IF and setting the configured hop limit. Dialed sockets are appended to socks; failures are
// logged, counted, and returned.
func (s *Sender) dialAll(dests []*net.UDPAddr, socks []socket) ([]socket, []*net.UDPAddr) {
	var failed []*net.UDPAddr
	for _, dest := range dests {
		conn, err := s.dial(dest)
		if err != nil {
			s.log.Warn("dial", "dest", dest.String(), "err", err)
			s.rec.SendError("dial")
			failed = append(failed, dest)
			continue
		}
		if rc, err := conn.SyscallConn(); err == nil {
			_ = rc.Control(func(fd uintptr) {
				_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IPV6,
					syscall.IPV6_MULTICAST_IF, s.iface.Index)
			})
		}
		if hops := s.cfg.EgressHopLimit; hops > 0 {
			if err := setHopLimit(conn, hops); err != nil {
				s.log.Warn("set multicast hop limit", "dest", dest.String(), "err", err)
				s.rec.SendError("dial")
				_ = conn.Close()
				failed = append(failed, dest)
				continue
			}
		}
		socks = append(socks, socket{dest: dest, conn: conn})
	}
	return socks, failed
}

// resolveGroups returns the joined group set and whether a claim is being
// made (i.e. ShardManifestFlagGroupsValid should be set).
func resolveGroups(c *config.Config) ([]uint16, bool) {
	if c.JoinAll {
		n := 1 << c.ShardBits
		out := make([]uint16, n)
		for i := 0; i < n; i++ {
			out[i] = uint16(i)
		}
		return out, true
	}
	if len(c.JoinedGroups) > 0 {
		out := make([]uint16, len(c.JoinedGroups))
		copy(out, c.JoinedGroups)
		return out, true
	}
	return nil, false
}

func joinCount(c *config.Config) int {
	if c.JoinAll {
		return 1 << c.ShardBits
	}
	return len(c.JoinedGroups)
}

func bitmapBytes(shardBits uint8) int {
	n := 1 << shardBits
	return (n + 7) / 8
}

func jitter(d time.Duration, frac float64, rng *rand.Rand) time.Duration {
	if frac <= 0 {
		return d
	}
	delta := float64(d) * frac
	return d + time.Duration((rng.Float64()*2-1)*delta)
}
