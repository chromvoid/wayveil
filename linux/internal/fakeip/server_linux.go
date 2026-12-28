// Package fakeip owns the IPv4 assignments shared by policy gateways in one namespace.
package fakeip

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"hash/maphash"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/sys/unix"
)

var pool = netip.MustParsePrefix("198.18.0.0/15")
var shared = netip.MustParsePrefix("100.64.0.0/10")

type binding struct {
	Name    string
	IP      netip.Addr
	Target  netip.Addr
	Expires time.Time
}

func allowed(ip netip.Addr) bool {
	return ip.Is4() && ip.IsGlobalUnicast() && !ip.IsPrivate() && !pool.Contains(ip) &&
		ip.As4()[0] != 0 && ip.As4()[0] < 224 && !shared.Contains(ip)
}

func read(dir string, ip netip.Addr) (binding, error) {
	var b binding
	data, err := os.ReadFile(filepath.Join(dir, ip.String()))
	if err != nil {
		return b, err
	}
	if json.Unmarshal(data, &b) != nil || b.IP != ip || !pool.Contains(ip) || b.Name == "" || b.Name != dns.CanonicalName(b.Name) ||
		(!allowed(b.Target) && (b.Target.IsValid() || !b.Expires.IsZero())) {
		return binding{}, errors.New("invalid FakeIP binding")
	}
	return b, nil
}

// Lookup is called only when opening a flow. Existing sessions keep their peer.
func Lookup(dir string, ip netip.Addr) (netip.Addr, bool) {
	if !pool.Contains(ip) {
		return netip.Addr{}, false
	}
	b, err := read(dir, ip)
	remaining := time.Until(b.Expires)
	return b.Target, err == nil && remaining > 0 && remaining <= time.Minute
}

type server struct {
	dir      *os.File
	journal  *os.File
	upstream string
	subnet   netip.Prefix
	seed     maphash.Seed
	queries  [64]sync.Mutex
	mu       sync.Mutex
	failed   bool
	names    map[string]binding
	next     netip.Addr
}

// Each line binds the next address permanently. Include the pool in the
// checksum so that changing the prefix cannot reinterpret a previous log.
func (s *server) record(b binding) string {
	payload := s.subnet.String() + " " + b.IP.String() + " " + b.Name
	return fmt.Sprintf("%08x %s\n", crc32.ChecksumIEEE([]byte(payload)), payload)
}

func (s *server) replay() error {
	var fs unix.Statfs_t
	if unix.Fstatfs(int(s.dir.Fd()), &fs) != nil || fs.Type != unix.TMPFS_MAGIC {
		return errors.New("expected tmpfs for live FakeIP bindings")
	}
	info, err := s.journal.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 ||
		unix.Fstatfs(int(s.journal.Fd()), &fs) != nil || fs.Type == unix.TMPFS_MAGIC {
		return errors.New("expected a private persistent FakeIP journal")
	}
	if err := unix.Flock(int(s.journal.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	reader := bufio.NewReader(s.journal)
	for {
		line, err := reader.ReadSlice('\n')
		if err == io.EOF && len(line) == 0 {
			// A previous writer may have died between append and sync.
			return unix.Fdatasync(int(s.journal.Fd()))
		}
		if err != nil {
			return errors.New("incomplete FakeIP journal")
		}
		fields := strings.SplitN(string(line[:len(line)-1]), " ", 4)
		if len(fields) != 4 || !s.subnet.Contains(s.next.Next()) {
			return errors.New("unexpected FakeIP journal record")
		}
		name := fields[3]
		b := binding{Name: name, IP: s.next}
		if _, ok := dns.IsDomainName(name); !ok || name != dns.CanonicalName(name) ||
			s.names[name].IP.IsValid() || string(line) != s.record(b) {
			return errors.New("invalid or conflicting FakeIP journal record")
		}
		s.names[name] = b
		s.next = s.next.Next()
	}
}

func (s *server) load() error {
	if err := unix.Flock(int(s.dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	entries, err := s.dir.ReadDir(-1)
	if err != nil {
		return err
	}
	s.names = make(map[string]binding)
	s.next = s.subnet.Addr().Next()
	if s.journal != nil {
		if err := s.replay(); err != nil {
			return err
		}
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".pending-") {
			continue
		}
		ip, err := netip.ParseAddr(e.Name())
		if err != nil || !s.subnet.Contains(ip) || ip == s.subnet.Addr() || !s.subnet.Contains(ip.Next()) || !e.Type().IsRegular() {
			return errors.New("unexpected FakeIP state")
		}
		b, err := read(s.dir.Name(), ip)
		prior := s.names[b.Name]
		if err != nil || (s.journal == nil && prior.IP.IsValid()) || (s.journal != nil && prior.IP != ip) {
			return errors.New("conflicting FakeIP state")
		}
		s.names[b.Name] = b
		if ip.Compare(s.next) >= 0 {
			s.next = ip.Next()
		}
	}
	if s.journal != nil {
		// After a cold boot, restore only identities. No flow can open
		// until the local filter has approved a fresh target.
		for _, b := range s.names {
			if !b.Target.IsValid() {
				if err := s.publish(b); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Persist before publishing. Expiration never releases an address for another name.
func (s *server) save(b binding) error {
	if s.journal != nil && b.IP == s.next {
		s.failed = true
		if _, err := s.journal.WriteString(s.record(b)); err != nil {
			return err
		}
		if err := unix.Fdatasync(int(s.journal.Fd())); err != nil {
			return err
		}
	}
	if err := s.publish(b); err != nil {
		return err
	}
	if b.IP == s.next {
		s.next = s.next.Next()
	}
	s.names[b.Name] = b
	s.failed = false
	return nil
}

func (s *server) publish(b binding) error {
	file, err := os.CreateTemp(s.dir.Name(), ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(b)
	if err == nil && s.journal == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(file.Name(), filepath.Join(s.dir.Name(), b.IP.String())); err != nil {
		return err
	}
	if s.journal == nil {
		// The rename is visible. Stop if its durability is uncertain.
		s.failed = true
		return s.dir.Sync()
	}
	return nil
}

// Follow only the answer chain rooted at the question. Never forward upstream
// records (including additional addresses or HTTPS hints) to the client.
func target(msg *dns.Msg, name string) (netip.Addr, uint32) {
	ttl := uint32(60)
	for i := 0; i <= min(16, len(msg.Answer)); i++ {
		next := ""
		for _, record := range msg.Answer {
			h := record.Header()
			if h.Class != dns.ClassINET || dns.CanonicalName(h.Name) != name {
				continue
			}
			ttl = min(ttl, h.Ttl)
			switch r := record.(type) {
			case *dns.CNAME:
				next = dns.CanonicalName(r.Target)
			case *dns.A:
				ip, ok := netip.AddrFromSlice(r.A)
				if ok && allowed(ip.Unmap()) && ttl > 0 {
					return ip.Unmap(), ttl
				}
				return netip.Addr{}, 0
			}
		}
		if next == "" {
			break
		}
		name = next
	}
	return netip.Addr{}, 0
}

func (s *server) ServeDNS(w dns.ResponseWriter, req *dns.Msg) {
	reply := new(dns.Msg).SetRcode(req, dns.RcodeServerFailure)
	reply.RecursionAvailable = true
	defer func() { _ = w.WriteMsg(reply) }()
	if req.Opcode != dns.OpcodeQuery || len(req.Question) != 1 || req.Question[0].Qclass != dns.ClassINET {
		reply.Rcode = dns.RcodeFormatError
		return
	}
	q := req.Question[0]
	if q.Qtype != dns.TypeA {
		switch q.Qtype {
		case dns.TypeAAAA, dns.TypeHTTPS, dns.TypeSVCB:
			reply.Rcode = dns.RcodeSuccess
		default:
			reply.Rcode = dns.RcodeRefused
		}
		return
	}
	name := dns.CanonicalName(q.Name)
	// Serialize refreshes of the same name, including negative answers.
	// Bound the lock table even when clients request many distinct names.
	lock := &s.queries[maphash.String(s.seed, name)%uint64(len(s.queries))]
	lock.Lock()
	defer lock.Unlock()
	query := new(dns.Msg).SetQuestion(name, dns.TypeA)
	client := dns.Client{Timeout: time.Second}
	answer, _, err := client.Exchange(query, s.upstream)
	if err == nil && answer.Truncated {
		client.Net = "tcp"
		answer, _, err = client.Exchange(query, s.upstream)
	}
	if err != nil || answer.Truncated || !answer.Response || len(answer.Question) != 1 || answer.Question[0] != query.Question[0] {
		return
	}
	if answer.Rcode != dns.RcodeSuccess && answer.Rcode != dns.RcodeNameError {
		return
	}
	ip, ttl := target(answer, name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed {
		return
	}
	b, found := s.names[name]
	if answer.Rcode == dns.RcodeNameError || !ip.IsValid() {
		if found && !b.Expires.IsZero() {
			b.Expires = time.Time{}
			if s.save(b) != nil {
				return
			}
		}
		if answer.Rcode == dns.RcodeNameError || len(answer.Answer) == 0 {
			reply.Rcode = answer.Rcode
		}
		return
	}
	if !found {
		if !s.subnet.Contains(s.next.Next()) {
			return
		}
		b = binding{Name: name, IP: s.next}
	}
	remaining := time.Until(b.Expires)
	if b.Target == ip && remaining >= time.Second && remaining <= time.Duration(ttl)*time.Second {
		ttl = uint32(remaining / time.Second)
	} else {
		b.Target = ip
		b.Expires = time.Now().Add(time.Duration(ttl) * time.Second)
		if s.save(b) != nil {
			return
		}
	}
	reply.Rcode = dns.RcodeSuccess
	reply.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: ttl}, A: b.IP.AsSlice()}}
}

// Run uses a single writer and a private state directory for both tunnel readers.
func Run(ctx context.Context, dir, assignments string, subnet netip.Prefix, listen, upstream netip.AddrPort) error {
	if dir == "" || !pool.Contains(subnet.Addr()) || subnet != subnet.Masked() || subnet.Bits() < 15 || subnet.Bits() > 30 ||
		!listen.Addr().Is4() || listen.Addr().IsUnspecified() || listen.Port() == 0 || !upstream.Addr().Is4() ||
		!upstream.Addr().IsLoopback() || upstream.Port() == 0 || listen == upstream {
		return errors.New("invalid FakeIP configuration")
	}
	state, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer state.Close()
	info, err := state.Stat()
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("expected a private FakeIP directory")
	}
	s := &server{dir: state, subnet: subnet, upstream: upstream.String(), seed: maphash.MakeSeed()}
	if assignments != "" {
		s.journal, err = os.OpenFile(assignments, os.O_RDWR|os.O_APPEND|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer s.journal.Close()
	}
	if err = s.load(); err != nil {
		return err
	}
	udp, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(listen))
	if err != nil {
		return err
	}
	defer udp.Close()
	tcp, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(listen))
	if err != nil {
		return err
	}
	defer tcp.Close()
	servers := []*dns.Server{{PacketConn: udp, Handler: s}, {Listener: tcp, Handler: s}}
	done := make(chan error, 2)
	for i, srv := range servers {
		ready := make(chan struct{})
		srv.NotifyStartedFunc = func() { close(ready) }
		go func() { done <- srv.ActivateAndServe() }()
		select {
		case <-ready:
		case err = <-done:
			_ = udp.Close()
			_ = tcp.Close()
			for range i {
				<-done
			}
			return err
		}
	}
	pending := 2
	select {
	case <-ctx.Done():
	case err = <-done:
		pending--
	}
	for _, srv := range servers {
		_ = srv.Shutdown()
	}
	for range pending {
		<-done
	}
	return err
}
