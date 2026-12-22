package protocol

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

// PackStream separates the pack an upload-pack answer carries from the
// answer around it. Fed the bytes of a protocol v2 fetch response, in any
// number of pieces, it writes to Sink the pack alone: the sections that may
// come first are skipped, and the side-band frames of the packfile section
// are unwrapped — band 1 is the pack, band 2 the progress the origin sends
// its client, band 3 an error it reports the same way. Max bounds the pack;
// zero leaves that to whoever reads Sink.
type PackStream struct {
	Sink io.Writer
	Max  int64

	// partial holds the bytes of a packet whose end Feed has not seen.
	partial []byte
	// ended is set by the packet that closes the answer, or by a failure:
	// nothing fed afterwards is looked at.
	ended   bool
	inPack  bool
	written int64
}

var (
	// ErrPackFraming says the answer is not made of Git packets.
	ErrPackFraming = errors.New("invalid Git packet")
	// ErrPackReported says the origin announced a failure of the fetch on
	// the error band, which its client reads for itself.
	ErrPackReported = errors.New("origin reported a Git fetch failure")
	// ErrPackTooLarge says the pack went past Max.
	ErrPackTooLarge = errors.New("origin pack exceeds the byte limit")
	// ErrNoPack says the answer ended without a pack.
	ErrNoPack = errors.New("origin did not send a pack")
)

// Feed takes the next piece of the answer.
func (p *PackStream) Feed(data []byte) error {
	for len(data) > 0 && !p.ended {
		if len(p.partial) < 4 {
			take := min(4-len(p.partial), len(data))
			p.partial = append(p.partial, data[:take]...)
			data = data[take:]
			if len(p.partial) < 4 {
				return nil
			}
			size, ok := packetSize(p.partial)
			if !ok {
				p.ended = true
				return ErrPackFraming
			}
			if size <= 2 {
				p.partial = p.partial[:0]
				if size != 1 {
					p.ended = true
				}
				continue
			}
		}
		size, _ := packetSize(p.partial)
		take := min(size-len(p.partial), len(data))
		p.partial = append(p.partial, data[:take]...)
		data = data[take:]
		if len(p.partial) < size {
			return nil
		}
		if err := p.deliver(p.partial[4:]); err != nil {
			p.ended = true
			return err
		}
		p.partial = p.partial[:0]
	}
	return nil
}

// packetSize reads the length at the start of a packet header. Three is a
// reserved length and no packet has it.
func packetSize(header []byte) (int, bool) {
	size := 0
	for _, c := range header[:4] {
		var digit int
		switch {
		case c >= '0' && c <= '9':
			digit = int(c - '0')
		case c >= 'a' && c <= 'f':
			digit = int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			digit = int(c-'A') + 10
		default:
			return 0, false
		}
		size = size<<4 | digit
	}
	return size, size != 3 && size <= MaxPacketSize
}

func (p *PackStream) deliver(data []byte) error {
	if !p.inPack {
		p.inPack = bytes.Equal(data, []byte("packfile\n"))
		return nil
	}
	if len(data) == 0 || data[0] != 1 {
		if len(data) > 0 && data[0] == 3 {
			return ErrPackReported
		}
		return nil
	}
	pack := data[1:]
	p.written += int64(len(pack))
	if p.Max > 0 && p.written > p.Max {
		return ErrPackTooLarge
	}
	_, err := p.Sink.Write(pack)
	return err
}

// Ended reports whether the packet that closes the answer was fed.
func (p *PackStream) Ended() bool { return p.ended }

// PeekPacket returns the next packet of a buffered answer, left in the
// buffer for whoever relays the answer as it came.
func PeekPacket(r *bufio.Reader) ([]byte, error) {
	header, err := r.Peek(4)
	if err != nil {
		return nil, err
	}
	size, ok := packetSize(header)
	if !ok {
		return nil, ErrPackFraming
	}
	if size <= 2 {
		size = 4
	}
	return r.Peek(size)
}

// End is called once the whole answer was fed. It fails an answer cut short
// — its last packet incomplete, or no closing packet — and one that carried
// no pack.
func (p *PackStream) End() error {
	switch {
	case len(p.partial) > 0 || !p.ended:
		return io.ErrUnexpectedEOF
	case !p.inPack || p.written == 0:
		return ErrNoPack
	}
	return nil
}
