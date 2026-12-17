package protocol

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	MaxPacketSize     = 65520
	MaxCommandPackets = 65536
)

type Packet struct {
	Control int
	Data    []byte
}

func Encode(line string) []byte {
	return []byte(fmt.Sprintf("%04x%s", len(line)+4, line))
}

func nextPacket(data []byte) (Packet, []byte, error) {
	if len(data) < 4 {
		return Packet{}, nil, fmt.Errorf("truncated packet header")
	}
	for _, c := range data[:4] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return Packet{}, nil, fmt.Errorf("invalid packet header")
		}
	}
	n, _ := strconv.ParseUint(string(data[:4]), 16, 16)
	if n <= 2 {
		return Packet{Control: int(n)}, data[4:], nil
	}
	if n < 4 || n > MaxPacketSize || int(n) > len(data) {
		return Packet{}, nil, fmt.Errorf("invalid packet size")
	}
	return Packet{Control: -1, Data: data[4:n]}, data[n:], nil
}

func Decode(data []byte) ([]Packet, error) {
	var result []Packet
	for len(data) > 0 {
		if len(result) >= MaxCommandPackets {
			return nil, fmt.Errorf("too many packets")
		}
		p, rest, err := nextPacket(data)
		if err != nil {
			return nil, err
		}
		result = append(result, p)
		data = rest
	}
	return result, nil
}

type Fetch struct {
	Command    string
	Wants      []string
	Haves      []string
	IncludeTag bool
	Done       bool
	// Deepen and Filter record partial-history directives (shallow cutoffs
	// and object filters). They keep the request cacheable — the directives
	// are part of the request bytes — but exclude it from full-fetch ref
	// reconciliation.
	Deepen    bool
	Filter    bool
	Supported bool
}

func IsV2(header string) bool {
	var version string
	for _, field := range strings.Split(header, ":") {
		if strings.HasPrefix(field, "version=") {
			if version != "" {
				return false
			}
			version = field
		}
	}
	return version == "version=2"
}

func OID(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func ParseFetch(data []byte) (Fetch, error) {
	f := Fetch{Supported: true}
	args := false
	for count := 0; len(data) > 0; count++ {
		if count >= MaxCommandPackets {
			// Classification stops at the packet budget. What was read is
			// not trusted for local execution; the upstream judges the rest.
			f.Supported = false
			return f, nil
		}
		p, rest, err := nextPacket(data)
		if err != nil {
			return f, err
		}
		data = rest
		if p.Control == 0 && len(data) == 0 {
			if !args {
				f.Supported = false
			}
			return f, nil
		}
		if p.Control == 1 && !args {
			args = true
			continue
		}
		if p.Control != -1 {
			return f, fmt.Errorf("unexpected control packet")
		}
		line := strings.TrimSuffix(string(p.Data), "\n")
		if strings.ContainsAny(line, "\x00\r\n") {
			return f, fmt.Errorf("invalid command line")
		}
		if !args {
			switch {
			case strings.HasPrefix(line, "command="):
				if f.Command != "" {
					return f, fmt.Errorf("duplicate command")
				}
				f.Command = strings.TrimPrefix(line, "command=")
			case strings.HasPrefix(line, "agent="), strings.HasPrefix(line, "session-id="), line == "object-format=sha1":
			default:
				f.Supported = false
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "want "):
			value := strings.TrimPrefix(line, "want ")
			if !OID(value) {
				f.Supported = false
			}
			f.Wants = append(f.Wants, value)
		case strings.HasPrefix(line, "have "):
			value := strings.TrimPrefix(line, "have ")
			if !OID(value) {
				f.Supported = false
			}
			f.Haves = append(f.Haves, value)
		case line == "include-tag":
			f.IncludeTag = true
		case line == "done":
			f.Done = true
		case line == "thin-pack", line == "ofs-delta", line == "no-progress", line == "wait-for-done":
		case strings.HasPrefix(line, "deepen "):
			depth := strings.TrimPrefix(line, "deepen ")
			if n, err := strconv.Atoi(depth); err != nil || n <= 0 {
				f.Supported = false
			} else {
				f.Deepen = true
			}
		case line == "deepen-relative":
			f.Deepen = true
		case strings.HasPrefix(line, "deepen-since "), strings.HasPrefix(line, "deepen-not "):
			if len(strings.Fields(line)) < 2 {
				f.Supported = false
			} else {
				f.Deepen = true
			}
		case strings.HasPrefix(line, "filter "):
			if strings.TrimPrefix(line, "filter ") == "" {
				f.Supported = false
			} else {
				f.Filter = true
			}
		default:
			f.Supported = false
		}
	}
	return f, fmt.Errorf("request must end with flush")
}

// NegotiationReply is the acknowledgment round that answers a request whose
// haves named nothing the repository holds: no commit is common, and the
// client is to send its next round.
func NegotiationReply() []byte {
	var reply bytes.Buffer
	reply.Write(Encode("acknowledgments\n"))
	reply.Write(Encode("NAK\n"))
	reply.WriteString("0000")
	return reply.Bytes()
}

// FullFetch identifies initial unfiltered requests. Git does not distinguish a
// clone from a fetch into an empty repository on the wire.
func (f Fetch) FullFetch() bool {
	return f.cacheableShape() && !f.Deepen && !f.Filter
}

// CacheableFetch identifies requests whose response is a pure function of the
// repository identity, the exact request bytes and the live ref snapshot:
// done-terminated fetches without client haves, including shallow and
// filtered shapes such as git fetch --depth=1 fleets. Incremental fetches
// embed client-specific negotiation state and never qualify.
func (f Fetch) CacheableFetch() bool {
	return f.cacheableShape()
}

func (f Fetch) cacheableShape() bool {
	return f.Command == "fetch" && f.Supported && f.Done && len(f.Haves) == 0 && len(f.Wants) > 0
}

type Ref struct {
	Name   string
	OID    string
	Peeled string
	Symref string
}

type Snapshot struct {
	Refs       []Ref
	ObservedAt time.Time
	// fingerprint digests the accepted ref list in order, so request keys
	// bind a 32-byte summary instead of re-hashing every ref per request.
	// allowed is the OID set authorization checks membership in. Both are
	// built once at parse time and never mutated afterwards.
	fingerprint [32]byte
	allowed     map[string]struct{}
}

func RefName(name string) bool {
	if name == "HEAD" {
		return true
	}
	if !strings.HasPrefix(name, "refs/") || strings.HasSuffix(name, "/") || strings.Contains(name, "//") || strings.Contains(name, "..") || strings.Contains(name, "@{") {
		return false
	}
	for _, c := range name {
		if c <= ' ' || c == 127 || strings.ContainsRune("~^:?*[\\", c) {
			return false
		}
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func ParseRefs(data []byte) (Snapshot, error) {
	var s Snapshot
	ended := false
	names := make(map[string]bool)
	digest := sha256.New()
	allowed := make(map[string]struct{})
	for len(data) > 0 {
		p, rest, err := nextPacket(data)
		if err != nil {
			return s, err
		}
		data = rest
		if p.Control == 0 {
			ended = true
			if len(data) != 0 && !bytes.Equal(data, []byte("0002")) {
				return s, fmt.Errorf("data after ref response")
			}
			break
		}
		if p.Control != -1 || bytes.ContainsAny(p.Data, "\x00\r") {
			return s, fmt.Errorf("invalid ref packet")
		}
		fields := strings.Split(strings.TrimSuffix(string(p.Data), "\n"), " ")
		if len(fields) < 2 || !RefName(fields[1]) || names[fields[1]] {
			return s, fmt.Errorf("invalid ref")
		}
		if fields[0] == "unborn" {
			// Not a ref, but part of the advertisement: the branch an
			// empty repository starts on belongs to the fingerprint.
			digest.Write(p.Data)
			digest.Write([]byte{0})
			continue
		}
		if !OID(fields[0]) {
			return s, fmt.Errorf("unsupported object format or ref response")
		}
		ref := Ref{Name: fields[1], OID: fields[0]}
		for _, attribute := range fields[2:] {
			switch {
			case strings.HasPrefix(attribute, "peeled:"):
				ref.Peeled = strings.TrimPrefix(attribute, "peeled:")
				if !OID(ref.Peeled) {
					return s, fmt.Errorf("invalid peeled OID")
				}
			case strings.HasPrefix(attribute, "symref-target:"):
				ref.Symref = strings.TrimPrefix(attribute, "symref-target:")
				if !RefName(ref.Symref) {
					return s, fmt.Errorf("invalid symref")
				}
			default:
				return s, fmt.Errorf("unsupported ref attribute")
			}
		}
		names[ref.Name] = true
		s.Refs = append(s.Refs, ref)
		allowed[ref.OID] = struct{}{}
		if ref.Peeled != "" {
			allowed[ref.Peeled] = struct{}{}
		}
		for _, field := range [...]string{ref.Name, ref.OID, ref.Peeled, ref.Symref} {
			digest.Write([]byte(field))
			digest.Write([]byte{0})
		}
	}
	if !ended {
		return s, fmt.Errorf("unterminated ref response")
	}
	copy(s.fingerprint[:], digest.Sum(nil))
	s.allowed = allowed
	return s, nil
}

// Fingerprint returns the parse-time ref digest that request keys bind
// instead of re-hashing the whole ref list per request.
func (s Snapshot) Fingerprint() [32]byte { return s.fingerprint }

func (s Snapshot) Allows(wants []string) bool {
	if len(wants) == 0 {
		return false
	}
	for _, want := range wants {
		if _, ok := s.allowed[want]; !ok {
			return false
		}
	}
	return true
}

// AgentLine reports a capability line naming the client's Git version. The
// agent never changes a response, so request keys drop it.
func AgentLine(line string) bool { return strings.HasPrefix(line, "agent=") }

// FilterRequest returns data without the packets whose line satisfies drop.
// Every other byte, including capability and control packets, is kept
// verbatim, so the result is still a well-formed request. It returns data
// itself when nothing is dropped. The input must already have passed
// ParseFetch; trailing bytes it cannot frame are kept as they are.
func FilterRequest(data []byte, drop func(line string) bool) []byte {
	rest := data
	kept := 0 // data[:kept] is already in filtered
	var filtered []byte
	for len(rest) > 0 {
		p, next, err := nextPacket(rest)
		if err != nil {
			break
		}
		packet := rest[:len(rest)-len(next)]
		rest = next
		if p.Control != -1 || !drop(strings.TrimSuffix(string(p.Data), "\n")) {
			continue
		}
		if filtered == nil {
			filtered = make([]byte, 0, len(data))
		}
		end := len(data) - len(rest) - len(packet)
		filtered = append(filtered, data[kept:end]...)
		kept = len(data) - len(rest)
	}
	if filtered == nil {
		return data
	}
	return append(filtered, data[kept:]...)
}

func LSRefsRequest() []byte {
	var b bytes.Buffer
	b.Write(Encode("command=ls-refs\n"))
	b.Write(Encode("object-format=sha1\n"))
	b.WriteString("0001")
	b.Write(Encode("symrefs\n"))
	b.Write(Encode("peel\n"))
	b.WriteString("0000")
	return b.Bytes()
}
